//! The state layer: snapshots of the user's home, /workspace and agent.db as encrypted chunks.

pub mod crypto;
mod http;
pub mod manifest;
mod restore;
mod save;

use std::collections::{BTreeSet, HashMap, HashSet, VecDeque};
use std::path::{Component, Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use bytes::{Bytes, BytesMut};
use fastcdc::v2020::FastCDC;
use futures_util::stream::{self, FuturesUnordered};
use futures_util::{Stream, StreamExt, TryStreamExt};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::sync::{
    Mutex, OnceCell, OwnedRwLockWriteGuard, OwnedSemaphorePermit, RwLock, Semaphore,
    TryAcquireError, mpsc,
};

use crate::store::Store;
use crate::toolhost::rpc::{self, Call, FileReader, FileWriter};
use crate::toolhost::state::{Entry, Excludes, Kind, Listed, Root, SQLITE_MAGIC};
use crate::{Preempt, new_id, pb};
use crypto::Keys;
use http::{get_retrying, store_client};
use manifest::{Blob, FileRecord, Manifest, Packed};

pub const TRANSFERS: usize = 32;
const PLAN_PAGE: usize = 2048;
const SPILL_DIR: &str = "spill";
// a spill leaves the larger of this and a twentieth of the disk free for the box's own writes, past agent.db's copy
const SPILL_RESERVE: u64 = 1 << 30;

const CHUNK_MIN: u32 = 256 << 10;
const CHUNK_AVG: u32 = 1 << 20;
const CHUNK_MAX: u32 = 4 << 20;
const MANIFEST_LIMIT: u64 = 256 << 20;
// a file below the chunker's minimum would be one chunk, and one GET, of its own
const PACK_BELOW: u64 = CHUNK_MIN as u64;
const PACK_AVG: u64 = 1 << 20;
// keeps a pack of tiny files to a few hundred, the files one changed file makes a plan read again
const PACK_FILE_COST: u64 = 4 << 10;
// restore memory: RESTORE_WRITES × (RESTORE_AHEAD + 1) plain chunks plus TRANSFERS × 3 in-flight bodies, each ≤ CHUNK_MAX (1152 MiB)
const RESTORE_WRITES: usize = 64;
const RESTORE_AHEAD: usize = 2;
const PLAN_READS: usize = 4;
const ATTEMPTS: u32 = 3;
const RETRY_BASE: Duration = Duration::from_millis(500);
const STORE_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const STORE_READ_TIMEOUT: Duration = Duration::from_secs(180);
const PREEMPT_WAIT: Duration = Duration::from_secs(5);
const REUSE_AGE_MS: i64 = 1_000;
const STAGING_PREFIX: &str = ".cb-restore-";
const SQLITE_SIDECARS: [&str; 2] = ["-wal", "-journal"];

const HOME_ROOT: &str = "home";
const WORKSPACE_ROOT: &str = "workspace";
const API_ROOTS: [(&str, &str); 2] = [(HOME_ROOT, "/home/user"), (WORKSPACE_ROOT, "/workspace")];
const RESTORED_DIR: &str = "Restored";
const KNOWN_FILE: &str = "known-chunks.json";

const EXCLUDED_PREFIXES: [&str; 2] = [".cache", ".local/share/Trash"];
#[cfg(not(any(target_os = "macos", windows)))]
const HOME_EXCLUDED: [&str; 0] = [];
// a live session holds Library and .Trash open, and TCC guards .Trash
#[cfg(target_os = "macos")]
const HOME_EXCLUDED: [&str; 2] = [".Trash", "Library"];
// a live session holds AppData open, with caches and the registry's own files
#[cfg(windows)]
const HOME_EXCLUDED: [&str; 1] = ["AppData"];
const EXCLUDED_NAMES: [&str; 17] = [
    "Cache",
    "Code Cache",
    "GPUCache",
    "GrShaderCache",
    "ShaderCache",
    "DawnCache",
    "DawnGraphiteCache",
    "DawnWebGPUCache",
    "CacheStorage",
    "ScriptCache",
    "Crashpad",
    "Crash Reports",
    "BrowserMetrics",
    "component_crx_cache",
    "extensions_crx_cache",
    "optimization_guide_model_store",
    "OptGuideOnDeviceModel",
];
#[cfg(not(windows))]
const EXCLUDED_NAME_PREFIXES: [&str; 4] = [
    "Singleton",
    STAGING_PREFIX,
    crate::toolhost::state::TRASH_PREFIX,
    ".org.chromium.",
];
// the registry hive and its logs, which a live session holds open
#[cfg(windows)]
const EXCLUDED_NAME_PREFIXES: [&str; 6] = [
    "Singleton",
    STAGING_PREFIX,
    crate::toolhost::state::TRASH_PREFIX,
    ".org.chromium.",
    "NTUSER.DAT",
    "ntuser.",
];
const EXCLUDED_NAME_SUFFIXES: [&str; 1] = ["-shm"];

/// What a quiesce pauses: the gate that every turn and MCP tool call holds shared, and the share calls it may interrupt.
pub struct Pause {
    pub turns: Arc<RwLock<()>>,
    pub guests: Arc<Preempt>,
    /// How long a quiesce waits before it interrupts the share calls.
    pub wait: Duration,
}

/// Why a state operation failed; `Busy` means a turn or an owner's MCP call kept running past the quiesce wait.
#[derive(Debug)]
pub enum StateError {
    Busy(String),
    Invalid(String),
    Failed(String),
}

impl From<String> for StateError {
    fn from(e: String) -> Self {
        Self::Failed(e)
    }
}

/// Snapshots, uploads and restores user state; one operation runs at a time.
pub struct StateEngine {
    toolhost: rpc::Client,
    store: Store,
    roots: Vec<Root>,
    excludes: Excludes,
    work: PathBuf,
    pause: Pause,
    desktop_unit: Option<&'static str>,
    save_required: bool,
    http: reqwest::Client,
    one: Mutex<()>,
}

impl StateEngine {
    /// Creates an engine over `roots` that works under `work`, clearing what a killed operation left there; `pause` quiesces the loop and MCP, and Restore stops `desktop_unit` around the swap.
    pub async fn new(
        toolhost: rpc::Client,
        store: Store,
        roots: Vec<Root>,
        work: PathBuf,
        pause: Pause,
        desktop_unit: Option<&'static str>,
        save_required: bool,
    ) -> Result<Self, String> {
        if let Ok(mut dir) = tokio::fs::read_dir(&work).await {
            while let Ok(Some(e)) = dir.next_entry().await {
                if e.file_name() == KNOWN_FILE {
                    continue;
                }
                let _ = match e.file_type().await {
                    Ok(t) if t.is_dir() => tokio::fs::remove_dir_all(e.path()).await,
                    _ => tokio::fs::remove_file(e.path()).await,
                };
            }
        }
        Ok(Self {
            toolhost,
            store,
            roots,
            excludes: excludes(),
            work,
            pause,
            desktop_unit,
            save_required,
            http: store_client(STORE_CONNECT_TIMEOUT, STORE_READ_TIMEOUT)?,
            one: Mutex::new(()),
        })
    }

    /// Takes the gate; past the wait it interrupts the share calls, since a guest must never hold off the owner.
    async fn quiesce(&self) -> Result<Quiet, StateError> {
        let gate = Arc::clone(&self.pause.turns).write_owned();
        tokio::pin!(gate);
        let gate = match tokio::time::timeout(self.pause.wait, &mut gate).await {
            Ok(gate) => gate,
            Err(_) => {
                self.pause.guests.fire();
                tokio::time::timeout(PREEMPT_WAIT, gate)
                    .await
                    .map_err(|_| {
                        StateError::Busy("a turn is still running; retry later".to_owned())
                    })?
            }
        };
        if let Err(e) = self.tool("desktop_save", json!({})).await {
            if self.save_required {
                return Err(StateError::Failed(format!("save the session: {e}")));
            }
            eprintln!("state: save the desktop session: {e}");
        }
        let closed = self.tool("browser_close", json!({})).await?;
        Ok(Quiet {
            _gate: gate,
            chrome: closed == "closed",
        })
    }

    /// Ends the pause; Chrome starts in the background, and a browser tool waits on its lock meanwhile.
    fn resume(&self, quiet: Quiet, restored: bool) -> Option<tokio::task::JoinHandle<()>> {
        let args = chrome_start(quiet.chrome, restored)?;
        let toolhost = self.toolhost.clone();
        Some(tokio::spawn(async move {
            let call = Call {
                agent_id: "state".to_owned(),
                tool: "browser_start".to_owned(),
                args,
            };
            match toolhost.call(&call).await {
                Ok(out) if out.is_error => eprintln!("state: restart chrome: {}", out.text),
                Ok(_) => {}
                Err(e) => eprintln!("state: restart chrome: {e}"),
            }
        }))
    }

    async fn tool(&self, name: &str, args: Value) -> Result<String, String> {
        let call = Call {
            agent_id: "state".to_owned(),
            tool: name.to_owned(),
            args,
        };
        let out = self.toolhost.call(&call).await?;
        if out.is_error {
            Err(format!("{name}: {}", out.text))
        } else {
            Ok(out.text)
        }
    }

    async fn load_known(&self, key_id: &str) -> Known {
        let Ok(raw) = tokio::fs::read(self.work.join(KNOWN_FILE)).await else {
            return Known::default();
        };
        match serde_json::from_slice::<Known>(&raw) {
            Ok(k) if k.key_id == key_id => k,
            _ => Known::default(),
        }
    }

    async fn save_known(&self, known: &Known) -> Result<(), String> {
        let raw = serde_json::to_vec(known).map_err(|e| format!("encode known chunks: {e}"))?;
        tokio::fs::write(self.work.join(KNOWN_FILE), raw)
            .await
            .map_err(|e| format!("write known chunks: {e}"))
    }
}

/// Chunk ids the store held after the last upload under one key, and the files that can reuse theirs.
#[derive(Default, Deserialize, Serialize)]
struct Known {
    key_id: String,
    chunks: HashSet<String>,
    files: HashMap<String, Reuse>,
}

/// A file's stamp at the last upload and its chunks with their sizes.
#[derive(Deserialize, Serialize)]
struct Reuse {
    size: u64,
    mtime_ms: i64,
    ctime_ns: i64,
    chunks: Vec<(String, u64)>,
    /// Read through an SQLite backup or changed within `REUSE_AGE_MS` of the walk: compared for `changed_files`, never reused.
    compare_only: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    backup: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    packed: Option<Packed>,
}

impl Reuse {
    /// Size, mtime and the kernel-set ctime all match, so no write happened since the last walk.
    fn matches(&self, entry: &Entry, ctime_ns: Option<i64>) -> bool {
        !self.compare_only
            && self.size == entry.size
            && self.mtime_ms == entry.mtime_ms
            && ctime_ns == Some(self.ctime_ns)
    }

    fn content(&self) -> Vec<String> {
        match &self.packed {
            Some(p) => vec![p.id.clone()],
            None => self.chunks.iter().map(|(id, _)| id.clone()).collect(),
        }
    }
}

/// Turns are paused and Chrome is closed while this lives.
struct Quiet {
    _gate: OwnedRwLockWriteGuard<()>,
    chrome: bool,
}

/// The contract layout: the desktop user's home and the workspace.
pub fn default_roots(home: &Path, workspace: &Path) -> Vec<Root> {
    vec![
        Root {
            name: HOME_ROOT.to_owned(),
            path: home.to_owned(),
            excluded: HOME_EXCLUDED.map(str::to_owned).into(),
        },
        Root {
            name: WORKSPACE_ROOT.to_owned(),
            path: workspace.to_owned(),
            excluded: Vec::new(),
        },
    ]
}

/// Caches, browser runtime files and restore leftovers never go into a snapshot.
fn excludes() -> Excludes {
    let own = |v: &[&str]| v.iter().map(|s| (*s).to_owned()).collect();
    Excludes {
        prefixes: own(&EXCLUDED_PREFIXES),
        names: own(&EXCLUDED_NAMES),
        name_prefixes: own(&EXCLUDED_NAME_PREFIXES),
        name_suffixes: own(&EXCLUDED_NAME_SUFFIXES),
    }
}

/// After a restore Chrome follows the restored profile's record of the save, otherwise the close.
fn chrome_start(closed: bool, restored: bool) -> Option<Value> {
    if restored {
        Some(json!({"if_was_running": true}))
    } else {
        closed.then(|| json!({}))
    }
}

/// Chunk ids in manifest order, so Restore pages arrive in the order its files are written.
fn referenced(m: &Manifest) -> Vec<String> {
    let mut seen = HashSet::new();
    m.files
        .iter()
        .flat_map(|f| f.chunks.iter())
        .chain(m.agent_db.iter().flat_map(|b| b.chunks.iter()))
        .filter(|id| seen.insert(id.as_str()))
        .cloned()
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn resume_returns_before_chrome_is_ready() {
        let dir = tempfile::tempdir().unwrap();
        let socket = crate::testing::endpoint(dir.path(), "toolhost.sock");
        let mut listener = crate::toolhost::bind(&socket, "").unwrap();
        let (seen, mut calls) = mpsc::channel(4);
        tokio::spawn(async move {
            while let Ok(mut s) = crate::toolhost::accept(&mut listener).await {
                let call: Call = rpc::read_frame(&mut s).await.unwrap();
                seen.send(call.args).await.unwrap();
                tokio::time::sleep(Duration::from_secs(1)).await;
                let out = rpc::Output::error("chrome did not expose CDP");
                rpc::write_frame(&mut s, &out).await.unwrap();
            }
        });
        let engine = test_engine(dir.path(), socket).await;
        let turns = Arc::clone(&engine.pause.turns);
        let gate = Arc::clone(&turns).write_owned().await;
        let _resume = engine.resume(
            Quiet {
                _gate: gate,
                chrome: true,
            },
            true,
        );
        assert!(turns.try_write().is_ok(), "turns run again at once");
        let args = tokio::time::timeout(Duration::from_secs(5), calls.recv())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(args, json!({"if_was_running": true}));
    }

    #[tokio::test]
    async fn a_new_engine_clears_what_a_killed_operation_left_and_keeps_the_known_chunks() {
        let dir = tempfile::tempdir().unwrap();
        let work = dir.path().join("work");
        for left in [SPILL_DIR, "restore-2"] {
            std::fs::create_dir_all(work.join(left)).unwrap();
            std::fs::write(work.join(left).join("chunk"), b"sealed").unwrap();
        }
        std::fs::write(work.join("agent-db-3.db"), b"db").unwrap();
        std::fs::write(work.join(KNOWN_FILE), b"{}").unwrap();
        test_engine(dir.path(), dir.path().join("toolhost.sock")).await;
        let left: Vec<_> = std::fs::read_dir(&work)
            .unwrap()
            .map(|e| e.unwrap().file_name())
            .collect();
        assert_eq!(left, [KNOWN_FILE]);
    }

    #[test]
    fn chrome_comes_back_as_it_was_at_the_save() {
        assert_eq!(
            chrome_start(false, true),
            Some(json!({"if_was_running": true}))
        );
        assert_eq!(
            chrome_start(true, true),
            Some(json!({"if_was_running": true}))
        );
        assert_eq!(chrome_start(true, false), Some(json!({})));
        assert_eq!(chrome_start(false, false), None);
    }

    pub(super) async fn test_engine(dir: &Path, socket: PathBuf) -> StateEngine {
        StateEngine::new(
            rpc::Client::new(socket),
            Store::open(&dir.join("agent.db")).unwrap(),
            default_roots(Path::new("/home/user"), Path::new("/workspace")),
            dir.join("work"),
            Pause {
                turns: Arc::default(),
                guests: Arc::default(),
                wait: Duration::from_secs(1),
            },
            None,
            false,
        )
        .await
        .unwrap()
    }
}
