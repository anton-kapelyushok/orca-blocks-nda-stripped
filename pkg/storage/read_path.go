package storage

import (
	"context"
	"errors"
	"time"
)

// readChunkRange is the read-path router used by Backend.Read.
//
// Order matters:
// 1. session dirty overlay, for writes made by the running VM/session
// 2. base snapshot manifest, to map chunk index -> immutable chunk id
// 3. node-local cache, first memory and then disk through LocalCache
// 4. remote object store, normally S3/MinIO, followed by local cache fill
// 5. zero-fill when the snapshot has no chunk for this range
func (b *Backend) readChunkRange(ctx context.Context, session *Session, index, chunkOffset int64, length int) ([]byte, error) {
	if session.hasDirtyChunk(index) {
		started := time.Now()
		out, err := session.readDirtyRange(index, chunkOffset, length)
		session.recordDirtyRead(index, time.Since(started), err)
		return out, err
	}

	chunkID, ok := session.BaseManifest[index]
	if !ok {
		session.recordZeroFill(index, index*session.Volume.ChunkSize+chunkOffset, length)
		return make([]byte, length), nil
	}

	if cached, ok, err := b.readChunkRangeFromLocalCache(session, index, chunkID, chunkOffset, length); err != nil {
		return nil, err
	} else if ok {
		return cached, nil
	}

	remote, err := b.fetchChunkFromObjectStore(ctx, session, index, chunkID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			session.recordZeroFill(index, index*session.Volume.ChunkSize+chunkOffset, length)
			return make([]byte, length), nil
		}
		return nil, err
	}
	return append([]byte(nil), remote[chunkOffset:chunkOffset+int64(length)]...), nil
}

// readWritableChunk returns a full mutable chunk for Backend.Write.
// Existing dirty chunks are reused; otherwise the base snapshot chunk is
// materialized through the same cache/S3 path as reads, then copied before patching.
func (b *Backend) readWritableChunk(ctx context.Context, session *Session, index int64) ([]byte, error) {
	if session.hasDirtyChunk(index) {
		started := time.Now()
		chunk, err := session.readDirtyChunk(index, session.Volume.ChunkSize)
		session.recordDirtyRead(index, time.Since(started), err)
		return chunk, err
	}

	chunk, err := b.readFullSnapshotChunk(ctx, session, index)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), chunk...), nil
}

func (b *Backend) readFullSnapshotChunk(ctx context.Context, session *Session, index int64) ([]byte, error) {
	chunkID, ok := session.BaseManifest[index]
	if !ok {
		session.recordZeroFill(index, index*session.Volume.ChunkSize, int(session.Volume.ChunkSize))
		return ZeroChunk(session.Volume.ChunkSize), nil
	}

	if cached, ok, err := b.readFullChunkFromLocalCache(session, index, chunkID); err != nil {
		return nil, err
	} else if ok {
		return cached, nil
	}

	remote, err := b.fetchChunkFromObjectStore(ctx, session, index, chunkID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			session.recordZeroFill(index, index*session.Volume.ChunkSize, int(session.Volume.ChunkSize))
			return ZeroChunk(session.Volume.ChunkSize), nil
		}
		return nil, err
	}
	return remote, nil
}

func (b *Backend) readChunkRangeFromLocalCache(session *Session, index int64, chunkID string, chunkOffset int64, length int) ([]byte, bool, error) {
	started := time.Now()
	cached, ok, err := b.Cache.GetRange(chunkID, chunkOffset, length)
	if err != nil || !ok {
		if !ok && err == nil {
			session.recordCacheMiss(index, chunkID, time.Since(started))
		}
		return nil, ok, err
	}
	session.recordCacheHit(index, chunkID, time.Since(started))
	return cached, true, nil
}

func (b *Backend) readFullChunkFromLocalCache(session *Session, index int64, chunkID string) ([]byte, bool, error) {
	started := time.Now()
	cached, ok, err := b.Cache.Get(chunkID)
	if err != nil || !ok {
		if !ok && err == nil {
			session.recordCacheMiss(index, chunkID, time.Since(started))
		}
		return nil, ok, err
	}
	session.recordCacheHit(index, chunkID, time.Since(started))
	chunk, err := normalizeChunk(cached, session.Volume.ChunkSize)
	if err != nil {
		return nil, false, err
	}
	return chunk, true, nil
}

func (b *Backend) fetchChunkFromObjectStore(ctx context.Context, session *Session, index int64, chunkID string) ([]byte, error) {
	started := time.Now()
	value, err, shared := b.fetches.Do(chunkID, func() (any, error) {
		remoteStarted := time.Now()
		remote, err := b.Remote.Get(ctx, chunkKey(chunkID))
		session.recordRemoteFetch(index, chunkID, time.Since(remoteStarted), false, err)
		if err != nil {
			return nil, err
		}
		remote, err = normalizeChunk(remote, session.Volume.ChunkSize)
		if err != nil {
			return nil, err
		}
		cacheStarted := time.Now()
		if err := b.Cache.Put(chunkID, remote); err != nil {
			session.recordChunkEvent("local_cache", "put", index, chunkID, 0, len(remote), time.Since(cacheStarted), err)
			return nil, err
		}
		session.recordChunkEvent("local_cache", "put", index, chunkID, 0, len(remote), time.Since(cacheStarted), nil)
		return remote, nil
	})
	if err != nil {
		session.recordRemoteFetch(index, chunkID, time.Since(started), shared, err)
		return nil, err
	}
	if shared {
		session.recordRemoteFetch(index, chunkID, time.Since(started), true, nil)
	}
	remote := value.([]byte)
	return remote, nil
}
