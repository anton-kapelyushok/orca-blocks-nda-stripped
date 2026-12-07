package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

type Backend struct {
	NodeID string
	Repo   Repository
	Remote ObjectStore
	Cache  *LocalCache

	mu       sync.Mutex
	sessions map[string]*Session
	fetches  singleflight.Group
}

type CommitOptions struct {
	UploadBatchChunks int
	OnProgress        func(CommitProgress)
}

type CommitProgress struct {
	Phase         string
	DoneChunks    int
	TotalChunks   int
	Uploaded      int
	Skipped       int
	Bytes         int64
	SnapshotID    string
	ManifestKey   string
	ManifestItems int
	PhaseTimings  map[string]int64
}

type Session struct {
	ID             string
	Volume         Volume
	BaseSnapshotID string
	BaseManifest   Manifest
	Dirty          map[int64]struct{}
	DirtyDir       string
	StatsMu        sync.Mutex
	Stats          SessionStats
}

type SessionStats struct {
	CacheHits              int64                   `json:"cache_hits"`
	CacheMisses            int64                   `json:"cache_misses"`
	RemoteFetches          int64                   `json:"remote_fetches"`
	UniqueRemoteFetches    int64                   `json:"unique_remote_fetches"`
	DuplicateRemoteFetches int64                   `json:"duplicate_remote_fetches"`
	ZeroFills              int64                   `json:"zero_fills"`
	DirtyChunks            int                     `json:"dirty_chunks"`
	CacheHitChunks         []ChunkCounter          `json:"cache_hit_chunks,omitempty"`
	CacheMissChunks        []ChunkCounter          `json:"cache_miss_chunks,omitempty"`
	RemoteFetchChunks      []ChunkCounter          `json:"remote_fetch_chunks,omitempty"`
	Latency                map[string]LatencyStats `json:"latency,omitempty"`
	SlowOperations         []SlowOperation         `json:"slow_operations,omitempty"`
}

type ChunkCounter struct {
	Index   int64  `json:"index"`
	Count   int64  `json:"count"`
	ChunkID string `json:"chunk_id,omitempty"`
}

type LatencyStats struct {
	Count     int64            `json:"count"`
	TotalMS   int64            `json:"total_ms"`
	MaxMS     int64            `json:"max_ms"`
	Histogram map[string]int64 `json:"histogram"`
}

type SlowOperation struct {
	At         string `json:"at"`
	Op         string `json:"op"`
	Source     string `json:"source"`
	Offset     int64  `json:"offset,omitempty"`
	Length     int64  `json:"length,omitempty"`
	ChunkIndex int64  `json:"chunk_index,omitempty"`
	ChunkID    string `json:"chunk_id,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

func NewBackend(nodeID string, repo Repository, remote ObjectStore, cache *LocalCache) *Backend {
	return &Backend{
		NodeID:   nodeID,
		Repo:     repo,
		Remote:   remote,
		Cache:    cache,
		sessions: map[string]*Session{},
	}
}

// CreateVolume records a logical block volume. It does not allocate or upload
// any data; missing chunks read as zeroes until a snapshot manifest points at
// concrete remote chunks.
func (b *Backend) CreateVolume(ctx context.Context, id string, sizeBytes, chunkSize int64) (Volume, error) {
	if id == "" {
		id = uuid.NewString()
	}
	return b.Repo.CreateVolume(ctx, Volume{
		VolumeID:  id,
		SizeBytes: sizeBytes,
		ChunkSize: chunkSize,
	})
}

// StartSession opens a node-local read/write view of the volume's latest
// snapshot. It loads the snapshot manifest from the remote object store and
// creates a disk-backed dirty overlay for writes made during this session.
func (b *Backend) StartSession(ctx context.Context, volumeID string) (*Session, error) {
	volume, err := b.Repo.GetVolume(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	manifest := Manifest{}
	if volume.LatestSnapshotID != "" {
		snapshot, err := b.Repo.GetSnapshot(ctx, volume.LatestSnapshotID)
		if err != nil {
			return nil, err
		}
		manifest, err = b.loadManifestFromObjectStore(ctx, snapshot.ManifestKey)
		if err != nil {
			return nil, err
		}
	}

	sessionID := uuid.NewString()
	dirtyDir := filepath.Join(b.Cache.dir, "dirty-sessions", sessionID)
	if err := os.MkdirAll(dirtyDir, 0o755); err != nil {
		return nil, err
	}

	session := &Session{
		ID:             sessionID,
		Volume:         volume,
		BaseSnapshotID: volume.LatestSnapshotID,
		BaseManifest:   manifest,
		Dirty:          map[int64]struct{}{},
		DirtyDir:       dirtyDir,
	}
	b.mu.Lock()
	b.sessions[session.ID] = session
	b.mu.Unlock()
	if err := b.Repo.UpdateLastNode(ctx, volumeID, b.NodeID); err != nil {
		b.mu.Lock()
		delete(b.sessions, session.ID)
		b.mu.Unlock()
		_ = os.RemoveAll(dirtyDir)
		return nil, err
	}
	return session, nil
}

// Read is the backend read entrypoint used by HTTP handlers and vhost-user-blk.
// It splits the byte range into chunk ranges and delegates each range to
// read_path.go, where dirty overlay, local cache, remote S3/MinIO, and zero-fill
// routing is explicit.
func (b *Backend) Read(ctx context.Context, sessionID string, offset, length int64) ([]byte, error) {
	started := time.Now()
	session, err := b.session(sessionID)
	if err != nil {
		return nil, err
	}
	var readErr error
	defer func() {
		session.recordBackendRead(offset, length, time.Since(started), readErr)
	}()
	if offset+length > session.Volume.SizeBytes {
		readErr = fmt.Errorf("read exceeds volume size")
		return nil, readErr
	}
	ranges, err := ChunkIndexes(offset, length, session.Volume.ChunkSize)
	if err != nil {
		readErr = err
		return nil, err
	}
	out := make([]byte, length)
	var outPos int64
	for _, r := range ranges {
		partLen := int(r.ReqEnd - r.ReqStart)
		part, err := b.readChunkRange(ctx, session, r.Index, int64(r.ChunkStart), partLen)
		if err != nil {
			readErr = err
			return nil, err
		}
		copy(out[outPos:outPos+int64(partLen)], part)
		outPos += int64(partLen)
	}
	return out, nil
}

// Write is the backend write entrypoint used by HTTP handlers and vhost-user-blk.
// It materializes a clean chunk once, then patches later writes directly into the
// session-local dirty overlay. It does not upload to S3; commit does that.
func (b *Backend) Write(ctx context.Context, sessionID string, offset int64, data []byte) error {
	started := time.Now()
	session, err := b.session(sessionID)
	if err != nil {
		return err
	}
	var writeErr error
	defer func() {
		session.recordBackendWrite(offset, len(data), time.Since(started), writeErr)
	}()
	if offset < 0 || offset+int64(len(data)) > session.Volume.SizeBytes {
		writeErr = fmt.Errorf("write exceeds volume size")
		return writeErr
	}
	ranges, err := ChunkIndexes(offset, int64(len(data)), session.Volume.ChunkSize)
	if err != nil {
		writeErr = err
		return err
	}
	var dataPos int64
	for _, r := range ranges {
		partLen := r.ReqEnd - r.ReqStart
		part := data[dataPos : dataPos+partLen]

		dirtyStarted := time.Now()
		if session.hasDirtyChunk(r.Index) {
			if err := session.writeDirtyRange(r.Index, int64(r.ChunkStart), part); err != nil {
				session.recordDirtyWrite(r.Index, time.Since(dirtyStarted), err)
				writeErr = err
				return err
			}
		} else {
			chunk, err := b.readFullSnapshotChunk(ctx, session, r.Index)
			if err != nil {
				session.recordDirtyWrite(r.Index, time.Since(dirtyStarted), err)
				writeErr = err
				return err
			}
			chunk = append([]byte(nil), chunk...)
			copy(chunk[r.ChunkStart:r.ChunkStart+int(partLen)], part)
			if err := session.writeDirtyChunk(r.Index, chunk); err != nil {
				session.recordDirtyWrite(r.Index, time.Since(dirtyStarted), err)
				writeErr = err
				return err
			}
			session.Dirty[r.Index] = struct{}{}
		}
		session.recordDirtyWrite(r.Index, time.Since(dirtyStarted), nil)
		dataPos += partLen
	}
	return nil
}

func (b *Backend) Commit(ctx context.Context, sessionID string) (Snapshot, error) {
	return b.CommitWithOptions(ctx, sessionID, CommitOptions{})
}

// CommitWithOptions is the remote persistence entrypoint. It uploads dirty
// chunks to the remote object store in bounded batches, writes a new manifest,
// records the snapshot in metadata, advances the volume pointer, and clears the
// local dirty overlay.
func (b *Backend) CommitWithOptions(ctx context.Context, sessionID string, opts CommitOptions) (Snapshot, error) {
	session, err := b.session(sessionID)
	if err != nil {
		return Snapshot{}, err
	}
	batchSize := opts.UploadBatchChunks
	if batchSize <= 0 {
		batchSize = 16
	}

	manifest := CopyManifest(session.BaseManifest)
	dirtyIndexes := make([]int64, 0, len(session.Dirty))
	for idx := range session.Dirty {
		dirtyIndexes = append(dirtyIndexes, idx)
	}
	sort.Slice(dirtyIndexes, func(i, j int) bool { return dirtyIndexes[i] < dirtyIndexes[j] })
	progress := func(p CommitProgress) {
		if opts.OnProgress != nil {
			opts.OnProgress(p)
		}
	}
	progress(CommitProgress{Phase: "start", TotalChunks: len(dirtyIndexes), ManifestItems: len(manifest)})
	doneChunks := 0
	uploadedChunks := 0
	skippedChunks := 0
	var committedBytes int64
	phaseTimings := map[string]int64{}
	for start := 0; start < len(dirtyIndexes); start += batchSize {
		end := start + batchSize
		if end > len(dirtyIndexes) {
			end = len(dirtyIndexes)
		}
		stats, err := b.commitDirtyChunksToObjectStore(ctx, session, dirtyIndexes[start:end], manifest)
		if err != nil {
			return Snapshot{}, err
		}
		doneChunks += stats.chunks
		uploadedChunks += stats.uploaded
		skippedChunks += stats.skipped
		committedBytes += stats.bytes
		mergeTimings(phaseTimings, stats.timings)
		progress(CommitProgress{
			Phase:         "chunks",
			DoneChunks:    doneChunks,
			TotalChunks:   len(dirtyIndexes),
			Uploaded:      uploadedChunks,
			Skipped:       skippedChunks,
			Bytes:         committedBytes,
			ManifestItems: len(manifest),
			PhaseTimings:  cloneTimings(phaseTimings),
		})
	}

	snapshotID := uuid.NewString()
	manifestKey := manifestKey(snapshotID)
	progress(CommitProgress{Phase: "save_manifest", DoneChunks: doneChunks, TotalChunks: len(dirtyIndexes), Uploaded: uploadedChunks, Skipped: skippedChunks, Bytes: committedBytes, SnapshotID: snapshotID, ManifestKey: manifestKey, ManifestItems: len(manifest), PhaseTimings: cloneTimings(phaseTimings)})
	started := time.Now()
	if err := b.saveManifestToObjectStore(ctx, manifestKey, manifest); err != nil {
		return Snapshot{}, err
	}
	phaseTimings["save_manifest"] += time.Since(started).Milliseconds()
	snapshot := Snapshot{SnapshotID: snapshotID, VolumeID: session.Volume.VolumeID, ManifestKey: manifestKey}
	progress(CommitProgress{Phase: "record_snapshot", DoneChunks: doneChunks, TotalChunks: len(dirtyIndexes), Uploaded: uploadedChunks, Skipped: skippedChunks, Bytes: committedBytes, SnapshotID: snapshotID, ManifestKey: manifestKey, ManifestItems: len(manifest), PhaseTimings: cloneTimings(phaseTimings)})
	started = time.Now()
	if err := b.Repo.CreateSnapshot(ctx, snapshot); err != nil {
		return Snapshot{}, err
	}
	phaseTimings["record_snapshot"] += time.Since(started).Milliseconds()
	progress(CommitProgress{Phase: "update_volume", DoneChunks: doneChunks, TotalChunks: len(dirtyIndexes), Uploaded: uploadedChunks, Skipped: skippedChunks, Bytes: committedBytes, SnapshotID: snapshotID, ManifestKey: manifestKey, ManifestItems: len(manifest), PhaseTimings: cloneTimings(phaseTimings)})
	started = time.Now()
	if err := b.Repo.UpdateLatestSnapshot(ctx, session.Volume.VolumeID, snapshotID); err != nil {
		return Snapshot{}, err
	}
	phaseTimings["update_volume"] += time.Since(started).Milliseconds()
	session.BaseSnapshotID = snapshotID
	session.BaseManifest = manifest
	progress(CommitProgress{Phase: "clear_dirty", DoneChunks: doneChunks, TotalChunks: len(dirtyIndexes), Uploaded: uploadedChunks, Skipped: skippedChunks, Bytes: committedBytes, SnapshotID: snapshotID, ManifestKey: manifestKey, ManifestItems: len(manifest), PhaseTimings: cloneTimings(phaseTimings)})
	started = time.Now()
	if err := session.clearDirtyOverlay(); err != nil {
		return Snapshot{}, err
	}
	phaseTimings["clear_dirty"] += time.Since(started).Milliseconds()
	progress(CommitProgress{Phase: "done", DoneChunks: doneChunks, TotalChunks: len(dirtyIndexes), Uploaded: uploadedChunks, Skipped: skippedChunks, Bytes: committedBytes, SnapshotID: snapshotID, ManifestKey: manifestKey, ManifestItems: len(manifest), PhaseTimings: cloneTimings(phaseTimings)})
	return snapshot, nil
}

type commitBatchStats struct {
	chunks   int
	uploaded int
	skipped  int
	bytes    int64
	timings  map[string]int64
}

func mergeTimings(dst, src map[string]int64) {
	for k, v := range src {
		dst[k] += v
	}
}

func cloneTimings(in map[string]int64) map[string]int64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (b *Backend) Stop(sessionID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	session, ok := b.sessions[sessionID]
	if !ok {
		return ErrNotFound
	}
	delete(b.sessions, sessionID)
	return os.RemoveAll(session.DirtyDir)
}

// Stats reports per-session routing counters. Cache/remote counters are updated
// inside read_path.go while a session is active.
func (b *Backend) Stats(sessionID string) (SessionStats, error) {
	session, err := b.session(sessionID)
	if err != nil {
		return SessionStats{}, err
	}
	stats := session.statsSnapshot()
	stats.DirtyChunks = len(session.Dirty)
	return stats, nil
}

// FlushDirty fsyncs the node-local dirty overlay. It is used before committing
// writes produced by a Firecracker guest.
func (b *Backend) FlushDirty(sessionID string) error {
	session, err := b.session(sessionID)
	if err != nil {
		return err
	}
	return session.flushDirtyOverlay()
}

func (b *Backend) session(sessionID string) (*Session, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.sessions[sessionID]
	if !ok {
		return nil, ErrNotFound
	}
	return s, nil
}

func normalizeChunk(b []byte, chunkSize int64) ([]byte, error) {
	if int64(len(b)) == chunkSize {
		return b, nil
	}
	if int64(len(b)) > chunkSize {
		return nil, fmt.Errorf("chunk length %d exceeds chunk size %d", len(b), chunkSize)
	}
	out := ZeroChunk(chunkSize)
	copy(out, b)
	return out, nil
}

func chunkKey(chunkID string) string {
	return "chunks/" + chunkID
}

func manifestKey(snapshotID string) string {
	return "manifests/" + snapshotID + ".json"
}
