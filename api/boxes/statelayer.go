package boxes

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/projecteru2/core/log"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/loomhand/cocoonbox/api/cluster"
	"github.com/loomhand/cocoonbox/api/dialer"
	agentv1 "github.com/loomhand/cocoonbox/api/gen/cocoonbox/agent/v1"
	"github.com/loomhand/cocoonbox/api/keyring"
	"github.com/loomhand/cocoonbox/api/machines"
	"github.com/loomhand/cocoonbox/api/store"
	"github.com/loomhand/cocoonbox/api/utils"
)

const (
	maxBatchBytes = 512 << 20
	// pageSize keeps a control message near 1 MB whatever the state size.
	pageSize = 2048

	commitAttempts   = 3
	commitRetryDelay = time.Second
	staleAttempts    = 8
	scheduledSaves   = 4
	saveFanout       = 32
	// pinTTL outlasts the longest operation that holds a pin, should its process die before it unpins.
	pinTTL = stateTimeout + 10*time.Minute
)

var (
	errIndexCollected = errors.New("the gc rewrote the chunk index after the save read it; save again")
	errStateDeleted   = errors.New("the user's state was deleted during the save")

	objectID = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// StateAgents is the agents' State service as the control plane calls it.
type StateAgents interface {
	Plan(ctx context.Context, box string, ep machines.Endpoint, req *agentv1.PlanRequest, page dialer.PlanPageFunc) error
	Upload(ctx context.Context, box string, ep machines.Endpoint, req *agentv1.UploadRequest, progress dialer.ProgressFunc) (*agentv1.TransferProgress, error)
	Save(ctx context.Context, box string, ep machines.Endpoint, first *agentv1.SaveRequest, answer dialer.SaveFunc) error
	Restore(ctx context.Context, box string, ep machines.Endpoint, reqs dialer.RestoreRequests, progress dialer.ProgressFunc) (*agentv1.TransferProgress, error)
	RestorePaths(ctx context.Context, box string, ep machines.Endpoint, reqs dialer.RestoreRequests, progress dialer.ProgressFunc) (*agentv1.TransferProgress, error)
}

// agentAuth stamps the credential of the agent a call goes to on its context, afresh for each call.
type agentAuth func(ctx context.Context) context.Context

type chunk struct {
	ID   string `json:"id"`
	Size uint64 `json:"size"`
}

// timelineEntry describes one kept snapshot without its chunk list.
type timelineEntry struct {
	ID            string  `json:"id"`
	Consistency   string  `json:"consistency"`
	TakenAtMs     int64   `json:"taken_at_ms"`
	SavedAtMs     int64   `json:"saved_at_ms"`
	Files         uint64  `json:"files"`
	LogicalBytes  uint64  `json:"logical_bytes"`
	ChangedFiles  *uint64 `json:"changed_files,omitempty"`
	NewChunks     int     `json:"new_chunks"`
	UploadedBytes uint64  `json:"uploaded_bytes"`
	// Base is the full snapshot a delta record and manifest are written against; empty for a full one.
	Base string `json:"base,omitempty"`
}

// snapshotRecord is the plaintext index entry of one snapshot; chunk ids are keyed hashes.
type snapshotRecord struct {
	timelineEntry
	// Parent is the head the save planned on; pruning may remove it, and nothing follows it.
	Parent string  `json:"parent,omitempty"`
	Chunks []chunk `json:"chunks"`

	indexGeneration int64
	indexed         bool
}

// timeline lists a box's kept snapshots; the GC prunes it and every reader takes the kept set from it.
type timeline struct {
	Snapshots []timelineEntry `json:"snapshots"`
}

func (tl timeline) ids() []string {
	ids := make([]string, 0, len(tl.Snapshots))
	for _, e := range tl.Snapshots {
		ids = append(ids, e.ID)
	}
	return ids
}

// chunkIndex lists the chunks stored under one user's key; ids from another key never match.
type chunkIndex struct {
	KeyID  string   `json:"key_id"`
	Chunks []string `json:"chunks"`
	// Generation counts the gc rewrites that removed chunks.
	Generation int64 `json:"generation,omitzero"`
	// Commits counts the saves that committed, so each commit changes the bytes and so the version a gc read.
	Commits int64 `json:"commits,omitzero"`
}

func (idx chunkIndex) stored(keyID string) map[string]bool {
	stored := map[string]bool{}
	if idx.KeyID != keyID {
		return stored
	}
	for _, id := range idx.Chunks {
		stored[id] = true
	}
	return stored
}

type head struct {
	Latest    string `json:"latest"`
	SavedAtMs int64  `json:"saved_at_ms"`
	Image     string `json:"image,omitempty"`
	Parked    bool   `json:"parked,omitzero"`
	// version is the shared row's version, 0 without a shared table.
	version int64
}

// statePath places a box's objects in the store: chunks and their index per user, snapshots per box.
type statePath struct {
	user string
	box  string
}

func (p statePath) chunk(id string) string    { return p.chunks() + id }
func (p statePath) chunks() string            { return p.user + "/chunks/" }
func (p statePath) index() string             { return p.user + "/index.json" }
func (p statePath) manifest(id string) string { return p.manifests() + id }
func (p statePath) manifests() string         { return p.boxDir() + "manifests/" }
func (p statePath) record(id string) string   { return p.records() + id + ".json" }
func (p statePath) records() string           { return p.boxDir() + "snapshots/" }
func (p statePath) timeline() string          { return p.boxDir() + "timeline.json" }
func (p statePath) head() string              { return p.boxDir() + "head.json" }
func (p statePath) deleted() string           { return p.boxDir() + "deleted.json" }
func (p statePath) boxDir() string            { return p.boxes() + p.box + "/" }
func (p statePath) boxes() string             { return p.user + "/boxes/" }
func (p statePath) ledgerKey() string         { return headKey + p.user + "/" + p.box }

// stateLayer moves user state between box agents and the store; one transfer per box at a time.
type stateLayer struct {
	agents     StateAgents
	store      store.Store
	keys       keyring.Keyring
	retryDelay time.Duration
	versioned  store.Versioned
	// dropHead, when set, removes the shared head of every forgotten box.
	dropHead func(p statePath)
	// shared, when set, holds the heads: a commit swaps the head on the version its save read.
	shared *cluster.Store
	// deltaFor reports whether a user's saves write delta records against the day's newest full snapshot.
	deltaFor      func(user string) bool
	accountExists func(ctx context.Context, user string) (bool, error)

	locks     utils.Locks
	scheduled *semaphore.Weighted
	saves     *semaphore.Weighted

	mu    sync.Mutex
	users map[string]*sync.RWMutex
	heads map[statePath]head
	// dropped counts the invalidations, so a head read before one is not cached after it.
	dropped uint64
	pins    map[statePath]map[string]int
	browsed map[statePath]browsed
	bases   map[statePath]*snapshotRecord
	failed  map[statePath]time.Time
}

func newStateLayer(agents StateAgents, st store.Store, keys keyring.Keyring) *stateLayer {
	return &stateLayer{
		agents: agents, store: st, keys: keys, retryDelay: commitRetryDelay, scheduled: semaphore.NewWeighted(scheduledSaves), saves: semaphore.NewWeighted(saveFanout),
		users: map[string]*sync.RWMutex{}, heads: map[statePath]head{}, pins: map[statePath]map[string]int{},
		browsed: map[statePath]browsed{}, bases: map[statePath]*snapshotRecord{}, failed: map[statePath]time.Time{},
	}
}

// save snapshots the state of the agent at ep, a machine of image, and uploads the chunks the user's store lacks.
func (l *stateLayer) save(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, image string, parked bool, consistency agentv1.Consistency, progress dialer.ProgressFunc) (*snapshotRecord, error) {
	if err := l.saves.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer l.saves.Release(1)
	if l.shared == nil || l.versioned == nil {
		unlock, err := l.lockCommit(ctx, p)
		if err != nil {
			return nil, err
		}
		defer unlock()
		rec, keyID, h, err := l.prepare(ctx, auth, p, ep, consistency, progress)
		if err != nil {
			return nil, err
		}
		if err := l.finish(ctx, p, keyID, rec, image, parked, h); err != nil {
			return nil, err
		}
		return rec, nil
	}
	unlockBox := l.locks.Lock(p.box)
	rec, keyID, h, err := l.prepare(ctx, auth, p, ep, consistency, progress)
	unlockBox()
	if err != nil {
		return nil, err
	}
	unlock, err := l.lockCommit(ctx, p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := l.finish(ctx, p, keyID, rec, image, parked, h); err != nil {
		return nil, err
	}
	return rec, nil
}

// lockCommit takes the user's shared lock, the box and the user's gc lock, in the gc's order; the GC sweep takes the last exclusively, so no save is between its index read and its commit.
func (l *stateLayer) lockCommit(ctx context.Context, p statePath) (func(), error) {
	release, err := l.lockShared(ctx, p.user)
	if err != nil {
		return nil, err
	}
	unlock := l.locks.Lock(p.box)
	user := l.userLock(p.user)
	user.RLock()
	return func() {
		user.RUnlock()
		unlock()
		release()
	}, nil
}

func (l *stateLayer) prepare(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, consistency agentv1.Consistency, progress dialer.ProgressFunc) (*snapshotRecord, string, head, error) {
	key, err := l.keys.StateKey(ctx, p.user)
	if err != nil {
		return nil, "", head{}, fmt.Errorf("state key: %w", err)
	}
	h, err := l.head(ctx, p)
	if err != nil {
		return nil, "", head{}, err
	}
	stateKey := &agentv1.StateKey{Key: key.Secret, KeyId: key.ID}
	rec, err := l.snapshot(ctx, auth, p, ep, stateKey, consistency, h.Latest, progress)
	if h.Latest != "" && status.Code(err) == codes.InvalidArgument {
		log.WithFunc("boxes.stateLayer.prepare").WithField("box", p.box).Warnf(ctx, "agent refused a plan on parent %s, planning without it: %v", h.Latest, err)
		rec, err = l.snapshot(ctx, auth, p, ep, stateKey, consistency, "", progress)
	}
	if err != nil {
		return nil, "", head{}, err
	}
	rec.Parent = h.Latest
	return rec, key.ID, h, nil
}

func (l *stateLayer) finish(ctx context.Context, p statePath, keyID string, rec *snapshotRecord, image string, parked bool, h head) error {
	now := time.Now()
	rec.SavedAtMs = now.UnixMilli()
	base, err := l.deltaBase(ctx, p, now)
	if err != nil {
		return err
	}
	err = l.commit(ctx, p, keyID, rec, base, head{Image: image, Parked: parked, version: h.version})
	if errors.Is(err, errStateDeleted) {
		_, deleteErr := DeleteState(ctx, l.store, p.user)
		return errors.Join(err, deleteErr)
	}
	return err
}

func (l *stateLayer) snapshot(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, key *agentv1.StateKey, consistency agentv1.Consistency, parent string, progress dialer.ProgressFunc) (*snapshotRecord, error) {
	rec, err := l.stream(ctx, auth, p, ep, key, consistency, parent, progress)
	if errors.Is(err, dialer.ErrNoSave) {
		return l.planUpload(ctx, auth, p, ep, key, consistency, parent, progress)
	}
	return rec, err
}

// stream saves through State.Save, which puts each chunk the index lacks as the agent cuts it.
func (l *stateLayer) stream(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, key *agentv1.StateKey, consistency agentv1.Consistency, parent string, progress dialer.ProgressFunc) (*snapshotRecord, error) {
	stored, generation, indexed, err := l.index(ctx, p, key.GetKeyId())
	if err != nil {
		return nil, err
	}
	s := &streamedSave{l: l, ctx: ctx, p: p, keyID: key.GetKeyId(), consistency: consistency, progress: progress, stored: stored, indexed: indexed, put: map[string]bool{}}
	first := &agentv1.SaveRequest{Plan: &agentv1.PlanRequest{Key: key, Consistency: consistency, Parent: parent}}
	if err := l.agents.Save(auth(ctx), p.box, ep, first, s.answer); err != nil {
		if errors.Is(err, dialer.ErrNoSave) {
			return nil, err
		}
		return nil, fmt.Errorf("save: %w", err)
	}
	if s.rec == nil || s.final == nil {
		return nil, errors.New("save: the agent ended the save without its plan and manifest")
	}
	if id := s.final.GetManifestId(); id != s.rec.ID {
		return nil, fmt.Errorf("agent finished manifest %q, want %s", id, s.rec.ID)
	}
	s.rec.indexGeneration, s.rec.indexed = generation, s.indexed
	return s.rec, nil
}

func (l *stateLayer) planUpload(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, key *agentv1.StateKey, consistency agentv1.Consistency, parent string, progress dialer.ProgressFunc) (*snapshotRecord, error) {
	var rec *snapshotRecord
	err := l.agents.Plan(auth(ctx), p.box, ep, &agentv1.PlanRequest{Key: key, Consistency: consistency, Parent: parent}, func(page *agentv1.PlanResponse) error {
		var err error
		rec, err = addPlanPage(rec, page, consistency)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	if rec == nil {
		return nil, errors.New("plan: agent sent no plan")
	}
	stored, generation, indexed, err := l.readIndex(ctx, p, key.GetKeyId())
	if err != nil {
		return nil, err
	}
	rec.indexGeneration, rec.indexed = generation, indexed
	var missing []chunk
	seen := map[string]bool{}
	for _, c := range rec.Chunks {
		if stored[c.ID] || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		missing = append(missing, c)
		rec.NewChunks++
		rec.UploadedBytes += c.Size
	}
	if err = l.upload(ctx, auth, p, ep, rec, key, missing, progress); err != nil {
		return nil, err
	}
	return rec, nil
}

// readIndex reads the user's chunk index, opening one when there is none.
func (l *stateLayer) readIndex(ctx context.Context, p statePath, keyID string) (stored map[string]bool, generation int64, indexed bool, err error) {
	stored, generation, indexed, err = l.index(ctx, p, keyID)
	if err == nil && !indexed {
		err = l.retry(ctx, func() error { return l.openIndex(ctx, p, keyID) })
		indexed = true
	}
	return stored, generation, indexed, err
}

// upload sends missing in batches presigned just before each call, and the manifest with the last batch.
func (l *stateLayer) upload(ctx context.Context, auth agentAuth, p statePath, ep machines.Endpoint, rec *snapshotRecord, key *agentv1.StateKey, missing []chunk, progress dialer.ProgressFunc) error {
	var sent uint64
	all := batches(missing)
	for i, batch := range all {
		last := i == len(all)-1
		req := &agentv1.UploadRequest{SnapshotId: rec.ID, Key: key}
		for _, c := range batch {
			put, err := l.store.PresignPut(ctx, p.chunk(c.ID))
			if err != nil {
				return err
			}
			req.Puts = append(req.Puts, &agentv1.PresignedPut{ChunkId: c.ID, Url: put.URL})
		}
		if last {
			manifest, err := l.store.PresignPut(ctx, p.manifest(rec.ID))
			if err != nil {
				return err
			}
			req.Manifest = &agentv1.PresignedPut{ChunkId: rec.ID, Url: manifest.URL}
		}
		offset, size := sent, batchBytes(batch)
		final, err := l.agents.Upload(auth(ctx), p.box, ep, req, plaintextProgress(size, func(tp *agentv1.TransferProgress) {
			tp.DoneBytes += offset
			tp.TotalBytes = rec.UploadedBytes
			tp.Finished = tp.Finished && last
			progress(tp)
		}))
		if err != nil {
			return fmt.Errorf("upload: %w", err)
		}
		sent += size
		if last {
			if id := final.GetManifestId(); id != rec.ID {
				return fmt.Errorf("agent finished manifest %q, want %s", id, rec.ID)
			}
			return nil
		}
	}
	return nil
}

// restore writes snapshot id of p's box into the agent at ep.
func (l *stateLayer) restore(ctx context.Context, p statePath, ep machines.Endpoint, id string, progress dialer.ProgressFunc) (*snapshotRecord, error) {
	release, err := l.lockRestore(ctx, p)
	if err != nil {
		return nil, err
	}
	release = sync.OnceFunc(release)
	defer release()
	unlock := l.locks.Lock(p.box)
	defer unlock()
	if !objectID.MatchString(id) {
		return nil, fmt.Errorf("invalid snapshot id %q", id)
	}
	rec, err := l.readRecord(ctx, p, id, nil)
	if err != nil {
		return nil, err
	}
	key, err := l.keys.StateKey(ctx, p.user)
	if err != nil {
		return nil, fmt.Errorf("state key: %w", err)
	}
	held := l.userLock(p.user)
	held.RLock()
	err = l.materialize(ctx, p, key, id)
	held.RUnlock()
	release()
	if err != nil {
		return nil, err
	}
	manifest, err := l.store.PresignGet(ctx, p.manifest(id))
	if err != nil {
		return nil, err
	}
	first := &agentv1.RestoreRequest{
		Key:      &agentv1.StateKey{Key: key.Secret, KeyId: key.ID},
		Manifest: &agentv1.PresignedGet{ChunkId: id, Url: manifest.URL},
	}
	seen := map[string]bool{}
	var ids []string
	var total uint64
	for _, c := range rec.Chunks {
		if !objectID.MatchString(c.ID) {
			return nil, fmt.Errorf("snapshot %s lists invalid chunk id %q", id, c.ID)
		}
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		total += c.Size
		ids = append(ids, c.ID)
	}
	if _, err := l.agents.Restore(ctx, p.box, ep, l.restorePages(ctx, p, first, ids), plaintextProgress(total, progress)); err != nil {
		return nil, fmt.Errorf("restore: %w", err)
	}
	return rec, nil
}

// restorePages yields first, then ids in pages of presigned GETs, each presigned just before it is sent.
func (l *stateLayer) restorePages(ctx context.Context, p statePath, first *agentv1.RestoreRequest, ids []string) dialer.RestoreRequests {
	return func(yield func(*agentv1.RestoreRequest, error) bool) {
		if !yield(first, nil) {
			return
		}
		for page := range slices.Chunk(ids, pageSize) {
			req := &agentv1.RestoreRequest{Gets: make([]*agentv1.PresignedGet, 0, len(page))}
			for _, id := range page {
				get, err := l.store.PresignGet(ctx, p.chunk(id))
				if err != nil {
					yield(nil, err)
					return
				}
				req.Gets = append(req.Gets, &agentv1.PresignedGet{ChunkId: id, Url: get.URL})
			}
			if !yield(req, nil) {
				return
			}
		}
	}
}

func (l *stateLayer) noteFailed(p statePath) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed[p] = time.Now()
}

func (l *stateLayer) lastFailed(p statePath) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failed[p]
}

// lastSaved returns when p's latest snapshot was saved, 0 when unknown.
func (l *stateLayer) lastSaved(ctx context.Context, p statePath) int64 {
	h, err := l.head(ctx, p)
	if err != nil {
		return 0
	}
	return h.SavedAtMs
}

// commit writes the record (a delta when base is set), the chunk index, the timeline, then the head, so a crash leaves the previous head valid.
func (l *stateLayer) commit(ctx context.Context, p statePath, keyID string, rec *snapshotRecord, base *snapshotRecord, h head) error {
	if err := l.retry(ctx, func() error { return l.putRecord(ctx, p, rec, base) }); err != nil {
		return err
	}
	if err := l.retry(ctx, func() error { return l.addToIndex(ctx, p, keyID, rec) }); err != nil {
		return err
	}
	if err := l.retry(ctx, func() error { return l.addToTimeline(ctx, p, rec.timelineEntry) }); err != nil {
		return err
	}
	h.Latest, h.SavedAtMs = rec.ID, rec.SavedAtMs
	l.mu.Lock()
	dropped := l.dropped
	l.mu.Unlock()
	if l.shared != nil {
		var err error
		if h.version, err = l.swapHead(ctx, p, h); err != nil {
			return err
		}
	}
	if err := l.retry(ctx, func() error { return putJSON(ctx, l.store, p.head(), h) }); err != nil {
		return err
	}
	l.keepHead(p, h, dropped, false)
	return nil
}

// swapHead writes h as p's shared head on h's version and returns the new one, failing when another process committed first.
func (l *stateLayer) swapHead(ctx context.Context, p statePath, h head) (int64, error) {
	next, err := l.shared.SwapHead(ctx, p.user, p.box, headBytes(h), h.version)
	if errors.Is(err, cluster.ErrStale) {
		l.invalidate(p)
		return 0, fmt.Errorf("another api process committed a save of box %s first: %w", p.box, err)
	}
	return next, err
}

// addToIndex merges rec's chunks into the user's index, failing the save when a gc rewrote the index after the save read it or the user's state was deleted since.
func (l *stateLayer) addToIndex(ctx context.Context, p statePath, keyID string, rec *snapshotRecord) error {
	unlock := l.locks.Lock(p.index())
	defer unlock()
	return l.updateJSON(ctx, p.index(), func(idx *chunkIndex, found bool) (bool, error) {
		switch {
		case rec.indexed && !found:
			return false, errStateDeleted
		case idx.Generation != rec.indexGeneration:
			return false, errIndexCollected
		}
		stored := idx.stored(keyID)
		for _, c := range rec.Chunks {
			stored[c.ID] = true
		}
		idx.KeyID, idx.Chunks = keyID, slices.Sorted(maps.Keys(stored))
		idx.Commits++
		return true, nil
	})
}

func (l *stateLayer) openIndex(ctx context.Context, p statePath, keyID string) error {
	release, err := l.lockAccount(ctx, p.user)
	if err != nil {
		return err
	}
	defer release()
	if l.accountExists != nil {
		exists, err := l.accountExists(ctx, p.user)
		if err != nil {
			return err
		}
		if !exists {
			return errStateDeleted
		}
	}
	unlock := l.locks.Lock(p.index())
	defer unlock()
	return l.updateJSON(ctx, p.index(), func(idx *chunkIndex, found bool) (bool, error) {
		idx.KeyID = keyID
		return !found, nil
	})
}

// addToTimeline appends e to p's timeline; a box without one gets it from the GC, which builds it from the records.
func (l *stateLayer) addToTimeline(ctx context.Context, p statePath, e timelineEntry) error {
	return l.updateJSON(ctx, p.timeline(), func(tl *timeline, found bool) (bool, error) {
		if !found || slices.ContainsFunc(tl.Snapshots, func(x timelineEntry) bool { return x.ID == e.ID }) {
			return false, nil
		}
		tl.Snapshots = append(tl.Snapshots, e)
		return true, nil
	})
}

// pin keeps snapshot id of p's box from pruning until the returned func runs.
func (l *stateLayer) pin(ctx context.Context, p statePath, id string) (func(), error) {
	l.mu.Lock()
	if l.pins[p] == nil {
		l.pins[p] = map[string]int{}
	}
	l.pins[p][id]++
	l.mu.Unlock()
	release := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.pins[p][id]--; l.pins[p][id] == 0 {
			delete(l.pins[p], id)
		}
	}
	if l.shared == nil {
		return release, nil
	}
	pinID := rand.Text()
	if err := l.shared.PutPin(ctx, pinID, p.user, p.box, id, time.Now().Add(pinTTL)); err != nil {
		release()
		return func() {}, err
	}
	return func() {
		release()
		unpinCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedTimeout)
		defer cancel()
		if err := l.shared.DeletePin(unpinCtx, pinID); err != nil {
			log.WithFunc("boxes.stateLayer.pin").Warnf(ctx, "the pin of snapshot %s holds until it expires: %v", id, err)
		}
	}, nil
}

// pinned returns the snapshots of p's box that this process's pins and, with a shared table, every process's keep.
func (l *stateLayer) pinned(ctx context.Context, p statePath) (map[string]bool, error) {
	l.mu.Lock()
	out := map[string]bool{}
	for id := range l.pins[p] {
		out[id] = true
	}
	l.mu.Unlock()
	if l.shared == nil {
		return out, nil
	}
	ids, err := l.shared.Pins(ctx, p.user, p.box)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (l *stateLayer) retry(ctx context.Context, fn func() error) error {
	err := fn()
	for attempt := 1; err != nil && !errors.Is(err, store.ErrStale) && !errors.Is(err, errIndexCollected) && !errors.Is(err, errStateDeleted) && attempt < commitAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(l.retryDelay * time.Duration(attempt)):
		}
		err = fn()
	}
	return err
}

// updateJSON rewrites key with edit's change; on a versioned store a write after the read reruns edit on the newer value.
func (l *stateLayer) updateJSON[T any](ctx context.Context, key string, edit func(v *T, found bool) (bool, error)) error {
	for attempt := 1; ; attempt++ {
		var v T
		version, found, err := l.readVersion(ctx, key, &v)
		if err != nil {
			return err
		}
		write, err := edit(&v, found)
		if err != nil || !write {
			return err
		}
		if err = l.writeVersion(ctx, key, v, version); !errors.Is(err, store.ErrStale) || attempt == staleAttempts {
			return err
		}
	}
}

// readVersion decodes key into v and returns its version: "" for a missing object, or for every object when the store does not version.
func (l *stateLayer) readVersion(ctx context.Context, key string, v any) (string, bool, error) {
	if l.versioned == nil {
		err := getJSON(ctx, l.store, key, v)
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		return "", err == nil, err
	}
	raw, version, err := l.versioned.GetVersion(ctx, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return "", false, fmt.Errorf("decode %s: %w", key, err)
	}
	return version, true, nil
}

// writeVersion encodes v into key; with a versioned store it lands only on version, ErrStale otherwise.
func (l *stateLayer) writeVersion(ctx context.Context, key string, v any, version string) error {
	if l.versioned == nil {
		return putJSON(ctx, l.store, key, v)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	return l.versioned.PutIf(ctx, key, raw, version)
}

func (l *stateLayer) head(ctx context.Context, p statePath) (head, error) {
	l.mu.Lock()
	h, ok := l.heads[p]
	dropped := l.dropped
	l.mu.Unlock()
	if ok {
		return h, nil
	}
	if l.shared != nil {
		row, err := l.shared.Head(ctx, p.user, p.box)
		switch {
		case errors.Is(err, cluster.ErrNotFound):
		case err != nil:
			return head{}, err
		default:
			if h, err = decodeHead(row); err != nil {
				return head{}, err
			}
		}
	} else if err := getJSON(ctx, l.store, p.head(), &h); err != nil && !errors.Is(err, store.ErrNotFound) {
		return head{}, err
	}
	l.keepHead(p, h, dropped, true)
	return h, nil
}

// keepHead caches h unless an invalidation followed dropped or the cache holds a newer head, or any head for a read.
func (l *stateLayer) keepHead(p statePath, h head, dropped uint64, read bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, cached := l.heads[p]; l.dropped == dropped && (!cached || !read && cur.version <= h.version) {
		l.heads[p] = h
	}
}

// learnHead caches row, another process's commit, unless a newer version is cached.
func (l *stateLayer) learnHead(row cluster.Head) error {
	h, err := decodeHead(row)
	if err != nil {
		return err
	}
	p := statePath{user: row.User, box: row.Box}
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, ok := l.heads[p]; !ok || cur.version < h.version {
		l.heads[p] = h
	}
	return nil
}

// invalidate drops p's cached head, which another process changed.
func (l *stateLayer) invalidate(p statePath) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.heads, p)
	l.dropped++
}

func (l *stateLayer) forgetHeads(user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.heads, func(p statePath, _ head) bool { return p.user == user })
	l.dropped++
}

func (l *stateLayer) invalidateAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.heads)
	l.dropped++
}

func (l *stateLayer) index(ctx context.Context, p statePath, keyID string) (map[string]bool, int64, bool, error) {
	var idx chunkIndex
	err := getJSON(ctx, l.store, p.index(), &idx)
	if errors.Is(err, store.ErrNotFound) {
		return idx.stored(keyID), 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	return idx.stored(keyID), idx.Generation, true, nil
}

func (l *stateLayer) userLock(user string) *sync.RWMutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.users[user]
	if m == nil {
		m = &sync.RWMutex{}
		l.users[user] = m
	}
	return m
}

func (l *stateLayer) lockShared(ctx context.Context, user string) (func(), error) {
	if l.shared == nil {
		return func() {}, nil
	}
	return l.shared.LockLong(ctx, "state:"+user)
}

func (l *stateLayer) lockDelete(ctx context.Context, user string) (func(), error) {
	if l.shared == nil {
		return func() {}, nil
	}
	return l.shared.LockLongAll(ctx, cluster.Advisory{Name: "delete:" + user}, cluster.Advisory{Name: "state:" + user})
}

func (l *stateLayer) lockAccount(ctx context.Context, user string) (func(), error) {
	if l.shared == nil {
		return func() {}, nil
	}
	return l.shared.LockLongAll(ctx, cluster.Advisory{Name: "delete:" + user, Shared: true})
}

func (l *stateLayer) lockRestore(ctx context.Context, p statePath) (func(), error) {
	if l.shared == nil {
		return func() {}, nil
	}
	return l.shared.LockLongAll(ctx, cluster.Advisory{Name: "delete:" + p.user, Shared: true}, cluster.Advisory{Name: "box:" + p.boxDir()})
}

// streamedSave answers the messages of one State.Save from the index read before it.
type streamedSave struct {
	l           *stateLayer
	ctx         context.Context
	p           statePath
	keyID       string
	consistency agentv1.Consistency
	progress    dialer.ProgressFunc
	stored      map[string]bool
	// indexed is false until the save opens the user's first index, before its first put or at its plan.
	indexed bool
	// put holds the offered chunks the agent was told to put.
	put   map[string]bool
	rec   *snapshotRecord
	final *agentv1.TransferProgress
}

func (s *streamedSave) answer(msg *agentv1.SaveResponse) (*agentv1.SaveRequest, error) {
	if tp := msg.GetProgress(); tp != nil {
		s.progress(tp)
		if tp.GetFinished() {
			s.final = tp
		}
	}
	if len(msg.GetOffers()) > 0 {
		return s.answerOffers(msg.GetOffers())
	}
	if msg.GetPlan() != nil {
		rec, err := addPlanPage(s.rec, msg.GetPlan(), s.consistency)
		if err != nil {
			return nil, err
		}
		s.rec = rec
	}
	if !msg.GetPlanned() {
		return nil, nil
	}
	return s.answerPlanned()
}

func (s *streamedSave) answerPlanned() (*agentv1.SaveRequest, error) {
	if s.rec == nil {
		return nil, errors.New("agent sent no plan")
	}
	if err := s.countNew(); err != nil {
		return nil, err
	}
	if err := s.openIndex(); err != nil {
		return nil, err
	}
	manifest, err := s.l.store.PresignPut(s.ctx, s.p.manifest(s.rec.ID))
	if err != nil {
		return nil, err
	}
	return &agentv1.SaveRequest{Manifest: &agentv1.PresignedPut{ChunkId: s.rec.ID, Url: manifest.URL}}, nil
}

func (s *streamedSave) answerOffers(offers []*agentv1.ChunkRef) (*agentv1.SaveRequest, error) {
	reply := &agentv1.SaveRequest{}
	for _, c := range offers {
		id := c.GetId()
		if !objectID.MatchString(id) {
			return nil, fmt.Errorf("agent offered invalid chunk id %q", id)
		}
		if s.stored[id] {
			reply.Held = append(reply.Held, id)
			continue
		}
		if err := s.openIndex(); err != nil {
			return nil, err
		}
		put, err := s.l.store.PresignPut(s.ctx, s.p.chunk(id))
		if err != nil {
			return nil, err
		}
		s.put[id] = true
		reply.Puts = append(reply.Puts, &agentv1.PresignedPut{ChunkId: id, Url: put.URL})
	}
	return reply, nil
}

// openIndex runs before the first put, so an erased account refuses the save before it writes and the gc bumps the generation over what it puts.
func (s *streamedSave) openIndex() error {
	if s.indexed {
		return nil
	}
	if err := s.l.retry(s.ctx, func() error { return s.l.openIndex(s.ctx, s.p, s.keyID) }); err != nil {
		return err
	}
	s.indexed = true
	return nil
}

// countNew counts the referenced chunks this save put; one neither stored nor offered is one the agent's last upload held and the store has since lost.
func (s *streamedSave) countNew() error {
	seen := map[string]bool{}
	for _, c := range s.rec.Chunks {
		if s.stored[c.ID] || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		if !s.put[c.ID] {
			return status.Errorf(codes.InvalidArgument, "the store lacks chunk %s, which the agent did not offer; plan again without a parent", c.ID)
		}
		s.rec.NewChunks++
		s.rec.UploadedBytes += c.Size
	}
	return nil
}

// addPlanPage adds a page of a plan to rec, which the first page creates.
func addPlanPage(rec *snapshotRecord, page *agentv1.PlanResponse, consistency agentv1.Consistency) (*snapshotRecord, error) {
	if rec == nil {
		if !objectID.MatchString(page.GetSnapshotId()) {
			return nil, fmt.Errorf("agent returned invalid snapshot id %q", page.GetSnapshotId())
		}
		rec = &snapshotRecord{
			ID: page.GetSnapshotId(), Consistency: consistency.String(), TakenAtMs: page.GetTakenAtMs(),
			Files: page.GetFiles(), LogicalBytes: page.GetLogicalBytes(), ChangedFiles: page.ChangedFiles,
		}
	}
	for _, c := range page.GetChunks() {
		if !objectID.MatchString(c.GetId()) {
			return nil, fmt.Errorf("agent returned invalid chunk id %q", c.GetId())
		}
		rec.Chunks = append(rec.Chunks, chunk{ID: c.GetId(), Size: c.GetSize()})
	}
	return rec, nil
}

// batches splits missing into runs of at most pageSize chunks and maxBatchBytes; nothing missing gives one empty batch for the manifest.
func batches(missing []chunk) [][]chunk {
	out := [][]chunk{nil}
	size := uint64(0)
	for _, c := range missing {
		cur := &out[len(out)-1]
		if len(*cur) > 0 && (len(*cur) == pageSize || size+c.Size > maxBatchBytes) {
			out = append(out, nil)
			cur, size = &out[len(out)-1], 0
		}
		*cur = append(*cur, c)
		size += c.Size
	}
	return out
}

func plaintextProgress(size uint64, progress dialer.ProgressFunc) dialer.ProgressFunc {
	return func(p *agentv1.TransferProgress) {
		done := size
		if p.GetTotalChunks() > 0 {
			done = size * uint64(min(p.GetDoneChunks(), p.GetTotalChunks())) / uint64(p.GetTotalChunks())
		}
		progress(&agentv1.TransferProgress{
			DoneBytes: done, TotalBytes: size, DoneChunks: p.GetDoneChunks(), TotalChunks: p.GetTotalChunks(),
			Finished: p.GetFinished(), ManifestId: p.GetManifestId(),
		})
	}
}

func batchBytes(batch []chunk) uint64 {
	var n uint64
	for _, c := range batch {
		n += c.Size
	}
	return n
}

func putJSON(ctx context.Context, st store.Store, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	return st.Put(ctx, key, raw)
}

func getJSON(ctx context.Context, st store.Store, key string, v any) error {
	raw, err := st.Get(ctx, key)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("decode %s: %w", key, err)
	}
	return nil
}
