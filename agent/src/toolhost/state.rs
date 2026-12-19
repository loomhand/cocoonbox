//! State-layer file access as `user`: walk, streamed reads and writes, directory setup and atomic swaps.

use std::collections::HashSet;
use std::fs::{self, FileTimes};
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use rusqlite::backup::{Backup, StepResult};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

use super::names;
use super::rpc::{self, Output, Stamp};
use crate::sys;

pub const SQLITE_MAGIC: &[u8; 16] = b"SQLite format 3\0";
pub(crate) const TRASH_PREFIX: &str = ".cb-trash-";

const READ_BLOCK: usize = 1 << 20;
const PLACE_TRIES: u32 = 100;
const BACKUP_STEP_PAGES: i32 = 100;
const BACKUP_RESTARTS: u32 = 10;

/// A tree to walk, named in the manifest.
#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct Root {
    pub name: String,
    pub path: PathBuf,
    /// Relative path prefixes left out of this root alone, e.g. `Library` of a macOS home.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub excluded: Vec<String>,
}

/// Paths left out of a snapshot, matched against `/`-separated paths relative to a root.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
pub struct Excludes {
    /// Relative path prefixes, e.g. `.cache`.
    pub prefixes: Vec<String>,
    /// Exact path components anywhere, e.g. `Code Cache`.
    pub names: Vec<String>,
    /// Leading characters of a file name, e.g. `Singleton`.
    pub name_prefixes: Vec<String>,
    /// Trailing characters of a file name, e.g. `-shm`.
    #[serde(default)]
    pub name_suffixes: Vec<String>,
}

impl Excludes {
    /// Whether `rel` is excluded.
    pub fn matches(&self, rel: &str) -> bool {
        self.prefixes.iter().any(|p| under(rel, p))
            || rel.split('/').any(|c| self.names.iter().any(|n| n == c))
            || rel.rsplit('/').next().is_some_and(|f| {
                self.name_prefixes.iter().any(|p| f.starts_with(p.as_str()))
                    || self.name_suffixes.iter().any(|x| f.ends_with(x.as_str()))
            })
    }
}

/// One walked entry.
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
pub struct Entry {
    pub root: String,
    pub path: String,
    pub kind: Kind,
    pub mode: u32,
    pub mtime_ms: i64,
    pub size: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target: Option<String>,
    /// Change time of a file; the plan's reuse key, kept out of the manifest.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ctime_ns: Option<i64>,
}

/// Kinds of entries a snapshot keeps; sockets, fifos and devices are skipped.
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Kind {
    File,
    Dir,
    Symlink,
}

/// A file listing absolute paths to leave out, one per line; only lines under the root named `root` count.
#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct Listed {
    pub file: PathBuf,
    pub root: String,
}

#[derive(Deserialize)]
struct WalkArgs {
    roots: Vec<Root>,
    #[serde(default)]
    excludes: Excludes,
    listed: Option<Listed>,
}

#[derive(Deserialize)]
struct ReadArgs {
    #[serde(deserialize_with = "names::path")]
    path: PathBuf,
    #[serde(default)]
    sqlite_backup: bool,
}

#[derive(Deserialize)]
struct WriteArgs {
    #[serde(deserialize_with = "names::path")]
    path: PathBuf,
    mode: u32,
    mtime_ms: i64,
}

#[derive(Deserialize)]
struct ApplyArgs {
    #[serde(default)]
    dirs: Vec<DirSpec>,
    #[serde(default)]
    symlinks: Vec<LinkSpec>,
    /// Final directory modes, set last and deepest first so a read-only directory never blocks its contents.
    #[serde(default)]
    modes: Vec<DirSpec>,
}

#[derive(Deserialize)]
struct DirSpec {
    #[serde(deserialize_with = "names::path")]
    path: PathBuf,
    mode: u32,
}

#[derive(Deserialize)]
struct LinkSpec {
    #[serde(deserialize_with = "names::path")]
    path: PathBuf,
    #[serde(deserialize_with = "names::path")]
    target: PathBuf,
}

#[derive(Deserialize)]
struct SwapArgs {
    root: PathBuf,
    staging: PathBuf,
    names: Vec<String>,
    #[serde(default)]
    keep: Vec<String>,
    #[serde(default)]
    excludes: Excludes,
}

#[derive(Deserialize)]
struct PlaceArgs {
    staging: PathBuf,
    dir: PathBuf,
    name: String,
}

#[derive(Deserialize)]
struct DiscardArgs {
    staging: PathBuf,
}

/// `state_walk`: every file, directory and symlink under the roots, sorted, minus exclusions, as JSON in data frames.
pub async fn walk<W: AsyncWrite + Unpin>(args: Value, w: &mut W) -> Result<(), String> {
    let a: WalkArgs = rpc::parse(args)?;
    let entries = tokio::task::spawn_blocking(move || {
        let mut out = Vec::new();
        for root in &a.roots {
            let skip = a
                .listed
                .as_ref()
                .filter(|l| l.root == root.name)
                .map(|l| listed_paths(&l.file, &root.path))
                .unwrap_or_default();
            walk_root(root, &a.excludes, &skip, &mut out);
        }
        out.sort_by(|a, b| (&a.root, &a.path).cmp(&(&b.root, &b.path)));
        out
    })
    .await
    .map_err(|e| format!("walk task: {e}"))?;
    send_walk(&entries, w).await
}

/// `state_read`: a stamp frame, the file (with `sqlite_backup`, an online backup of it) as data frames, then a later stamp.
pub async fn read<W: AsyncWrite + Unpin>(args: Value, w: &mut W) -> Result<(), String> {
    let a: ReadArgs = rpc::parse(args)?;
    if a.sqlite_backup
        && let Some(copy) = sqlite_backup(&a.path).await
    {
        let result = stream_backup(&copy, w).await;
        let _ = tokio::fs::remove_file(&copy).await;
        return result;
    }
    let mut file = match tokio::fs::File::open(&a.path).await {
        Ok(f) => f,
        Err(e) => {
            let stamp = Stamp {
                error: Some(format!("open {}: {e}", a.path.display())),
                ..Stamp::default()
            };
            return rpc::write_frame(w, &stamp).await;
        }
    };
    rpc::write_frame(w, &stamp_of(&a.path).await).await?;
    send_blocks(&mut file, &a.path, w).await?;
    rpc::write_frame(w, &stamp_of(&a.path).await).await?;
    w.flush().await.map_err(|e| format!("flush: {e}"))
}

/// `state_write`: data frames into a new file at `path`, then mode and mtime.
pub async fn write<R: AsyncRead + Unpin>(args: Value, r: &mut R) -> Output {
    let a: WriteArgs = match rpc::parse(args) {
        Ok(a) => a,
        Err(e) => return Output::error(e),
    };
    match write_file(&a, r).await {
        Ok(n) => Output::text(format!("wrote {n} bytes")),
        Err(e) => Output::error(e),
    }
}

/// `state_apply`: creates directories and symlinks, then sets directory modes.
pub async fn apply(args: Value) -> Result<String, String> {
    let mut a: ApplyArgs = rpc::parse(args)?;
    tokio::task::spawn_blocking(move || {
        for d in &a.dirs {
            fs::create_dir_all(&d.path).map_err(|e| format!("mkdir {}: {e}", d.path.display()))?;
            sys::set_mode(&d.path, d.mode)
                .map_err(|e| format!("chmod {}: {e}", d.path.display()))?;
        }
        for l in &a.symlinks {
            if let Some(parent) = l.path.parent() {
                fs::create_dir_all(parent)
                    .map_err(|e| format!("mkdir {}: {e}", parent.display()))?;
            }
            let _ = fs::remove_file(&l.path);
            sys::symlink(&l.target, &l.path)
                .map_err(|e| format!("symlink {}: {e}", l.path.display()))?;
        }
        a.modes
            .sort_by_key(|m| std::cmp::Reverse(m.path.components().count()));
        for m in &a.modes {
            sys::set_mode(&m.path, m.mode)
                .map_err(|e| format!("chmod {}: {e}", m.path.display()))?;
        }
        Ok(format!(
            "{} dirs, {} symlinks, {} modes",
            a.dirs.len(),
            a.symlinks.len(),
            a.modes.len()
        ))
    })
    .await
    .map_err(|e| format!("apply task: {e}"))?
}

/// `state_swap`: renames each staged top-level entry into `root`, trashes entries absent from the snapshot except `keep`, removes staging.
pub async fn swap(args: Value) -> Result<String, String> {
    let a: SwapArgs = rpc::parse(args)?;
    tokio::task::spawn_blocking(move || swap_blocking(&a))
        .await
        .map_err(|e| format!("swap task: {e}"))?
}

/// `state_place`: renames `staging` to the first free name of `name`, `name-2`, ... in `dir`, and returns it.
pub async fn place(args: Value) -> Result<String, String> {
    let a: PlaceArgs = rpc::parse(args)?;
    tokio::task::spawn_blocking(move || {
        for n in 1..=PLACE_TRIES {
            let name = if n == 1 {
                a.name.clone()
            } else {
                format!("{}-{n}", a.name)
            };
            let target = a.dir.join(&name);
            match sys::rename_new(&a.staging, &target) {
                Ok(()) => return Ok(name),
                Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {}
                Err(e) => {
                    return Err(format!(
                        "rename {} to {}: {e}",
                        a.staging.display(),
                        target.display()
                    ));
                }
            }
        }
        Err(format!("{} and {PLACE_TRIES} variants exist", a.name))
    })
    .await
    .map_err(|e| format!("place task: {e}"))?
}

pub async fn discard(args: Value) -> Result<String, String> {
    let a: DiscardArgs = rpc::parse(args)?;
    tokio::task::spawn_blocking(move || {
        remove_tree(&a.staging).map_err(|e| format!("remove {}: {e}", a.staging.display()))
    })
    .await
    .map_err(|e| format!("discard task: {e}"))??;
    Ok("discarded".to_owned())
}

async fn send_walk<W: AsyncWrite + Unpin>(entries: &[Entry], w: &mut W) -> Result<(), String> {
    let body = serde_json::to_vec(entries).map_err(|e| format!("encode walk: {e}"))?;
    for block in body.chunks(READ_BLOCK) {
        rpc::write_data(w, block).await?;
    }
    rpc::write_data(w, &[]).await
}

async fn stream_backup<W: AsyncWrite + Unpin>(copy: &Path, w: &mut W) -> Result<(), String> {
    let mut stamp = stamp_of(copy).await;
    stamp.backup = true;
    rpc::write_frame(w, &stamp).await?;
    let mut file = tokio::fs::File::open(copy)
        .await
        .map_err(|e| format!("open {}: {e}", copy.display()))?;
    send_blocks(&mut file, copy, w).await?;
    rpc::write_frame(w, &stamp).await?;
    w.flush().await.map_err(|e| format!("flush: {e}"))
}

async fn send_blocks<W: AsyncWrite + Unpin>(
    file: &mut tokio::fs::File,
    path: &Path,
    w: &mut W,
) -> Result<(), String> {
    let mut buf = vec![0u8; READ_BLOCK];
    loop {
        let n = file
            .read(&mut buf)
            .await
            .map_err(|e| format!("read {}: {e}", path.display()))?;
        if n == 0 {
            break;
        }
        rpc::write_data(w, &buf[..n]).await?;
    }
    rpc::write_data(w, &[]).await
}

/// An online-backup copy of the SQLite database at `path`; `None` when it is no SQLite database or is locked.
async fn sqlite_backup(path: &Path) -> Option<PathBuf> {
    let mut head = [0u8; 16];
    let mut f = tokio::fs::File::open(path).await.ok()?;
    f.read_exact(&mut head).await.ok()?;
    if &head != SQLITE_MAGIC {
        return None;
    }
    let src = path.to_path_buf();
    let dst = std::env::temp_dir().join(crate::new_id("cb-sqlite"));
    let copy = dst.clone();
    let done = tokio::task::spawn_blocking(move || {
        let flags =
            rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_NO_MUTEX;
        let conn = rusqlite::Connection::open_with_flags(&src, flags)?;
        conn.busy_timeout(Duration::from_millis(500))?;
        run_backup(&conn, &copy)
    })
    .await
    .ok()?;
    match done {
        Ok(true) => Some(dst),
        _ => {
            let _ = tokio::fs::remove_file(&dst).await;
            None
        }
    }
}

fn run_backup(src: &rusqlite::Connection, dst: &Path) -> rusqlite::Result<bool> {
    let mut dst = rusqlite::Connection::open(dst)?;
    let backup = Backup::new(src, &mut dst)?;
    let (mut remaining, mut restarts) = (i32::MAX, 0);
    loop {
        match backup.step(BACKUP_STEP_PAGES)? {
            StepResult::Done => return Ok(true),
            StepResult::More => {
                let left = backup.progress().remaining;
                restarts += u32::from(left >= remaining);
                if restarts > BACKUP_RESTARTS {
                    return Ok(backup.step(-1)? == StepResult::Done);
                }
                remaining = left;
            }
            _ => return Ok(false),
        }
    }
}

fn swap_blocking(a: &SwapArgs) -> Result<String, String> {
    let trash = a
        .root
        .join(format!("{TRASH_PREFIX}{}", uuid::Uuid::new_v4().simple()));
    fs::create_dir_all(&trash).map_err(|e| format!("mkdir {}: {e}", trash.display()))?;
    let removed = swap_moves(a, &trash)?;
    if let Err(e) = remove_tree(&trash) {
        eprintln!("toolhost: state_swap: remove {}: {e}", trash.display());
    }
    let _ = remove_tree(&a.staging);
    Ok(format!(
        "swapped {} entries, removed {removed}",
        a.names.len()
    ))
}

/// A swap's renames; returns how many absent entries went to `trash` (excluded and dir-link ones stay).
fn swap_moves(a: &SwapArgs, trash: &Path) -> Result<usize, String> {
    let staging_name = a
        .staging
        .file_name()
        .map(|n| n.to_string_lossy().into_owned());
    let trash_name = trash.file_name().map(|n| n.to_string_lossy().into_owned());
    let current = fs::read_dir(&a.root).map_err(|e| format!("list {}: {e}", a.root.display()))?;
    let mut removed = 0;
    for entry in current.flatten() {
        let file_name = entry.file_name();
        let name = names::text(&file_name);
        let special = Some(&name) == staging_name.as_ref()
            || Some(&name) == trash_name.as_ref()
            || name.starts_with(TRASH_PREFIX);
        let unwalked =
            a.excludes.matches(&name) || entry.file_type().is_ok_and(|t| sys::is_dir_link(&t));
        let kept =
            a.keep.contains(&name) || a.keep.iter().any(|k| *k == file_name.to_string_lossy());
        if special || unwalked || kept || a.names.contains(&name) {
            continue;
        }
        move_entry(&entry.path(), &trash.join(&file_name))
            .map_err(|e| format!("move aside {name}: {e}"))?;
        removed += 1;
    }
    for name in a.names.iter().filter(|n| !n.starts_with(TRASH_PREFIX)) {
        let native = names::native(name);
        let target = a.root.join(&native);
        if fs::symlink_metadata(&target).is_ok() {
            move_entry(&target, &trash.join(&native))
                .map_err(|e| format!("move aside {name}: {e}"))?;
        }
        move_entry(&a.staging.join(&native), &target)
            .map_err(|e| format!("swap in {name}: {e}"))?;
    }
    Ok(removed)
}

fn move_entry(from: &Path, to: &Path) -> std::io::Result<()> {
    let err = match fs::rename(from, to) {
        Err(e) if e.kind() == std::io::ErrorKind::PermissionDenied => e,
        other => return other,
    };
    let meta = fs::symlink_metadata(from)?;
    let mode = sys::mode(&meta);
    if !meta.is_dir() || mode & 0o200 != 0 {
        return Err(err);
    }
    sys::set_mode(from, mode | 0o200)?;
    if let Err(e) = fs::rename(from, to) {
        let _ = sys::set_mode(from, mode);
        return Err(e);
    }
    sys::set_mode(to, mode)
}

/// Removes the tree at `path`; directories without owner write, such as a Go module cache, get it first.
fn remove_tree(path: &Path) -> std::io::Result<()> {
    match fs::remove_dir_all(path) {
        Err(e) if e.kind() == std::io::ErrorKind::PermissionDenied => {
            open_up(path);
            fs::remove_dir_all(path)
        }
        other => other,
    }
}

fn open_up(dir: &Path) {
    let Ok(meta) = fs::symlink_metadata(dir) else {
        return;
    };
    if !meta.is_dir() {
        return;
    }
    let mode = sys::mode(&meta);
    if mode & 0o700 != 0o700 {
        let _ = sys::set_mode(dir, mode | 0o700);
    }
    if let Ok(entries) = fs::read_dir(dir) {
        for entry in entries.flatten() {
            open_up(&entry.path());
        }
    }
}

async fn write_file<R: AsyncRead + Unpin>(a: &WriteArgs, r: &mut R) -> Result<u64, String> {
    if let Some(parent) = a.path.parent() {
        tokio::fs::create_dir_all(parent)
            .await
            .map_err(|e| format!("mkdir {}: {e}", parent.display()))?;
    }
    let mut file = tokio::fs::File::create(&a.path)
        .await
        .map_err(|e| format!("create {}: {e}", a.path.display()))?;
    let mut n = 0u64;
    while let Some(data) = rpc::read_data(r).await? {
        file.write_all(&data)
            .await
            .map_err(|e| format!("write {}: {e}", a.path.display()))?;
        n += data.len() as u64;
    }
    file.flush()
        .await
        .map_err(|e| format!("flush {}: {e}", a.path.display()))?;
    let file = file.into_std().await;
    sys::set_file_mode(&file, a.mode).map_err(|e| format!("chmod {}: {e}", a.path.display()))?;
    let mtime = UNIX_EPOCH + Duration::from_millis(u64::try_from(a.mtime_ms).unwrap_or(0));
    file.set_times(FileTimes::new().set_modified(mtime))
        .map_err(|e| format!("set mtime {}: {e}", a.path.display()))?;
    Ok(n)
}

/// The lines of `file` that name a path strictly under `root`, relative to it; a missing file lists nothing.
fn listed_paths(file: &Path, root: &Path) -> HashSet<String> {
    let Ok(text) = fs::read_to_string(file) else {
        return HashSet::new();
    };
    text.lines()
        .filter_map(|l| Path::new(l.trim_end_matches('/')).strip_prefix(root).ok())
        .filter(|rel| {
            rel.components().next().is_some()
                && rel
                    .components()
                    .all(|c| matches!(c, std::path::Component::Normal(_)))
        })
        .filter_map(|rel| rel.to_str().map(str::to_owned))
        .collect()
}

fn walk_root(root: &Root, excludes: &Excludes, skip: &HashSet<String>, out: &mut Vec<Entry>) {
    let mut stack = vec![(root.path.clone(), String::new())];
    while let Some((dir, rel)) = stack.pop() {
        let Ok(read) = fs::read_dir(&dir) else {
            continue;
        };
        for child in read.flatten() {
            let name = names::text(&child.file_name());
            let path = if rel.is_empty() {
                name
            } else {
                format!("{rel}/{name}")
            };
            if excludes.matches(&path)
                || root.excluded.iter().any(|p| under(&path, p))
                || skip.contains(&path)
            {
                continue;
            }
            let full = child.path();
            let Ok(meta) = fs::symlink_metadata(&full) else {
                continue;
            };
            let ft = meta.file_type();
            let (kind, target) = if sys::is_dir_link(&ft) {
                continue;
            } else if ft.is_symlink() {
                let target = fs::read_link(&full)
                    .ok()
                    .map(|t| names::text(t.as_os_str()));
                (Kind::Symlink, target)
            } else if ft.is_dir() {
                stack.push((full.clone(), path.clone()));
                (Kind::Dir, None)
            } else if ft.is_file() {
                (Kind::File, None)
            } else {
                continue;
            };
            out.push(Entry {
                root: root.name.clone(),
                path,
                kind,
                mode: sys::mode(&meta),
                mtime_ms: mtime_ms(meta.modified().ok()),
                size: if kind == Kind::File { meta.len() } else { 0 },
                target,
                ctime_ns: (kind == Kind::File)
                    .then(|| sys::ctime_ns(&full, &meta))
                    .flatten(),
            });
        }
    }
}

async fn stamp_of(path: &Path) -> Stamp {
    match tokio::fs::metadata(path).await {
        Ok(m) => Stamp {
            size: m.len(),
            mtime_ms: mtime_ms(m.modified().ok()),
            error: None,
            backup: false,
        },
        Err(e) => Stamp {
            error: Some(format!("stat {}: {e}", path.display())),
            ..Stamp::default()
        },
    }
}

/// Whether the relative path `rel` is `prefix` or lies under it.
fn under(rel: &str, prefix: &str) -> bool {
    rel.strip_prefix(prefix)
        .is_some_and(|r| r.is_empty() || r.starts_with('/'))
}

fn mtime_ms(t: Option<SystemTime>) -> i64 {
    t.and_then(|t| t.duration_since(UNIX_EPOCH).ok())
        .map_or(0, |d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
}

#[cfg(test)]
#[cfg(unix)]
mod tests {
    use std::os::unix::fs::symlink;

    use super::*;

    fn excludes() -> Excludes {
        Excludes {
            prefixes: vec![".cache".into()],
            names: vec!["Code Cache".into()],
            name_prefixes: vec!["Singleton".into()],
            name_suffixes: vec!["-shm".into()],
        }
    }

    #[test]
    fn excludes_match_prefixes_components_and_name_prefixes() {
        let e = excludes();
        assert!(e.matches(".cache"));
        assert!(e.matches(".cache/fontconfig/x"));
        assert!(!e.matches(".cachex"));
        assert!(e.matches(".config/chrome/Default/Code Cache/js/1"));
        assert!(e.matches(".config/chrome/SingletonLock"));
        assert!(!e.matches(".config/chrome/Default/Cookies"));
        assert!(e.matches(".config/chrome/Default/Cookies-shm"));
    }

    #[tokio::test]
    async fn a_backup_that_keeps_restarting_copies_the_rest_in_one_step() {
        let dir = tempfile::tempdir().unwrap();
        let db = dir.path().join("big.db");
        rusqlite::Connection::open(&db)
            .unwrap()
            .execute_batch(
                "PRAGMA journal_mode=WAL; CREATE TABLE t(v);
                 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 300)
                 INSERT INTO t SELECT zeroblob(4000) FROM n;",
            )
            .unwrap();
        let stuck = dir.path().join("stuck.db");
        fs::copy(&db, &stuck).unwrap();
        fs::write(dir.path().join("stuck.db-wal"), b"").unwrap();
        fs::write(dir.path().join("stuck.db-shm"), [0u8; 32768]).unwrap();
        let conn = rusqlite::Connection::open_with_flags(
            format!("file:{}?readonly_shm=1", stuck.display()),
            rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_URI,
        )
        .unwrap();
        let copy = dir.path().join("copy.db");
        assert!(run_backup(&conn, &copy).unwrap());
        let rows: i64 = rusqlite::Connection::open(&copy)
            .unwrap()
            .query_row("SELECT count(*) FROM t", [], |r| r.get(0))
            .unwrap();
        assert_eq!(rows, 300);
        let healthy = sqlite_backup(&db).await.unwrap();
        fs::remove_file(healthy).unwrap();
    }

    #[tokio::test]
    async fn a_locked_database_is_not_copied() {
        let dir = tempfile::tempdir().unwrap();
        let db = dir.path().join("locked.db");
        let writer = rusqlite::Connection::open(&db).unwrap();
        writer
            .execute_batch("CREATE TABLE t(v); BEGIN EXCLUSIVE; INSERT INTO t VALUES (1);")
            .unwrap();
        assert!(sqlite_backup(&db).await.is_none());
    }

    #[tokio::test]
    async fn walk_lists_files_dirs_and_symlinks_without_excluded_paths() {
        let dir = tempfile::tempdir().unwrap();
        let home = dir.path().join("home");
        fs::create_dir_all(home.join(".cache/x")).unwrap();
        fs::create_dir_all(home.join("docs/Code Cache")).unwrap();
        fs::write(home.join(".cache/x/big"), b"cache").unwrap();
        fs::write(home.join("docs/a.txt"), b"hello").unwrap();
        fs::write(home.join("docs/Code Cache/c"), b"c").unwrap();
        symlink("a.txt", home.join("docs/link")).unwrap();
        let args = serde_json::json!({
            "roots": [{"name": "home", "path": home}],
            "excludes": excludes(),
        });
        let entries = walked(args).await;
        let paths: Vec<(&str, Kind)> = entries.iter().map(|e| (e.path.as_str(), e.kind)).collect();
        assert_eq!(
            paths,
            [
                ("docs", Kind::Dir),
                ("docs/a.txt", Kind::File),
                ("docs/link", Kind::Symlink)
            ]
        );
        assert_eq!(entries[1].size, 5);
        assert_eq!(entries[2].target.as_deref(), Some("a.txt"));
        assert!(entries[1].ctime_ns.is_some());
        assert!(entries[0].ctime_ns.is_none() && entries[2].ctime_ns.is_none());
    }

    #[tokio::test]
    async fn a_root_excludes_its_own_prefixes_and_no_other_root_does() {
        let dir = tempfile::tempdir().unwrap();
        let (home, workspace) = (dir.path().join("home"), dir.path().join("workspace"));
        for root in [&home, &workspace] {
            fs::create_dir_all(root.join("Library/x")).unwrap();
            fs::write(root.join("Library/x/f"), b"f").unwrap();
        }
        fs::create_dir_all(home.join("Libraryx")).unwrap();
        let args = serde_json::json!({
            "roots": [
                {"name": "home", "path": home, "excluded": ["Library"]},
                {"name": "workspace", "path": workspace},
            ],
        });
        let entries = walked(args).await;
        let paths: Vec<(&str, &str)> = entries
            .iter()
            .map(|e| (e.root.as_str(), e.path.as_str()))
            .collect();
        assert_eq!(
            paths,
            [
                ("home", "Libraryx"),
                ("workspace", "Library"),
                ("workspace", "Library/x"),
                ("workspace", "Library/x/f")
            ]
        );
    }

    #[tokio::test]
    async fn a_swap_that_succeeds_leaves_no_trash() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let staging = root.join(".cb-restore");
        fs::create_dir_all(staging.join("docs")).unwrap();
        fs::write(root.join("stray"), b"x").unwrap();
        let args = serde_json::json!({"root": root, "staging": staging, "names": ["docs"]});
        swap(args).await.unwrap();
        let names: Vec<_> = fs::read_dir(&root)
            .unwrap()
            .map(|e| e.unwrap().file_name())
            .collect();
        assert_eq!(names, ["docs"]);
    }

    #[tokio::test]
    async fn a_swap_keeps_excluded_entries_and_names_an_entry_it_cannot_swap_in() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let staging = root.join(".cb-restore");
        fs::create_dir_all(root.join("docs")).unwrap();
        fs::write(root.join("stray"), b"x").unwrap();
        fs::write(root.join("NTUSER.DAT"), b"hive").unwrap();
        fs::create_dir_all(staging.join("docs")).unwrap();
        fs::write(staging.join("docs/new"), b"n").unwrap();
        let excludes = Excludes {
            name_prefixes: vec!["NTUSER.".into()],
            ..Excludes::default()
        };
        let args = serde_json::json!({
            "root": root, "staging": staging, "names": ["docs"], "excludes": excludes,
        });
        swap(args).await.unwrap();
        assert!(root.join("docs/new").exists() && root.join("NTUSER.DAT").exists());
        assert!(!root.join("stray").exists());
        fs::create_dir_all(&staging).unwrap();
        let args = serde_json::json!({"root": root, "staging": staging, "names": ["missing"]});
        let err = swap(args).await.unwrap_err();
        assert!(err.starts_with("swap in missing"), "{err}");
    }

    #[tokio::test]
    async fn swap_replaces_top_level_entries_and_keeps_listed_ones() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let staging = root.join(".cb-restore");
        fs::create_dir_all(root.join("old")).unwrap();
        fs::create_dir_all(root.join("docs")).unwrap();
        fs::create_dir_all(root.join(".cache")).unwrap();
        fs::write(root.join("docs/stale"), b"s").unwrap();
        fs::create_dir_all(staging.join("docs")).unwrap();
        fs::write(staging.join("docs/new"), b"n").unwrap();
        fs::write(staging.join("f"), b"f").unwrap();
        let args = serde_json::json!({
            "root": root, "staging": staging, "names": ["docs", "f"], "keep": [".cache"],
        });
        swap(args).await.unwrap();
        let mut names: Vec<String> = fs::read_dir(&root)
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        names.sort();
        assert_eq!(names, [".cache", "docs", "f"]);
        assert!(root.join("docs/new").exists());
        assert!(!root.join("docs/stale").exists());
    }

    #[tokio::test]
    async fn swap_removes_a_replaced_tree_that_holds_read_only_dirs() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let staging = root.join(".cb-restore");
        let module = root.join("go/pkg/mod/example.com/m@v1.0.0");
        fs::create_dir_all(&module).unwrap();
        fs::write(module.join("go.mod"), b"module m").unwrap();
        for d in [module.as_path(), module.parent().unwrap()] {
            sys::set_mode(d, 0o555).unwrap();
        }
        fs::create_dir_all(staging.join("go")).unwrap();
        fs::write(staging.join("go/new"), b"n").unwrap();
        let args =
            serde_json::json!({"root": root, "staging": staging, "names": ["go"], "keep": []});
        swap(args).await.unwrap();
        let names: Vec<String> = fs::read_dir(&root)
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        assert_eq!(names, ["go"]);
        assert!(root.join("go/new").exists());
    }

    #[tokio::test]
    async fn swap_moves_top_level_dirs_without_owner_write() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().join("root");
        let staging = root.join(".cb-restore");
        for d in ["gone", "lib"] {
            fs::create_dir_all(root.join(d)).unwrap();
            sys::set_mode(&root.join(d), 0o555).unwrap();
        }
        for d in ["lib", "handoff"] {
            fs::create_dir_all(staging.join(d)).unwrap();
            fs::write(staging.join(d).join("new"), b"n").unwrap();
            sys::set_mode(&staging.join(d), 0o555).unwrap();
        }
        let args = serde_json::json!({
            "root": root, "staging": staging, "names": ["lib", "handoff"], "keep": [],
        });
        swap(args).await.unwrap();
        let mut names: Vec<String> = fs::read_dir(&root)
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        names.sort();
        assert_eq!(names, ["handoff", "lib"]);
        for d in ["lib", "handoff"] {
            assert!(root.join(d).join("new").exists(), "{d}");
            assert_eq!(
                sys::mode(&fs::metadata(root.join(d)).unwrap()) & 0o777,
                0o555,
                "{d}"
            );
            sys::set_mode(&root.join(d), 0o755).unwrap();
        }
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn names_that_are_not_utf8_are_walked_with_their_contents() {
        use std::os::unix::ffi::OsStrExt;
        let dir = tempfile::tempdir().unwrap();
        let odd = dir.path().join(std::ffi::OsStr::from_bytes(b"\xce\xc4"));
        fs::create_dir(&odd).unwrap();
        fs::write(odd.join("a.txt"), "x").unwrap();
        let entries = walked(serde_json::json!({
            "roots": [{"name": "home", "path": dir.path()}],
            "excludes": Excludes::default(),
        }))
        .await;
        let kinds: Vec<_> = entries.iter().map(|e| (e.path.as_str(), e.kind)).collect();
        assert_eq!(
            kinds,
            [
                ("\u{10fece}\u{10fec4}", Kind::Dir),
                ("\u{10fece}\u{10fec4}/a.txt", Kind::File)
            ]
        );
    }

    #[tokio::test]
    async fn a_walk_larger_than_a_frame_reaches_the_agent_whole() {
        let dir = tempfile::tempdir().unwrap();
        let socket = crate::testing::endpoint(dir.path(), "toolhost.sock");
        let mut listener = crate::toolhost::bind(&socket, "").unwrap();
        let entry = |i: usize| Entry {
            root: "home".into(),
            path: format!("{}/{i}", "d".repeat(200)),
            kind: Kind::File,
            mode: 0o644,
            mtime_ms: 1,
            size: 1,
            target: None,
            ctime_ns: Some(1),
        };
        let count = 250_000;
        tokio::spawn(async move {
            let mut s = crate::toolhost::accept(&mut listener).await.unwrap();
            let _: rpc::Call = rpc::read_frame(&mut s).await.unwrap();
            let entries: Vec<Entry> = (0..count).map(entry).collect();
            send_walk(&entries, &mut s).await.unwrap();
        });
        let body = rpc::Client::new(socket)
            .walk(serde_json::json!({}))
            .await
            .unwrap();
        assert!(body.len() > rpc::MAX_FRAME, "walk of {} bytes", body.len());
        let got: Vec<Entry> = serde_json::from_slice(&body).unwrap();
        assert_eq!(got.len(), count);
        assert_eq!(got[count - 1], entry(count - 1));
    }

    async fn walked(args: Value) -> Vec<Entry> {
        let mut frames = Vec::new();
        walk(args, &mut frames).await.unwrap();
        let mut r = frames.as_slice();
        let mut body = Vec::new();
        while let Some(data) = rpc::read_data(&mut r).await.unwrap() {
            body.extend_from_slice(&data);
        }
        serde_json::from_slice(&body).unwrap()
    }
}
