use std::collections::{BTreeSet, HashMap, HashSet, VecDeque};
use std::path::{Component, Path, PathBuf};
use std::sync::Arc;

use futures_util::stream::{self, FuturesUnordered};
use futures_util::{Stream, StreamExt, TryStreamExt};
use serde_json::{Value, json};
use tokio::io::AsyncWriteExt;
use tokio::sync::{Mutex, OnceCell, Semaphore, mpsc};

use super::crypto::Keys;
use super::http::get_retrying;
use super::manifest::{self, FileRecord, Manifest, Packed};
use super::{
    CHUNK_MAX, HOME_ROOT, Known, MANIFEST_LIMIT, Reuse, STAGING_PREFIX, StateEngine, StateError,
    TRANSFERS, WORKSPACE_ROOT, referenced,
};
use crate::toolhost::rpc::FileWriter;
use crate::toolhost::state::{Entry, Kind, Root, SQLITE_MAGIC};
use crate::{new_id, pb};

// restore memory: RESTORE_WRITES × (RESTORE_AHEAD + 1) plain chunks plus TRANSFERS × 3 in-flight bodies, each ≤ CHUNK_MAX (1152 MiB)
const RESTORE_WRITES: usize = 64;
const RESTORE_AHEAD: usize = 2;
const API_ROOTS: [(&str, &str); 2] = [(HOME_ROOT, "/home/user"), (WORKSPACE_ROOT, "/workspace")];
const RESTORED_DIR: &str = "Restored";

impl StateEngine {
    /// Replaces the user state with the manifest's; chunk URLs arrive in pages and are fetched as they come, and the loop's writers pause for the swap.
    pub async fn restore<S>(
        &self,
        mut reqs: S,
        progress: mpsc::Sender<pb::TransferProgress>,
    ) -> Result<(), StateError>
    where
        S: Stream<Item = Result<pb::RestoreRequest, String>> + Unpin,
    {
        let _one = self.one.lock().await;
        let opened = self.open(&mut reqs).await?;
        let cache = self.cache().await?;
        let result = self.restore_from(opened, reqs, &cache, progress).await;
        let _ = tokio::fs::remove_dir_all(&cache).await;
        result
    }

    /// Copies the scope's paths of the manifest into a new folder under `~/Restored`, staged then renamed into place; nothing else is touched.
    pub async fn restore_paths<S>(
        &self,
        mut reqs: S,
        progress: mpsc::Sender<pb::TransferProgress>,
    ) -> Result<(), StateError>
    where
        S: Stream<Item = Result<pb::RestoreRequest, String>> + Unpin,
    {
        let _one = self.one.lock().await;
        let opened = self.open(&mut reqs).await?;
        let scope = opened
            .scope
            .as_ref()
            .ok_or_else(|| StateError::Invalid("missing scope".to_owned()))?;
        let records = select(&self.roots, &opened.manifest, scope)?;
        let home = self
            .roots
            .iter()
            .find(|r| r.name == HOME_ROOT)
            .ok_or_else(|| StateError::Invalid("no home root".to_owned()))?;
        let restored = home.path.join(RESTORED_DIR);
        let staging = restored.join(format!("{STAGING_PREFIX}{}", uuid::Uuid::new_v4().simple()));
        let mut targets = Vec::new();
        let (first, last) = stage(
            records.into_iter().map(|(root, r)| {
                (
                    staging.join(relative(api_path(root))).join(&r.entry.path),
                    r,
                )
            }),
            &staging,
            &mut targets,
        );
        let placed = async {
            self.tool("state_apply", first).await?;
            let cache = self.cache().await?;
            let filled = self
                .fill(&opened.keys, targets, opened.gets, reqs, &cache, progress)
                .await;
            let _ = tokio::fs::remove_dir_all(&cache).await;
            let mut meter = filled?.meter;
            self.tool("state_apply", last).await?;
            meter.msg.target = self
                .tool(
                    "state_place",
                    json!({"staging": staging, "dir": restored, "name": scope.target}),
                )
                .await?;
            meter.finish(&opened.manifest_id).await;
            Ok(())
        }
        .await;
        if placed.is_err()
            && let Err(e) = self
                .tool("state_discard", json!({"staging": staging}))
                .await
        {
            eprintln!("state: {e}");
        }
        placed
    }

    /// Reads the first message of a restore stream and opens the manifest it names.
    async fn open<S>(&self, reqs: &mut S) -> Result<Opened, StateError>
    where
        S: Stream<Item = Result<pb::RestoreRequest, String>> + Unpin,
    {
        let first = reqs
            .next()
            .await
            .transpose()?
            .ok_or_else(|| StateError::Invalid("empty restore stream".to_owned()))?;
        let key = first
            .key
            .ok_or_else(|| StateError::Invalid("missing key".to_owned()))?;
        let keys = Arc::new(Keys::derive(&key.key).map_err(StateError::Invalid)?);
        let get = first
            .manifest
            .ok_or_else(|| StateError::Invalid("missing manifest url".to_owned()))?;
        let sealed = get_retrying(&self.http, &get.url).await?;
        let plain = keys.open(&get.chunk_id, &sealed, MANIFEST_LIMIT)?;
        let manifest: Manifest =
            serde_json::from_slice(&plain).map_err(|e| format!("decode manifest: {e}"))?;
        if !(1..=manifest::VERSION).contains(&manifest.version) {
            return Err(StateError::Invalid(format!(
                "manifest version {} is not supported",
                manifest.version
            )));
        }
        Ok(Opened {
            keys,
            manifest,
            manifest_id: get.chunk_id,
            gets: first.gets,
            scope: first.scope,
        })
    }

    async fn cache(&self) -> Result<PathBuf, String> {
        let cache = self.work.join(new_id("restore"));
        tokio::fs::create_dir_all(&cache)
            .await
            .map_err(|e| format!("create {}: {e}", cache.display()))?;
        Ok(cache)
    }

    async fn restore_from<S>(
        &self,
        opened: Opened,
        reqs: S,
        cache: &Path,
        progress: mpsc::Sender<pb::TransferProgress>,
    ) -> Result<(), StateError>
    where
        S: Stream<Item = Result<pb::RestoreRequest, String>> + Unpin,
    {
        let Opened {
            keys,
            manifest,
            manifest_id,
            gets: queue,
            ..
        } = opened;
        let mut targets = Vec::new();
        let mut finals = Vec::with_capacity(self.roots.len());
        let mut swaps = Vec::with_capacity(self.roots.len());
        for root in &self.roots {
            let records: Vec<&FileRecord> = manifest
                .files
                .iter()
                .filter(|f| f.entry.root == root.name)
                .collect();
            let staging = root
                .path
                .join(format!("{STAGING_PREFIX}{}", uuid::Uuid::new_v4().simple()));
            let (first, last) = stage(
                records.iter().map(|r| (staging.join(&r.entry.path), *r)),
                &staging,
                &mut targets,
            );
            self.tool("state_apply", first).await?;
            finals.push(last);
            let names: BTreeSet<&str> = records
                .iter()
                .filter_map(|r| r.entry.path.split('/').next())
                .collect();
            let skipped = format!("{}/", root.name);
            let keep: Vec<&str> = self
                .excludes
                .prefixes
                .iter()
                .chain(&root.excluded)
                .map(String::as_str)
                .chain(
                    manifest
                        .skipped
                        .iter()
                        .filter_map(|k| k.strip_prefix(skipped.as_str())),
                )
                .filter(|p| !p.contains('/'))
                .collect();
            swaps
                .push(json!({"root": root.path, "staging": staging, "names": names, "keep": keep, "excludes": self.excludes}));
        }
        if let Some(db) = &manifest.agent_db {
            targets.push(Target {
                dest: Dest::Local(cache.join("agent.db")),
                chunks: &db.chunks,
            });
        }
        let mut filled = self
            .fill(&keys, targets, queue, reqs, cache, progress)
            .await?;
        for last in finals {
            self.tool("state_apply", last).await?;
        }
        let quiet = self.quiesce().await?;
        let result = self.swap_in(&manifest, cache, swaps).await;
        let _ = self.resume(quiet, result.is_ok());
        result?;
        if let Err(e) = self.seed_known(&manifest, &filled).await {
            eprintln!("state: seed the reuse cache: {e}");
        }
        filled.meter.finish(&manifest_id).await;
        Ok(())
    }

    /// Writes every target as its chunk urls arrive, fetching each chunk once (a reused chunk goes through `cache`); fails if a chunk never got a url.
    async fn fill<S>(
        &self,
        keys: &Arc<Keys>,
        targets: Vec<Target<'_>>,
        mut queue: Vec<pb::PresignedGet>,
        mut reqs: S,
        cache: &Path,
        progress: mpsc::Sender<pb::TransferProgress>,
    ) -> Result<Filled, StateError>
    where
        S: Stream<Item = Result<pb::RestoreRequest, String>> + Unpin,
    {
        let mut uses: HashMap<&str, usize> = HashMap::new();
        let mut waiting: HashMap<&str, Vec<usize>> = HashMap::new();
        let mut lacking = Vec::with_capacity(targets.len());
        let mut ready = VecDeque::new();
        for (i, t) in targets.iter().enumerate() {
            let distinct: HashSet<&str> = t.chunks.iter().map(String::as_str).collect();
            for id in t.chunks {
                *uses.entry(id).or_default() += 1;
            }
            for id in &distinct {
                waiting.entry(*id).or_default().push(i);
            }
            if distinct.is_empty() {
                ready.push_back(i);
            }
            lacking.push(distinct.len());
        }
        let shared: HashMap<&str, Arc<OnceCell<()>>> = uses
            .iter()
            .filter(|(_, n)| **n > 1)
            .map(|(id, _)| (*id, Arc::default()))
            .collect();
        let filled = Mutex::new(Filled {
            meter: Meter::new(uses.len(), progress),
            sizes: HashMap::new(),
            sqlite: HashSet::new(),
        });
        let mut targets: Vec<Option<Target>> = targets.into_iter().map(Some).collect();
        let mut urls: HashMap<String, String> = HashMap::new();
        let gets = Semaphore::new(TRANSFERS);
        let mut jobs = FuturesUnordered::new();
        let mut open = true;
        loop {
            for g in queue.drain(..) {
                let Some(ts) = waiting.remove(g.chunk_id.as_str()) else {
                    continue;
                };
                for t in ts {
                    lacking[t] -= 1;
                    if lacking[t] == 0 {
                        ready.push_back(t);
                    }
                }
                urls.insert(g.chunk_id, g.url);
            }
            while jobs.len() < RESTORE_WRITES
                && let Some(t) = ready.pop_front().and_then(|i| targets[i].take())
            {
                let parts: Vec<Part> = t
                    .chunks
                    .iter()
                    .map(|id| match shared.get(id.as_str()) {
                        Some(cell) => Part::Shared {
                            id: id.clone(),
                            url: urls.get(id).cloned().unwrap_or_default(),
                            cell: Arc::clone(cell),
                        },
                        None => Part::Once {
                            id: id.clone(),
                            url: urls.remove(id).unwrap_or_default(),
                        },
                    })
                    .collect();
                jobs.push(self.write_target(keys, t.dest, parts, cache, &gets, &filled));
            }
            if !open && ready.is_empty() && jobs.is_empty() {
                break;
            }
            tokio::select! {
                page = reqs.next(), if open && ready.is_empty() => {
                    match page.transpose()? {
                        Some(req) => queue = req.gets,
                        None => open = false,
                    }
                }
                Some(done) = jobs.next(), if !jobs.is_empty() => done?,
            }
        }
        if let Some(missing) = waiting.keys().min() {
            return Err(StateError::Invalid(format!("no url for chunk {missing}")));
        }
        drop(jobs);
        Ok(filled.into_inner())
    }

    async fn write_target(
        &self,
        keys: &Arc<Keys>,
        dest: Dest<'_>,
        parts: Vec<Part>,
        cache: &Path,
        gets: &Semaphore,
        filled: &Mutex<Filled>,
    ) -> Result<(), String> {
        let mut data = stream::iter(parts)
            .map(|p| self.part(keys, p, cache, gets, filled))
            .buffered(RESTORE_AHEAD);
        let (mut entry, mut sink) = match dest {
            Dest::Staged(path, e) => (
                Some(e),
                Sink::Remote(self.toolhost.write_file(&path, e.mode, e.mtime_ms).await?),
            ),
            Dest::Local(path) => (
                None,
                Sink::Local(
                    tokio::fs::File::create(&path)
                        .await
                        .map_err(|e| format!("create {}: {e}", path.display()))?,
                ),
            ),
            Dest::Packed(members) => {
                let pack = data.try_concat().await?;
                return self.write_members(&pack, members, filled).await;
            }
        };
        while let Some(d) = data.next().await {
            let d = d?;
            if let Some(e) = entry.take()
                && d.starts_with(SQLITE_MAGIC)
            {
                filled
                    .lock()
                    .await
                    .sqlite
                    .insert(format!("{}/{}", e.root, e.path));
            }
            sink.send(&d).await?;
        }
        sink.finish().await
    }

    async fn write_members(
        &self,
        pack: &[u8],
        members: Vec<Member<'_>>,
        filled: &Mutex<Filled>,
    ) -> Result<(), String> {
        for m in members {
            let bytes = usize::try_from(m.packed.offset)
                .ok()
                .zip(usize::try_from(m.packed.len).ok())
                .and_then(|(at, len)| pack.get(at..at.checked_add(len)?))
                .ok_or_else(|| format!("{} lies outside its pack", m.path.display()))?;
            if bytes.starts_with(SQLITE_MAGIC) {
                filled
                    .lock()
                    .await
                    .sqlite
                    .insert(format!("{}/{}", m.entry.root, m.entry.path));
            }
            let mut w = self
                .toolhost
                .write_file(&m.path, m.entry.mode, m.entry.mtime_ms)
                .await?;
            w.send(bytes).await?;
            w.finish().await?;
        }
        Ok(())
    }

    async fn part(
        &self,
        keys: &Arc<Keys>,
        part: Part,
        cache: &Path,
        gets: &Semaphore,
        filled: &Mutex<Filled>,
    ) -> Result<Vec<u8>, String> {
        match part {
            Part::Once { id, url } => self.fetch_chunk(keys, &id, &url, gets, filled).await,
            Part::Shared { id, url, cell } => {
                let mut first = None;
                cell.get_or_try_init(|| async {
                    let plain = self.fetch_chunk(keys, &id, &url, gets, filled).await?;
                    let path = cache.join(&id);
                    tokio::fs::write(&path, &plain)
                        .await
                        .map_err(|e| format!("write {}: {e}", path.display()))?;
                    first = Some(plain);
                    Ok::<_, String>(())
                })
                .await?;
                match first {
                    Some(plain) => Ok(plain),
                    None => tokio::fs::read(cache.join(&id))
                        .await
                        .map_err(|e| format!("read cached chunk {id}: {e}")),
                }
            }
        }
    }

    /// Stops the desktop session, swaps the staged roots in and restores agent.db, then starts it.
    async fn swap_in(
        &self,
        manifest: &Manifest,
        cache: &Path,
        swaps: Vec<Value>,
    ) -> Result<(), StateError> {
        self.desktop("stop").await?;
        let swapped = self.swap_staged(manifest, cache, swaps).await;
        let started = self.desktop("start").await;
        swapped?;
        started.map_err(StateError::Failed)
    }

    async fn swap_staged(
        &self,
        manifest: &Manifest,
        cache: &Path,
        swaps: Vec<Value>,
    ) -> Result<(), StateError> {
        for swap in swaps {
            self.tool("state_swap", swap).await?;
        }
        if manifest.agent_db.is_some() {
            self.store.restore_from(cache.join("agent.db")).await?;
        }
        Ok(())
    }

    /// Stops or starts the desktop session unit (the contract grants cbagent exactly this).
    async fn desktop(&self, verb: &str) -> Result<(), String> {
        let Some(unit) = self.desktop_unit else {
            return Ok(());
        };
        let status = tokio::process::Command::new("systemctl")
            .args([verb, unit])
            .status()
            .await
            .map_err(|e| format!("systemctl {verb} {unit}: {e}"))?;
        if status.success() {
            Ok(())
        } else {
            Err(format!("systemctl {verb} {unit}: {status}"))
        }
    }

    async fn seed_known(&self, manifest: &Manifest, filled: &Filled) -> Result<(), String> {
        let restored: HashMap<String, &FileRecord> = manifest
            .files
            .iter()
            .filter(|f| f.entry.kind == Kind::File)
            .map(|f| (format!("{}/{}", f.entry.root, f.entry.path), f))
            .collect();
        let mut files = HashMap::new();
        for e in self.walk().await? {
            let key = format!("{}/{}", e.root, e.path);
            let (Some(r), Some(ctime_ns)) = (restored.get(&key), e.ctime_ns) else {
                continue;
            };
            let unchanged = e.size == r.entry.size && e.mtime_ms == r.entry.mtime_ms;
            let chunks = r
                .chunks
                .iter()
                .map(|id| (id.clone(), filled.sizes.get(id).copied().unwrap_or(0)))
                .collect();
            let backup = filled.sqlite.contains(&key);
            files.insert(
                key,
                Reuse {
                    size: e.size,
                    mtime_ms: e.mtime_ms,
                    ctime_ns,
                    chunks,
                    compare_only: !unchanged || backup,
                    backup,
                    packed: r.packed.clone(),
                },
            );
        }
        self.save_known(&Known {
            key_id: manifest.key_id.clone(),
            chunks: referenced(manifest).into_iter().collect(),
            files,
        })
        .await
    }

    async fn fetch_chunk(
        &self,
        keys: &Arc<Keys>,
        id: &str,
        url: &str,
        gets: &Semaphore,
        filled: &Mutex<Filled>,
    ) -> Result<Vec<u8>, String> {
        let slot = gets
            .acquire()
            .await
            .map_err(|e| format!("transfer slot: {e}"))?;
        let sealed = get_retrying(&self.http, url)
            .await
            .map_err(|e| format!("chunk {id}: {e}"))?;
        let size = sealed.len() as u64;
        let keys = Arc::clone(keys);
        let owned = id.to_owned();
        let (owned, plain) = tokio::task::spawn_blocking(move || {
            keys.open(&owned, &sealed, u64::from(CHUNK_MAX))
                .map(|p| (owned, p))
        })
        .await
        .map_err(|e| format!("open task: {e}"))??;
        drop(slot);
        let mut f = filled.lock().await;
        f.meter.add(size).await;
        f.sizes.insert(owned, plain.len() as u64);
        Ok(plain)
    }
}

/// The first message of a restore stream with its manifest opened.
struct Opened {
    keys: Arc<Keys>,
    manifest: Manifest,
    manifest_id: String,
    gets: Vec<pb::PresignedGet>,
    scope: Option<pb::RestoreScope>,
}

struct Filled {
    meter: Meter,
    sizes: HashMap<String, u64>,
    sqlite: HashSet<String>,
}

struct Target<'a> {
    dest: Dest<'a>,
    chunks: &'a [String],
}

/// Where restored bytes go: a staged path written as `user`, a local file, or the staged files of one pack.
enum Dest<'a> {
    Staged(PathBuf, &'a Entry),
    Local(PathBuf),
    Packed(Vec<Member<'a>>),
}

struct Member<'a> {
    path: PathBuf,
    entry: &'a Entry,
    packed: &'a Packed,
}

/// One chunk of a target and the url it comes from; a shared chunk is fetched once.
enum Part {
    Once {
        id: String,
        url: String,
    },
    Shared {
        id: String,
        url: String,
        cell: Arc<OnceCell<()>>,
    },
}

enum Sink {
    Remote(FileWriter),
    Local(tokio::fs::File),
}

impl Sink {
    async fn send(&mut self, data: &[u8]) -> Result<(), String> {
        match self {
            Self::Remote(w) => w.send(data).await,
            Self::Local(f) => f.write_all(data).await.map_err(|e| format!("write: {e}")),
        }
    }

    async fn finish(self) -> Result<(), String> {
        match self {
            Self::Remote(w) => w.finish().await,
            Self::Local(mut f) => f.flush().await.map_err(|e| format!("flush: {e}")),
        }
    }
}

struct Meter {
    msg: pb::TransferProgress,
    tx: mpsc::Sender<pb::TransferProgress>,
}

impl Meter {
    fn new(total_chunks: usize, tx: mpsc::Sender<pb::TransferProgress>) -> Self {
        Self {
            msg: pb::TransferProgress {
                total_chunks: u32::try_from(total_chunks).unwrap_or(u32::MAX),
                ..Default::default()
            },
            tx,
        }
    }

    async fn add(&mut self, bytes: u64) {
        self.msg.done_bytes += bytes;
        self.msg.done_chunks += 1;
        if self.msg.total_bytes < self.msg.done_bytes {
            self.msg.total_bytes = self.msg.done_bytes;
        }
        let _ = self.tx.send(self.msg.clone()).await;
    }

    async fn finish(&mut self, manifest_id: &str) {
        self.msg.finished = true;
        manifest_id.clone_into(&mut self.msg.manifest_id);
        let _ = self.tx.send(self.msg.clone()).await;
    }
}

fn stage<'a>(
    records: impl IntoIterator<Item = (PathBuf, &'a FileRecord)>,
    staging: &Path,
    targets: &mut Vec<Target<'a>>,
) -> (Value, Value) {
    let mut dirs = vec![json!({"path": staging, "mode": 0o700})];
    let mut links = Vec::new();
    let mut modes = Vec::new();
    for (path, r) in records {
        match (r.entry.kind, &r.packed) {
            (Kind::Dir, _) => {
                dirs.push(json!({"path": path, "mode": r.entry.mode | 0o700}));
                modes.push(json!({"path": path, "mode": r.entry.mode}));
            }
            (Kind::Symlink, _) => links.push(json!({
                "path": path,
                "target": r.entry.target.as_deref().unwrap_or_default(),
            })),
            (Kind::File, None) => targets.push(Target {
                dest: Dest::Staged(path, &r.entry),
                chunks: &r.chunks,
            }),
            (Kind::File, Some(packed)) => {
                let member = Member {
                    path,
                    entry: &r.entry,
                    packed,
                };
                // a plan writes a pack's files next to each other; apart, they only cost a cached fetch
                match targets.last_mut() {
                    Some(Target {
                        dest: Dest::Packed(members),
                        chunks,
                    }) if *chunks == r.chunks.as_slice() => members.push(member),
                    _ => targets.push(Target {
                        dest: Dest::Packed(vec![member]),
                        chunks: &r.chunks,
                    }),
                }
            }
        }
    }
    let mut first = json!({"dirs": null, "symlinks": []});
    first["dirs"] = dirs.into();
    let mut last = json!({"dirs": [], "symlinks": null, "modes": null});
    last["symlinks"] = links.into();
    last["modes"] = modes.into();
    (first, last)
}

/// `path` without its prefix and root: `/home/user` is `home/user`, and `C:\Users\user` is `Users\user`.
fn relative(path: &Path) -> PathBuf {
    path.components()
        .filter(|c| matches!(c, Component::Normal(_)))
        .collect()
}

/// The manifest's records under the scope's paths, each with its root; refuses a target that is not one plain folder name, a path outside the roots, and a path the manifest lacks.
fn select<'a>(
    roots: &'a [Root],
    manifest: &'a Manifest,
    scope: &pb::RestoreScope,
) -> Result<Vec<(&'a Root, &'a FileRecord)>, StateError> {
    let t = &scope.target;
    if t.is_empty() || t.starts_with('.') || t.contains(['/', '\0']) {
        return Err(StateError::Invalid(format!("invalid target {t:?}")));
    }
    if scope.paths.is_empty() {
        return Err(StateError::Invalid("no path to restore".to_owned()));
    }
    let wanted = scope
        .paths
        .iter()
        .map(|p| scope_path(roots, p))
        .collect::<Result<Vec<_>, _>>()?;
    let mut found = vec![false; wanted.len()];
    let mut out = Vec::new();
    for f in &manifest.files {
        let mut hit = None;
        for (i, (root, rel)) in wanted.iter().enumerate() {
            let under = rel.is_empty()
                || f.entry.path == *rel
                || f.entry
                    .path
                    .strip_prefix(rel.as_str())
                    .is_some_and(|r| r.starts_with('/'));
            if f.entry.root == root.name && under {
                found[i] = true;
                hit = Some(*root);
            }
        }
        if let Some(root) = hit {
            out.push((root, f));
        }
    }
    if let Some(i) = found.iter().position(|f| !f) {
        return Err(StateError::Invalid(format!(
            "{} is not in the snapshot",
            scope.paths[i]
        )));
    }
    Ok(out)
}

/// Splits an absolute box path into its root and the path relative to it; no `.`, `..` or empty parts.
fn scope_path<'a>(roots: &'a [Root], path: &str) -> Result<(&'a Root, String), StateError> {
    let invalid = || StateError::Invalid(format!("invalid path {path:?}"));
    let trimmed = path.strip_suffix('/').unwrap_or(path);
    let rest = trimmed.strip_prefix('/').ok_or_else(invalid)?;
    if rest
        .split('/')
        .any(|c| c.is_empty() || c == "." || c == "..")
    {
        return Err(invalid());
    }
    roots
        .iter()
        .find_map(|r| {
            let rel = Path::new(trimmed).strip_prefix(&r.path).ok()?;
            Some((r, rel.to_str()?.to_owned()))
        })
        .or_else(|| logical_path(roots, trimmed))
        .ok_or_else(invalid)
}

/// The root and relative path of a path in the api's layout of the roots, whatever their paths on this box.
fn logical_path<'a>(roots: &'a [Root], path: &str) -> Option<(&'a Root, String)> {
    API_ROOTS.iter().find_map(|(name, prefix)| {
        let rel = path.strip_prefix(prefix)?;
        let rel = if rel.is_empty() {
            rel
        } else {
            rel.strip_prefix('/')?
        };
        Some((roots.iter().find(|r| r.name == *name)?, rel.to_owned()))
    })
}

/// The path the api names `root` by.
fn api_path(root: &Root) -> &Path {
    API_ROOTS
        .iter()
        .find(|(name, _)| *name == root.name)
        .map_or(&root.path, |(_, p)| Path::new(p))
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use tokio::io::AsyncReadExt;

    use super::*;
    use crate::state::default_roots;
    use crate::state::tests::test_engine;

    #[cfg(windows)]
    #[test]
    fn a_windows_scope_path_names_its_root_by_name_or_by_path() {
        let roots = default_roots(Path::new(r"C:\Users\u"), Path::new(r"C:\workspace"));
        let (root, rel) = scope_path(&roots, "/workspace/gate/state.txt").unwrap();
        assert_eq!(
            (root.name.as_str(), rel.as_str()),
            ("workspace", "gate/state.txt")
        );
        let (root, rel) = scope_path(&roots, "/home/user/Documents").unwrap();
        assert_eq!((root.name.as_str(), rel.as_str()), ("home", "Documents"));
        assert!(scope_path(&roots, "/home/Documents").is_err());
        assert!(scope_path(&roots, "/elsewhere/x").is_err());
    }

    #[test]
    fn a_scope_path_in_the_api_layout_names_its_root_whatever_the_roots_path() {
        let roots = default_roots(Path::new("/Users/u"), Path::new("/workspace"));
        let (root, rel) = scope_path(&roots, "/home/user/Documents/a.txt").unwrap();
        assert_eq!(
            (root.name.as_str(), rel.as_str()),
            ("home", "Documents/a.txt")
        );
        let (root, rel) = scope_path(&roots, "/home/user/").unwrap();
        assert_eq!((root.name.as_str(), rel.as_str()), ("home", ""));
        let (root, rel) = scope_path(&roots, "/workspace/x").unwrap();
        assert_eq!((root.name.as_str(), rel.as_str()), ("workspace", "x"));
        for bad in ["/home/userx/a", "/home/Documents", "/elsewhere/x"] {
            assert!(scope_path(&roots, bad).is_err(), "{bad}");
        }
        assert_eq!(relative(api_path(&roots[0])), Path::new("home/user"));
    }

    #[test]
    fn a_restored_root_lands_under_its_path_without_prefix_or_root() {
        assert_eq!(relative(Path::new("/home/user")), Path::new("home/user"));
        #[cfg(windows)]
        assert_eq!(
            relative(Path::new(r"C:\Users\user")),
            Path::new(r"Users\user")
        );
    }

    #[test]
    fn a_chunk_keeps_its_transfer_slot_until_it_is_decrypted() {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .max_blocking_threads(1)
            .build()
            .unwrap();
        runtime.block_on(async {
            let dir = tempfile::tempdir().unwrap();
            let engine = test_engine(dir.path(), dir.path().join("toolhost.sock")).await;
            let keys = Arc::new(Keys::derive(&[7u8; 32]).unwrap());
            let plain = b"chunk body".to_vec();
            let id = keys.id(&plain).unwrap();
            let sealed = keys.seal(&id, &plain).unwrap();
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let url = format!("http://{}/chunk", listener.local_addr().unwrap());
            let (received, body_received) = tokio::sync::oneshot::channel();
            tokio::spawn(async move {
                let (mut conn, _) = listener.accept().await.unwrap();
                let mut request = [0u8; 1024];
                let _ = conn.read(&mut request).await.unwrap();
                let head = format!(
                    "HTTP/1.1 200 OK\r\nconnection: close\r\ncontent-length: {}\r\n\r\n",
                    sealed.len()
                );
                conn.write_all(head.as_bytes()).await.unwrap();
                conn.write_all(&sealed).await.unwrap();
                while conn.read(&mut request).await.unwrap() > 0 {}
                received.send(()).unwrap();
            });
            let (release, held) = std::sync::mpsc::channel::<()>();
            let blocker = tokio::task::spawn_blocking(move || held.recv().unwrap());
            let (tx, _progress) = mpsc::channel(8);
            let filled = Mutex::new(Filled {
                meter: Meter::new(1, tx),
                sizes: HashMap::new(),
                sqlite: HashSet::new(),
            });
            let gets = Semaphore::new(1);
            let mut fetch = std::pin::pin!(engine.fetch_chunk(&keys, &id, &url, &gets, &filled));
            tokio::select! {
                done = &mut fetch => panic!("the chunk finished before its decryption ran: {done:?}"),
                received = body_received => received.unwrap(),
            }
            let early = tokio::time::timeout(Duration::from_millis(200), &mut fetch).await;
            assert!(early.is_err(), "decryption has no thread to run on yet");
            assert_eq!(
                gets.available_permits(),
                0,
                "the slot is free before decryption"
            );
            release.send(()).unwrap();
            blocker.await.unwrap();
            assert_eq!(fetch.await.unwrap(), plain);
            assert_eq!(gets.available_permits(), 1);
        });
    }
}
