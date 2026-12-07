package storage

import (
	"context"
	"time"
)

type dirtyChunkForCommit struct {
	index int64
	id    string
	bytes []byte
}

// commitDirtyChunksToObjectStore is the commit upload path.
//
// It reads dirty overlay files, hashes their content-addressed chunk IDs,
// uploads missing chunks to the remote object store, refreshes local cache,
// and patches the new manifest in memory. The caller persists the manifest
// and records the snapshot after all batches have completed.
func (b *Backend) commitDirtyChunksToObjectStore(ctx context.Context, session *Session, indexes []int64, manifest Manifest) (commitBatchStats, error) {
	batch, stats, err := session.stageDirtyChunksForCommit(indexes)
	if err != nil {
		return stats, err
	}

	for _, item := range batch {
		started := time.Now()
		if err := b.uploadDirtyChunkIfMissing(ctx, item, &stats); err != nil {
			return stats, err
		}
		stats.addTiming("s3_exists_and_put", started)
		started = time.Now()
		if err := b.Cache.Put(item.id, item.bytes); err != nil {
			return stats, err
		}
		stats.addTiming("local_cache_put", started)
		manifest[item.index] = item.id
		stats.chunks++
		stats.bytes += int64(len(item.bytes))
	}
	return stats, nil
}

func (s *Session) stageDirtyChunksForCommit(indexes []int64) ([]dirtyChunkForCommit, commitBatchStats, error) {
	batch := make([]dirtyChunkForCommit, 0, len(indexes))
	var stats commitBatchStats
	for _, idx := range indexes {
		started := time.Now()
		chunk, err := s.readDirtyChunk(idx, s.Volume.ChunkSize)
		stats.addTiming("read_dirty_chunks", started)
		if err != nil {
			return nil, stats, err
		}
		started = time.Now()
		id := HashChunk(chunk)
		stats.addTiming("hash_dirty_chunks", started)
		batch = append(batch, dirtyChunkForCommit{
			index: idx,
			id:    id,
			bytes: chunk,
		})
	}
	return batch, stats, nil
}

func (b *Backend) uploadDirtyChunkIfMissing(ctx context.Context, item dirtyChunkForCommit, stats *commitBatchStats) error {
	key := chunkKey(item.id)
	started := time.Now()
	exists, err := b.Remote.Exists(ctx, key)
	stats.addTiming("s3_head_object", started)
	if err != nil {
		return err
	}
	if exists {
		stats.skipped++
		return nil
	}
	started = time.Now()
	if err := b.Remote.Put(ctx, key, item.bytes); err != nil {
		stats.addTiming("s3_put_object", started)
		return err
	}
	stats.addTiming("s3_put_object", started)
	stats.uploaded++
	return nil
}

func (s *commitBatchStats) addTiming(name string, started time.Time) {
	if s.timings == nil {
		s.timings = map[string]int64{}
	}
	s.timings[name] += time.Since(started).Milliseconds()
}
