use std::collections::{HashMap, HashSet, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};

use bytes::{Bytes, BytesMut};
use fastcdc::v2020::FastCDC;
use futures_util::stream::{self, FuturesUnordered};
use futures_util::{Stream, StreamExt, TryStreamExt};
use sha2::{Digest, Sha256};
use tokio::io::AsyncReadExt;
use tokio::sync::{OwnedSemaphorePermit, Semaphore, TryAcquireError, mpsc};

use super::crypto::Keys;
use super::manifest::{self, Blob, FileRecord, Manifest, Packed};
use super::{
    CHUNK_MAX, Known, MANIFEST_LIMIT, Reuse, StateEngine, StateError, TRANSFERS, referenced,
};
use crate::pb;
use crate::toolhost::rpc::{self, FileReader};
use crate::toolhost::state::{Entry, Kind};

const PLAN_PAGE: usize = 2048;
pub(super) const SPILL_DIR: &str = "spill";
// a spill leaves the larger of this and a twentieth of the disk free for the box's own writes, past agent.db's copy
const SPILL_RESERVE: u64 = 1 << 30;
const CHUNK_MIN: u32 = 256 << 10;
const CHUNK_AVG: u32 = 1 << 20;
// a file below the chunker's minimum would be one chunk, and one GET, of its own
const PACK_BELOW: u64 = CHUNK_MIN as u64;
const PACK_AVG: u64 = 1 << 20;
// keeps a pack of tiny files to a few hundred, the files one changed file makes a plan read again
const PACK_FILE_COST: u64 = 4 << 10;
const PLAN_READS: usize = 4;
const REUSE_AGE_MS: i64 = 1_000;
const SQLITE_SIDECARS: [&str; 2] = ["-wal", "-journal"];

impl StateEngine {
    pub async fn save<S>(
        &self,
        mut reqs: S,
        out: mpsc::Sender<pb::SaveResponse>,
    ) -> Result<(), StateError>
    where
        S: Stream<Item = Result<pb::SaveRequest, String>> + Unpin,
    {
        let _one = self.one.lock().await;
        let req = first_plan(&mut reqs).await?;
        let (keys, key_id) = keys_of(&req)?;
        tokio::fs::create_dir_all(&self.work)
            .await
            .map_err(|e| format!("create {}: {e}", self.work.display()))?;
        let db = self.store.size().await?;
        let offers = Offers::new(out, self.work.join(SPILL_DIR), db);
        let saved = self.save_offering(&req, &keys, key_id, &offers, reqs).await;
        let _ = tokio::fs::remove_dir_all(&offers.spill).await;
        saved
    }

    async fn save_offering<S>(
        &self,
        req: &pb::PlanRequest,
        keys: &Arc<Keys>,
        key_id: &str,
        offers: &Offers,
        mut reqs: S,
    ) -> Result<(), StateError>
    where
        S: Stream<Item = Result<pb::SaveRequest, String>> + Unpin,
    {
        let quiesced = is_quiesced(req);
        let out = &offers.out;
        let answer = self.answer(keys, offers, &mut reqs);
        tokio::pin!(answer);
        let cutting = async {
            let cut = self.cut(keys, key_id, &req.parent, quiesced, offers);
            tokio::pin!(cut);
            tokio::select! {
                cut = &mut cut => cut,
                ended = &mut answer => {
                    // dropped, the cut would leave the agent.db copy its blocking backup still writes
                    offers.close();
                    let _ = cut.await;
                    Err(ended_early(ended))
                }
            }
        };
        let cut = self.while_quiesced(quiesced, cutting).await?;
        tokio::select! {
            drained = offers.drain() => drained?,
            ended = &mut answer => return Err(ended_early(ended)),
        }
        let snapshot_id = cut.response.snapshot_id.clone();
        send_plan(out, cut.response).await?;
        let (manifest, mut progress) = answer.await?;
        self.put_body(&manifest, Bytes::from(cut.manifest)).await?;
        self.save_known(&cut.known).await?;
        progress.finished = true;
        progress.manifest_id = snapshot_id;
        let _ = out
            .send(pb::SaveResponse {
                progress: Some(progress),
                ..Default::default()
            })
            .await;
        Ok(())
    }

    /// Puts the offered chunks as the api answers them, until the manifest put comes after every offer is answered.
    async fn answer<S>(
        &self,
        keys: &Arc<Keys>,
        offers: &Offers,
        reqs: &mut S,
    ) -> Result<(pb::PresignedPut, pb::TransferProgress), String>
    where
        S: Stream<Item = Result<pb::SaveRequest, String>> + Unpin,
    {
        let out = &offers.out;
        let mut puts = FuturesUnordered::new();
        let mut progress = pb::TransferProgress::default();
        let report = |progress: &mut pb::TransferProgress, bytes: u64| {
            progress.done_bytes += bytes;
            progress.done_chunks += 1;
            out.send(pb::SaveResponse {
                progress: Some(progress.clone()),
                ..Default::default()
            })
        };
        loop {
            let req = tokio::select! {
                Some(done) = puts.next() => {
                    let _ = report(&mut progress, done?).await;
                    continue;
                }
                req = reqs.next() => req.ok_or_else(|| "the save stream ended before the manifest".to_owned())??,
            };
            for id in &req.held {
                offers.take(id)?.discard().await;
            }
            for put in req.puts {
                let offered = offers.take(&put.chunk_id)?;
                progress.total_bytes += offered.size();
                progress.total_chunks += 1;
                puts.push(self.put_offered(Arc::clone(keys), put, offered));
            }
            let Some(manifest) = req.manifest else {
                continue;
            };
            while let Some(done) = puts.next().await {
                let _ = report(&mut progress, done?).await;
            }
            let unanswered = offers.unanswered();
            if unanswered > 0 {
                return Err(format!(
                    "the manifest came with {unanswered} offered chunks unanswered"
                ));
            }
            return Ok((manifest, progress));
        }
    }

    async fn put_offered(
        &self,
        keys: Arc<Keys>,
        put: pb::PresignedPut,
        offered: Offered,
    ) -> Result<u64, String> {
        match offered {
            Offered::InMemory(chunk, _slot) => {
                let size = chunk.len() as u64;
                let sealed = seal_off_thread(keys, put.chunk_id.clone(), chunk).await?;
                self.put_body(&put, Bytes::from(sealed)).await?;
                Ok(size)
            }
            Offered::Spilled { path, size, .. } => {
                self.put(put, path.clone()).await?;
                let _ = tokio::fs::remove_file(&path).await;
                Ok(size)
            }
        }
    }

    async fn while_quiesced<T>(
        &self,
        quiesced: bool,
        work: impl Future<Output = Result<T, StateError>>,
    ) -> Result<T, StateError> {
        let quiet = if quiesced {
            Some(self.quiesce().await?)
        } else {
            None
        };
        let result = work.await;
        if let Some(resume) = quiet.and_then(|q| self.resume(q, false)) {
            resume
                .await
                .map_err(|e| StateError::Failed(format!("resume task: {e}")))?;
        }
        result
    }

    async fn cut(
        &self,
        keys: &Arc<Keys>,
        key_id: &str,
        parent: &str,
        quiesced: bool,
        out: &Offers,
    ) -> Result<Cut, StateError> {
        let mut last = if parent.is_empty() {
            Known::default()
        } else {
            self.load_known(key_id).await
        };
        let chunker = Chunker {
            keys: Arc::clone(keys),
            out,
            known: &last.chunks,
            sizes: std::sync::Mutex::new(HashMap::new()),
        };
        let settled_ns = (crate::now_ms() - REUSE_AGE_MS) * 1_000_000;
        let entries = self.walk().await?;
        let roots: HashMap<&str, &Path> = self
            .roots
            .iter()
            .map(|r| (r.name.as_str(), r.path.as_path()))
            .collect();
        let mut files = Vec::with_capacity(entries.len());
        let mut skipped = Vec::new();
        let mut backed_up: HashSet<String> = HashSet::new();
        let mut reuse = HashMap::new();
        let (sidecars, rest): (Vec<Entry>, Vec<Entry>) = entries.into_iter().partition(|e| {
            e.kind == Kind::File && SQLITE_SIDECARS.iter().any(|s| e.path.ends_with(s))
        });
        let baseline = !last.key_id.is_empty();
        let mut before: HashMap<String, Vec<String>> = HashMap::new();
        let mut reread = Vec::new();
        let mut prepare = |mut entry: Entry| {
            let key = format!("{}/{}", entry.root, entry.path);
            let ctime_ns = entry.ctime_ns.take();
            let step = match roots.get(entry.root.as_str()) {
                Some(root) if entry.kind == Kind::File => match last.files.remove(&key) {
                    Some(r) if !packable(&entry) && r.matches(&entry, ctime_ns) => Step::Reuse(r),
                    prev => {
                        if let Some(r) = &prev {
                            before.insert(key.clone(), r.content());
                        }
                        let path = root.join(&entry.path);
                        if packable(&entry) && !prev.as_ref().is_some_and(|r| r.backup) {
                            Step::Pack(path, prev)
                        } else {
                            Step::Read(path)
                        }
                    }
                },
                _ => Step::Keep,
            };
            (entry, key, ctime_ns, step)
        };
        let chunker = &chunker;
        for pass in [rest, sidecars] {
            let pass = pass.into_iter().filter(|e| {
                !SQLITE_SIDECARS.iter().any(|s| {
                    e.path
                        .strip_suffix(s)
                        .is_some_and(|base| backed_up.contains(&format!("{}/{base}", e.root)))
                })
            });
            let mut steps = stream::iter(units(pass.map(&mut prepare)))
                .map(|unit| self.read_unit(chunker, unit))
                .buffered(PLAN_READS)
                .map_ok(|prepared| stream::iter(prepared.into_iter().map(Ok::<_, String>)))
                .try_flatten();
            while let Some(done) = steps.next().await {
                let (entry, key, ctime_ns, step) = done?;
                match step {
                    Step::Keep => files.push(FileRecord {
                        entry,
                        chunks: Vec::new(),
                        packed: None,
                    }),
                    Step::Reuse(r) => {
                        chunker.record(&r.chunks);
                        let chunks = r.chunks.iter().map(|(id, _)| id.clone()).collect();
                        let packed = r.packed.clone();
                        reuse.insert(key, r);
                        files.push(FileRecord {
                            entry,
                            chunks,
                            packed,
                        });
                    }
                    Step::Chunked(Some((chunks, packed, backup))) => {
                        if backup {
                            backed_up.insert(key.clone());
                        }
                        let settled = ctime_ns.filter(|c| *c < settled_ns);
                        let r = Reuse {
                            size: entry.size,
                            mtime_ms: entry.mtime_ms,
                            ctime_ns: settled.unwrap_or_default(),
                            chunks: chunker.sized(&chunks),
                            compare_only: backup || settled.is_none(),
                            backup,
                            packed: packed.clone(),
                        };
                        let record = FileRecord {
                            entry,
                            chunks,
                            packed,
                        };
                        reread.push((key.clone(), files.len()));
                        reuse.insert(key, r);
                        files.push(record);
                    }
                    Step::Chunked(None) => skipped.push(key),
                    Step::Read(_) | Step::Pack(..) => {}
                }
            }
        }
        let changed = reread
            .iter()
            .filter(|(key, i)| before.get(key).map(Vec::as_slice) != Some(files[*i].content()))
            .count()
            + last.files.len();
        let db_copy = self
            .work
            .join(format!("agent-db-{}.db", uuid::Uuid::new_v4().simple()));
        self.store.backup_to(db_copy.clone()).await?;
        chunker.out.db_copied();
        let db = chunker.local(&db_copy).await;
        let _ = tokio::fs::remove_file(&db_copy).await;
        let (db_size, db_chunks) = db?;
        let taken_at_ms = crate::now_ms();
        let manifest = Manifest {
            version: manifest::VERSION,
            parent: parent.to_owned(),
            key_id: key_id.to_owned(),
            taken_at_ms,
            consistency: if quiesced { "quiesced" } else { "live" }.to_owned(),
            files,
            agent_db: Some(Blob {
                size: db_size,
                chunks: db_chunks,
            }),
            skipped,
        };
        let plain = encode_manifest(&manifest)?;
        let snapshot_id = keys.id(&plain)?;
        let sealed = keys.seal(&snapshot_id, &plain)?;
        let ids = referenced(&manifest);
        let sizes = chunker.sized(&ids);
        let chunks = sizes
            .into_iter()
            .map(|(id, size)| pb::ChunkRef { id, size })
            .collect();
        let response = pb::PlanResponse {
            snapshot_id: snapshot_id.clone(),
            chunks,
            files: manifest
                .files
                .iter()
                .filter(|f| f.entry.kind == Kind::File)
                .count() as u64,
            logical_bytes: manifest.files.iter().map(|f| f.entry.size).sum::<u64>() + db_size,
            taken_at_ms,
            changed_files: baseline.then_some(changed as u64),
        };
        Ok(Cut {
            response,
            manifest: sealed,
            known: Known {
                key_id: key_id.to_owned(),
                chunks: ids.into_iter().collect(),
                files: reuse,
            },
        })
    }

    async fn read_unit(&self, chunker: &Chunker<'_>, unit: Unit) -> Result<Vec<Prepared>, String> {
        let files = match unit {
            Unit::Pack(files) => files,
            Unit::One(prepared) => {
                let (entry, key, ctime_ns, step) = *prepared;
                let step = match step {
                    Step::Read(path) => Step::Chunked(
                        chunker
                            .remote(&self.toolhost, &path)
                            .await?
                            .map(|(chunks, backup)| (chunks, None, backup)),
                    ),
                    step => step,
                };
                return Ok(vec![(entry, key, ctime_ns, step)]);
            }
        };
        if !reused(&files) {
            return self.pack(chunker, files).await;
        }
        Ok(files
            .into_iter()
            .filter_map(|f| Some((f.entry, f.key, f.ctime_ns, Step::Reuse(f.prev?))))
            .collect())
    }

    async fn pack(
        &self,
        chunker: &Chunker<'_>,
        files: Vec<Packable>,
    ) -> Result<Vec<Prepared>, String> {
        let mut out = Vec::with_capacity(files.len());
        let mut pack = OpenPack::default();
        for f in files {
            let step = match read_small(&self.toolhost, &f.path).await? {
                Small::Read(data, backup) => {
                    chunker
                        .add_to_pack(&mut pack, f, &data, backup, &mut out)
                        .await?;
                    continue;
                }
                Small::Large => {
                    let read = chunker.remote(&self.toolhost, &f.path).await?;
                    Step::Chunked(read.map(|(chunks, backup)| (chunks, None, backup)))
                }
                Small::Unreadable => Step::Chunked(None),
            };
            out.push((f.entry, f.key, f.ctime_ns, step));
        }
        chunker.close_pack(&mut pack, &mut out).await?;
        Ok(out)
    }
}

struct Cut {
    response: pb::PlanResponse,
    manifest: Vec<u8>,
    known: Known,
}

/// What the plan does with one walked entry.
enum Step {
    Keep,
    Reuse(Reuse),
    Read(PathBuf),
    Chunked(Option<(Vec<String>, Option<Packed>, bool)>),
    Pack(PathBuf, Option<Reuse>),
}

type Prepared = (Entry, String, Option<i64>, Step);

/// What a plan reads at once: one entry, or the small files of one pack.
enum Unit {
    One(Box<Prepared>),
    Pack(Vec<Packable>),
}

#[derive(Default)]
struct OpenPack {
    bytes: Vec<u8>,
    files: Vec<(Packable, Packed, bool)>,
}

struct Packable {
    entry: Entry,
    key: String,
    ctime_ns: Option<i64>,
    path: PathBuf,
    prev: Option<Reuse>,
}

enum Offered {
    InMemory(Bytes, OwnedSemaphorePermit),
    Spilled {
        path: PathBuf,
        size: u64,
        _slot: OwnedSemaphorePermit,
    },
}

impl Offered {
    fn size(&self) -> u64 {
        match self {
            Offered::InMemory(chunk, _) => chunk.len() as u64,
            Offered::Spilled { size, .. } => *size,
        }
    }

    async fn discard(self) {
        if let Offered::Spilled { path, .. } = self {
            let _ = tokio::fs::remove_file(path).await;
        }
    }
}

/// The chunks a Save cut and has not put; at most TRANSFERS are offered at once.
struct Offers {
    slots: Arc<Semaphore>,
    spill: PathBuf,
    db: AtomicU64,
    queued: std::sync::Mutex<VecDeque<(String, PathBuf, u64)>>,
    waiting: std::sync::Mutex<HashMap<String, Offered>>,
    out: mpsc::Sender<pb::SaveResponse>,
}

impl Offers {
    fn new(out: mpsc::Sender<pb::SaveResponse>, spill: PathBuf, db: u64) -> Self {
        Self {
            slots: Arc::new(Semaphore::new(TRANSFERS)),
            spill,
            db: AtomicU64::new(db),
            queued: std::sync::Mutex::default(),
            waiting: std::sync::Mutex::default(),
            out,
        }
    }

    async fn offer(&self, keys: &Arc<Keys>, id: String, chunk: Bytes) -> Result<(), String> {
        let size = chunk.len() as u64;
        let slot = match Arc::clone(&self.slots).try_acquire_owned() {
            Ok(slot) => slot,
            Err(TryAcquireError::Closed) => return Err("offer slot: closed".to_owned()),
            Err(TryAcquireError::NoPermits) => match self.spilled(keys, &id, &chunk).await {
                Some(path) => {
                    crate::lock(&self.queued).push_back((id, path, size));
                    return Ok(());
                }
                None => self.slot().await?,
            },
        };
        self.send(id, Offered::InMemory(chunk, slot)).await
    }

    async fn drain(&self) -> Result<(), String> {
        loop {
            let Some((id, path, size)) = crate::lock(&self.queued).pop_front() else {
                return Ok(());
            };
            let _slot = self.slot().await?;
            self.send(id, Offered::Spilled { path, size, _slot })
                .await?;
        }
    }

    async fn send(&self, id: String, offered: Offered) -> Result<(), String> {
        let size = offered.size();
        crate::lock(&self.waiting).insert(id.clone(), offered);
        self.out
            .send(pb::SaveResponse {
                offers: vec![pb::ChunkRef { id, size }],
                ..Default::default()
            })
            .await
            .map_err(|_| "the save stream closed".to_owned())
    }

    async fn slot(&self) -> Result<OwnedSemaphorePermit, String> {
        Arc::clone(&self.slots)
            .acquire_owned()
            .await
            .map_err(|e| format!("offer slot: {e}"))
    }

    async fn spilled(&self, keys: &Arc<Keys>, id: &str, chunk: &Bytes) -> Option<PathBuf> {
        tokio::fs::create_dir_all(&self.spill).await.ok()?;
        let (free, total) = crate::sys::disk_space(&self.spill).ok()?;
        if !leaves_reserve(
            free,
            total,
            chunk.len() as u64,
            self.db.load(Ordering::Relaxed),
        ) {
            return None;
        }
        let path = self.spill.join(id);
        if write_sealed(Arc::clone(keys), &path, id.to_owned(), chunk.clone())
            .await
            .is_err()
        {
            let _ = tokio::fs::remove_file(&path).await;
            return None;
        }
        Some(path)
    }

    // the copy is on disk now, so the free space a spill sees already leaves it out
    fn db_copied(&self) {
        self.db.store(0, Ordering::Relaxed);
    }

    fn close(&self) {
        self.slots.close();
    }

    fn take(&self, id: &str) -> Result<Offered, String> {
        crate::lock(&self.waiting)
            .remove(id)
            .ok_or_else(|| format!("chunk {id} was not offered, or was answered already"))
    }

    fn unanswered(&self) -> usize {
        crate::lock(&self.waiting).len()
    }
}

/// Splits byte streams into content-defined chunks and offers the ones the last upload or restore did not hold.
struct Chunker<'a> {
    keys: Arc<Keys>,
    out: &'a Offers,
    known: &'a HashSet<String>,
    sizes: std::sync::Mutex<HashMap<String, u64>>,
}

impl Chunker<'_> {
    /// Chunks a file read by the toolhost; `None` when it is unreadable or changed during two reads.
    async fn remote(
        &self,
        toolhost: &rpc::Client,
        path: &Path,
    ) -> Result<Option<(Vec<String>, bool)>, String> {
        for _ in 0..2 {
            let (before, mut reader) = toolhost.read_file(path, true).await?;
            if let Some(e) = before.error {
                eprintln!("state: skip {}: {e}", path.display());
                return Ok(None);
            }
            let chunks = self.feed(Source::Remote(&mut reader)).await?;
            let after = reader.finish().await?;
            if steady(&before, &after) {
                return Ok(Some((chunks, before.backup)));
            }
        }
        Ok(None)
    }

    async fn local(&self, path: &Path) -> Result<(u64, Vec<String>), String> {
        let mut file = tokio::fs::File::open(path)
            .await
            .map_err(|e| format!("open {}: {e}", path.display()))?;
        let size = file
            .metadata()
            .await
            .map_err(|e| format!("stat {}: {e}", path.display()))?
            .len();
        Ok((size, self.feed(Source::Local(&mut file)).await?))
    }

    async fn feed(&self, mut source: Source<'_>) -> Result<Vec<String>, String> {
        let window = 2 * CHUNK_MAX as usize;
        let mut buf = BytesMut::new();
        let mut ids = Vec::new();
        let mut eof = false;
        loop {
            while !eof && buf.len() < window {
                match source.next().await? {
                    Some(block) => buf.extend_from_slice(&block),
                    None => eof = true,
                }
            }
            let end = buf.len();
            let cuts: Vec<(usize, usize)> = FastCDC::new(
                &buf,
                CHUNK_MIN as usize,
                CHUNK_AVG as usize,
                CHUNK_MAX as usize,
            )
            .map(|c| (c.offset, c.length))
            .collect();
            for (offset, length) in cuts {
                if !eof && offset + length == end {
                    break;
                }
                ids.push(self.emit(buf.split_to(length).freeze()).await?);
            }
            if eof {
                return Ok(ids);
            }
        }
    }

    /// Records the sizes of chunks a reused file brings.
    fn record(&self, chunks: &[(String, u64)]) {
        crate::lock(&self.sizes).extend(chunks.iter().cloned());
    }

    async fn add_to_pack(
        &self,
        pack: &mut OpenPack,
        f: Packable,
        data: &[u8],
        backup: bool,
        out: &mut Vec<Prepared>,
    ) -> Result<(), String> {
        if pack.bytes.len() + data.len() > CHUNK_MAX as usize {
            self.close_pack(pack, out).await?;
        }
        let packed = Packed {
            offset: pack.bytes.len() as u64,
            len: data.len() as u64,
            id: self.keys.id(data)?,
        };
        pack.bytes.extend_from_slice(data);
        pack.files.push((f, packed, backup));
        Ok(())
    }

    async fn close_pack(&self, pack: &mut OpenPack, out: &mut Vec<Prepared>) -> Result<(), String> {
        if pack.files.is_empty() {
            return Ok(());
        }
        let id = self
            .emit(Bytes::from(std::mem::take(&mut pack.bytes)))
            .await?;
        for (f, packed, backup) in pack.files.drain(..) {
            let step = Step::Chunked(Some((vec![id.clone()], Some(packed), backup)));
            out.push((f.entry, f.key, f.ctime_ns, step));
        }
        Ok(())
    }

    fn sized<'s>(&self, ids: impl IntoIterator<Item = &'s String>) -> Vec<(String, u64)> {
        let sizes = crate::lock(&self.sizes);
        ids.into_iter()
            .map(|id| (id.clone(), sizes.get(id).copied().unwrap_or(0)))
            .collect()
    }

    async fn emit(&self, chunk: Bytes) -> Result<String, String> {
        let keys = Arc::clone(&self.keys);
        let len = chunk.len() as u64;
        let (id, chunk) =
            tokio::task::spawn_blocking(move || keys.id(&chunk).map(|id| (id, chunk)))
                .await
                .map_err(|e| format!("id task: {e}"))??;
        let first = crate::lock(&self.sizes).insert(id.clone(), len).is_none();
        if first && !self.known.contains(&id) {
            self.out.offer(&self.keys, id.clone(), chunk).await?;
        }
        Ok(id)
    }
}

enum Source<'a> {
    Remote(&'a mut FileReader),
    Local(&'a mut tokio::fs::File),
}

impl Source<'_> {
    async fn next(&mut self) -> Result<Option<Vec<u8>>, String> {
        match self {
            Self::Remote(r) => r.next().await,
            Self::Local(f) => {
                let mut block = vec![0u8; 1 << 20];
                let n = f.read(&mut block).await.map_err(|e| format!("read: {e}"))?;
                block.truncate(n);
                Ok((n > 0).then_some(block))
            }
        }
    }
}

enum Small {
    Read(Vec<u8>, bool),
    Large,
    Unreadable,
}

fn plan_pages(mut plan: pb::PlanResponse) -> Vec<pb::PlanResponse> {
    let mut chunks = std::mem::take(&mut plan.chunks).into_iter();
    plan.chunks = chunks.by_ref().take(PLAN_PAGE).collect();
    let mut pages = vec![plan];
    loop {
        let page: Vec<pb::ChunkRef> = chunks.by_ref().take(PLAN_PAGE).collect();
        if page.is_empty() {
            return pages;
        }
        pages.push(pb::PlanResponse {
            chunks: page,
            ..pb::PlanResponse::default()
        });
    }
}

async fn first_plan<S>(reqs: &mut S) -> Result<pb::PlanRequest, StateError>
where
    S: Stream<Item = Result<pb::SaveRequest, String>> + Unpin,
{
    let first = reqs
        .next()
        .await
        .ok_or_else(|| "the save stream ended before its plan".to_owned())??;
    first
        .plan
        .ok_or_else(|| StateError::Invalid("the first save message carries no plan".to_owned()))
}

fn keys_of(req: &pb::PlanRequest) -> Result<(Arc<Keys>, &str), StateError> {
    let key = req
        .key
        .as_ref()
        .ok_or_else(|| StateError::Invalid("missing key".to_owned()))?;
    let keys = Keys::derive(&key.key).map_err(StateError::Invalid)?;
    Ok((Arc::new(keys), &key.key_id))
}

fn is_quiesced(req: &pb::PlanRequest) -> bool {
    req.consistency == i32::from(pb::Consistency::Quiesced)
}

async fn send_plan(
    out: &mpsc::Sender<pb::SaveResponse>,
    plan: pb::PlanResponse,
) -> Result<(), String> {
    let pages = plan_pages(plan);
    let last = pages.len() - 1;
    for (i, page) in pages.into_iter().enumerate() {
        let msg = pb::SaveResponse {
            plan: Some(page),
            planned: i == last,
            ..Default::default()
        };
        out.send(msg)
            .await
            .map_err(|_| "the save stream closed".to_owned())?;
    }
    Ok(())
}

async fn write_sealed(
    keys: Arc<Keys>,
    path: &Path,
    id: String,
    chunk: Bytes,
) -> Result<(), String> {
    let sealed = seal_off_thread(keys, id, chunk).await?;
    tokio::fs::write(path, sealed)
        .await
        .map_err(|e| format!("write {}: {e}", path.display()))
}

fn leaves_reserve(free: u64, total: u64, need: u64, db: u64) -> bool {
    free.saturating_sub(need) >= SPILL_RESERVE.max(total / 20).saturating_add(db)
}

fn ended_early(ended: Result<(pb::PresignedPut, pb::TransferProgress), String>) -> StateError {
    StateError::Failed(match ended {
        Ok(_) => "the manifest came before every offer and the plan".to_owned(),
        Err(e) => e,
    })
}

async fn seal_off_thread(keys: Arc<Keys>, id: String, chunk: Bytes) -> Result<Vec<u8>, String> {
    tokio::task::spawn_blocking(move || keys.seal(&id, &chunk))
        .await
        .map_err(|e| format!("seal task: {e}"))?
}

fn encode_manifest(manifest: &Manifest) -> Result<Vec<u8>, String> {
    let plain = serde_json::to_vec(manifest).map_err(|e| format!("encode manifest: {e}"))?;
    if plain.len() as u64 > MANIFEST_LIMIT {
        return Err(format!(
            "manifest of {} bytes exceeds the {MANIFEST_LIMIT} a restore opens",
            plain.len()
        ));
    }
    Ok(plain)
}

fn packable(entry: &Entry) -> bool {
    entry.size > 0 && entry.size < PACK_BELOW
}

/// Cuts a pack after a file by its path's hash, weighted by its size, so an edit or a new file moves no cut past the next hash cut.
fn units(prepared: impl Iterator<Item = Prepared>) -> Vec<Unit> {
    let mut out = Vec::new();
    let mut pack: Vec<Packable> = Vec::new();
    let mut bytes = 0;
    for (entry, key, ctime_ns, step) in prepared {
        let Step::Pack(path, prev) = step else {
            out.push(Unit::One(Box::new((entry, key, ctime_ns, step))));
            continue;
        };
        if bytes + entry.size > u64::from(CHUNK_MAX) {
            out.push(Unit::Pack(std::mem::take(&mut pack)));
            bytes = 0;
        }
        bytes += entry.size;
        let cut = cuts_after(&key, entry.size);
        pack.push(Packable {
            entry,
            key,
            ctime_ns,
            path,
            prev,
        });
        if cut {
            out.push(Unit::Pack(std::mem::take(&mut pack)));
            bytes = 0;
        }
    }
    if !pack.is_empty() {
        out.push(Unit::Pack(pack));
    }
    out
}

fn cuts_after(key: &str, size: u64) -> bool {
    let hash = Sha256::digest(key.as_bytes());
    let mut head = [0u8; 8];
    head.copy_from_slice(&hash[..8]);
    u64::from_le_bytes(head) % PACK_AVG < size + PACK_FILE_COST
}

/// Whether every file is unchanged and together they are exactly one earlier pack.
fn reused(files: &[Packable]) -> bool {
    let mut pack: Option<&(String, u64)> = None;
    let mut offset = 0;
    for f in files {
        let Some(r) = f.prev.as_ref().filter(|r| r.matches(&f.entry, f.ctime_ns)) else {
            return false;
        };
        let (Some(packed), [chunk]) = (&r.packed, r.chunks.as_slice()) else {
            return false;
        };
        if packed.offset != offset || pack.is_some_and(|p| p != chunk) {
            return false;
        }
        pack = Some(chunk);
        offset += packed.len;
    }
    pack.is_some_and(|(_, size)| *size == offset)
}

/// Reads a small file whole; a file grown past the pack limit is left to the chunker.
async fn read_small(toolhost: &rpc::Client, path: &Path) -> Result<Small, String> {
    for _ in 0..2 {
        let (before, mut reader) = toolhost.read_file(path, true).await?;
        if let Some(e) = before.error {
            eprintln!("state: skip {}: {e}", path.display());
            return Ok(Small::Unreadable);
        }
        if before.size >= PACK_BELOW {
            return Ok(Small::Large);
        }
        let mut data = Vec::with_capacity(before.size as usize);
        while let Some(block) = reader.next().await? {
            data.extend_from_slice(&block);
        }
        let after = reader.finish().await?;
        if steady(&before, &after) {
            return Ok(Small::Read(data, before.backup));
        }
    }
    Ok(Small::Unreadable)
}

fn steady(before: &rpc::Stamp, after: &rpc::Stamp) -> bool {
    before.backup || (before.size == after.size && before.mtime_ms == after.mtime_ms)
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use serde_json::json;

    use super::*;
    use crate::state::WORKSPACE_ROOT;
    use crate::state::tests::test_engine;
    use crate::toolhost::rpc::Call;

    #[test]
    fn a_spill_leaves_a_gib_or_a_twentieth_of_the_disk_free_past_the_agent_db_copy() {
        let gib = 1 << 30;
        assert!(leaves_reserve(gib + 10, 4 * gib, 10, 0));
        assert!(!leaves_reserve(gib + 9, 4 * gib, 10, 0));
        assert!(leaves_reserve(5 * gib + 10, 100 * gib, 10, 0));
        assert!(!leaves_reserve(5 * gib + 9, 100 * gib, 10, 0));
        assert!(!leaves_reserve(10, 4 * gib, 20, 0));
        assert!(leaves_reserve(3 * gib + 10, 4 * gib, 10, 2 * gib));
        assert!(!leaves_reserve(3 * gib + 9, 4 * gib, 10, 2 * gib));
    }

    #[test]
    fn a_new_small_file_moves_no_cut_past_the_next_hash_cut() {
        let files =
            || (0..3000u64).map(|i| small_file(&format!("f{i:05}"), 1 + i * 7919 % 200_000));
        let before = pack_keys(files().collect());
        assert!(before.len() > 100, "{} packs", before.len());
        let mut grown: Vec<Prepared> = files().collect();
        grown.insert(1500, small_file("f01499a", 5_000));
        let after = pack_keys(grown);
        let moved: Vec<&Vec<String>> = after.iter().filter(|p| !before.contains(p)).collect();
        assert!(
            moved.len() <= 2
                && moved
                    .iter()
                    .any(|p| p.contains(&"workspace/f01499a".to_owned())),
            "{moved:?}"
        );
    }

    #[tokio::test]
    async fn a_pack_leaves_out_a_file_it_cannot_read_and_chunks_one_grown_past_the_limit() {
        let dir = tempfile::tempdir().unwrap();
        let socket = crate::testing::endpoint(dir.path(), "toolhost.sock");
        let mut listener = crate::toolhost::bind(&socket, "").unwrap();
        tokio::spawn(async move {
            loop {
                let mut s = crate::toolhost::accept(&mut listener).await.unwrap();
                tokio::spawn(async move {
                    let call: Call = rpc::read_frame(&mut s).await.unwrap();
                    let path = call.args["path"].as_str().unwrap().to_owned();
                    let stamp = |size| rpc::Stamp {
                        size,
                        ..rpc::Stamp::default()
                    };
                    let (data, after) = match path.as_str() {
                        "/w/gone" => {
                            let gone = rpc::Stamp {
                                error: Some("open: gone".to_owned()),
                                ..rpc::Stamp::default()
                            };
                            let _ = rpc::write_frame(&mut s, &gone).await;
                            return;
                        }
                        "/w/grown" => (vec![7u8; PACK_BELOW as usize], PACK_BELOW),
                        "/w/busy" => (b"busy".to_vec(), 5),
                        p => (p.as_bytes().to_vec(), p.len() as u64),
                    };
                    let _ = rpc::write_frame(&mut s, &stamp(data.len() as u64)).await;
                    let _ = rpc::write_data(&mut s, &data).await;
                    let _ = rpc::write_data(&mut s, &[]).await;
                    let _ = rpc::write_frame(&mut s, &stamp(after)).await;
                });
            }
        });
        let engine = test_engine(dir.path(), socket).await;
        let known = HashSet::new();
        let (tx, _offered) = mpsc::channel(8);
        let offers = Offers::new(tx, dir.path().join(SPILL_DIR), 0);
        let chunker = Chunker {
            keys: Arc::new(Keys::derive(&[7u8; 32]).unwrap()),
            out: &offers,
            known: &known,
            sizes: std::sync::Mutex::new(HashMap::new()),
        };
        let files = ["/w/a", "/w/gone", "/w/grown", "/w/busy", "/w/b"]
            .into_iter()
            .map(|p| {
                let (entry, key, ctime_ns, step) = small_file(p, 4);
                let Step::Pack(_, prev) = step else {
                    unreachable!()
                };
                Packable {
                    entry,
                    key,
                    ctime_ns,
                    path: PathBuf::from(p),
                    prev,
                }
            })
            .collect();
        let steps: HashMap<String, Step> = engine
            .pack(&chunker, files)
            .await
            .unwrap()
            .into_iter()
            .map(|(entry, _, _, step)| (entry.path, step))
            .collect();
        let read = |p: &str| match &steps[p] {
            Step::Chunked(read) => read.clone(),
            _ => panic!("{p} was not read"),
        };
        assert!(read("/w/gone").is_none());
        assert!(read("/w/busy").is_none(), "changed during both reads");
        let (grown, packed, _) = read("/w/grown").unwrap();
        assert!(packed.is_none());
        let bytes: u64 = chunker.sized(&grown).iter().map(|(_, n)| n).sum();
        assert_eq!(bytes, PACK_BELOW);
        let (a, a_packed, _) = read("/w/a").unwrap();
        let (b, b_packed, _) = read("/w/b").unwrap();
        assert_eq!((a.len(), a), (1, b));
        let id = |data: &[u8]| chunker.keys.id(data).unwrap();
        assert_eq!(
            (a_packed, b_packed),
            (
                Some(Packed {
                    offset: 0,
                    len: 4,
                    id: id(b"/w/a")
                }),
                Some(Packed {
                    offset: 4,
                    len: 4,
                    id: id(b"/w/b")
                })
            )
        );
    }

    #[test]
    fn a_pack_never_holds_more_than_a_chunk() {
        let files = (0..2000u64).map(|i| small_file(&format!("f{i:05}"), PACK_BELOW - 1 - i));
        for p in units(files) {
            let Unit::Pack(p) = p else { continue };
            let bytes: u64 = p.iter().map(|f| f.entry.size).sum();
            assert!(bytes <= u64::from(CHUNK_MAX), "{bytes}");
        }
    }

    #[tokio::test]
    async fn a_hung_up_save_resumes_chrome_before_the_next_save_even_after_failure() {
        for phase in ["browser_close", "state_walk"] {
            for failed in [false, true] {
                let dir = tempfile::tempdir().unwrap();
                let socket = crate::testing::endpoint(dir.path(), "toolhost.sock");
                let mut listener = crate::toolhost::bind(&socket, "").unwrap();
                let (seen, mut calls) = mpsc::channel(8);
                let release = Arc::new(tokio::sync::Notify::new());
                let proceed = Arc::clone(&release);
                let ready = Arc::new(tokio::sync::Notify::new());
                let chrome_ready = Arc::clone(&ready);
                let server = tokio::spawn(async move {
                    let mut jobs = tokio::task::JoinSet::new();
                    for i in 0..5 {
                        let mut s = crate::toolhost::accept(&mut listener).await.unwrap();
                        let seen = seen.clone();
                        let proceed = Arc::clone(&proceed);
                        let chrome_ready = Arc::clone(&chrome_ready);
                        jobs.spawn(async move {
                            let call: Call = rpc::read_frame(&mut s).await.unwrap();
                            seen.send(call.tool.clone()).await.unwrap();
                            if call.tool == phase && i < 3 {
                                proceed.notified().await;
                            }
                            if call.tool == "browser_start" {
                                assert_eq!(call.args, json!({}));
                                chrome_ready.notified().await;
                            }
                            if call.tool == "state_walk" {
                                rpc::write_data(&mut s, if failed { b"{" } else { b"[]" })
                                    .await
                                    .unwrap();
                                rpc::write_data(&mut s, b"").await.unwrap();
                            } else {
                                rpc::write_frame(&mut s, &rpc::Output::text("closed"))
                                    .await
                                    .unwrap();
                            }
                        });
                    }
                    while let Some(done) = jobs.join_next().await {
                        done.unwrap();
                    }
                });
                let engine = Arc::new(test_engine(dir.path(), socket).await);
                let (hang_up, answers, first) = start_save(&engine, pb::Consistency::Quiesced);
                tokio::time::timeout(Duration::from_secs(5), async {
                    while calls.recv().await.as_deref() != Some(phase) {}
                })
                .await
                .unwrap();
                drop((hang_up, answers));
                assert!(engine.pause.turns.try_read().is_err());
                release.notify_one();
                tokio::time::timeout(Duration::from_secs(5), async {
                    while calls.recv().await.as_deref() != Some("browser_start") {}
                })
                .await
                .unwrap();
                assert!(engine.pause.turns.try_write().is_ok());
                let (reqs, mut answers, next) = start_save(&engine, pb::Consistency::Live);
                assert!(
                    tokio::time::timeout(Duration::from_millis(50), calls.recv())
                        .await
                        .is_err()
                );
                ready.notify_one();
                let planned = tokio::time::timeout(Duration::from_secs(5), async {
                    while let Some(msg) = answers.recv().await {
                        if msg.planned {
                            return true;
                        }
                    }
                    false
                })
                .await
                .unwrap();
                assert_eq!(planned, !failed);
                tokio::time::timeout(Duration::from_secs(5), server)
                    .await
                    .unwrap()
                    .unwrap();
                assert!(engine.pause.turns.try_write().is_ok());
                assert!(first.await.unwrap().is_err());
                drop(reqs);
                assert!(next.await.unwrap().is_err());
            }
        }
    }

    #[test]
    fn a_plan_goes_out_in_pages_with_its_fields_on_the_first() {
        let chunks = (0..2 * PLAN_PAGE + 1)
            .map(|i| pb::ChunkRef {
                id: i.to_string(),
                size: 1,
            })
            .collect();
        let plan = pb::PlanResponse {
            snapshot_id: "s".into(),
            chunks,
            files: 3,
            ..pb::PlanResponse::default()
        };
        let pages = plan_pages(plan);
        let sizes: Vec<usize> = pages.iter().map(|p| p.chunks.len()).collect();
        assert_eq!(sizes, [PLAN_PAGE, PLAN_PAGE, 1]);
        assert_eq!((pages[0].snapshot_id.as_str(), pages[0].files), ("s", 3));
        assert!(pages[1..].iter().all(|p| p.snapshot_id.is_empty()));
        assert_eq!(pages[2].chunks[0].id, (2 * PLAN_PAGE).to_string());
        assert_eq!(plan_pages(pb::PlanResponse::default()).len(), 1);
    }

    #[test]
    fn a_manifest_a_restore_could_not_open_fails_the_plan() {
        let mut manifest = Manifest {
            version: manifest::VERSION,
            parent: String::new(),
            key_id: "k".into(),
            taken_at_ms: 0,
            consistency: "live".into(),
            files: Vec::new(),
            agent_db: None,
            skipped: vec!["a".repeat(MANIFEST_LIMIT as usize)],
        };
        let err = encode_manifest(&manifest).unwrap_err();
        assert!(err.contains("a restore opens"), "{err}");
        manifest.skipped = vec!["a".into()];
        assert!(encode_manifest(&manifest).is_ok());
    }

    #[tokio::test]
    async fn a_toolhost_out_of_reach_fails_the_read_instead_of_skipping_the_file() {
        let dir = tempfile::tempdir().unwrap();
        let known = HashSet::new();
        let (tx, _offered) = mpsc::channel(1);
        let offers = Offers::new(tx, dir.path().join(SPILL_DIR), 0);
        let chunker = Chunker {
            keys: Arc::new(Keys::derive(&[7u8; 32]).unwrap()),
            out: &offers,
            known: &known,
            sizes: std::sync::Mutex::new(HashMap::new()),
        };
        let toolhost = rpc::Client::new(dir.path().join("toolhost.sock"));
        let read = chunker
            .remote(&toolhost, Path::new("/home/user/a.txt"))
            .await;
        assert!(read.is_err(), "{read:?}");
    }

    type Saving = (
        mpsc::Sender<Result<pb::SaveRequest, String>>,
        mpsc::Receiver<pb::SaveResponse>,
        tokio::task::JoinHandle<Result<(), StateError>>,
    );

    fn small_file(path: &str, size: u64) -> Prepared {
        let entry = Entry {
            root: WORKSPACE_ROOT.to_owned(),
            path: path.to_owned(),
            kind: Kind::File,
            mode: 0o644,
            mtime_ms: 0,
            size,
            target: None,
            ctime_ns: None,
        };
        (
            entry,
            format!("workspace/{path}"),
            None,
            Step::Pack(PathBuf::from(path), None),
        )
    }

    fn pack_keys(files: Vec<Prepared>) -> Vec<Vec<String>> {
        units(files.into_iter())
            .into_iter()
            .filter_map(|u| match u {
                Unit::Pack(p) => Some(p.into_iter().map(|f| f.key).collect()),
                Unit::One(_) => None,
            })
            .collect()
    }

    fn start_save(engine: &Arc<StateEngine>, consistency: pb::Consistency) -> Saving {
        let (reqs, rx) = mpsc::channel(8);
        reqs.try_send(Ok(pb::SaveRequest {
            plan: Some(pb::PlanRequest {
                key: Some(pb::StateKey {
                    key_id: "key".to_owned(),
                    key: vec![7; 32].into(),
                }),
                consistency: consistency.into(),
                ..Default::default()
            }),
            ..Default::default()
        }))
        .unwrap();
        let (out, answers) = mpsc::channel(64);
        let engine = Arc::clone(engine);
        let save = tokio::spawn(async move {
            engine
                .save(tokio_stream::wrappers::ReceiverStream::new(rx), out)
                .await
        });
        (reqs, answers, save)
    }
}
