package storage

import (
	"sort"
	"time"
)

const maxSlowOperations = 64

func (s *Session) recordCacheHit(index int64, chunkID string, duration time.Duration) {
	s.recordChunkEvent("local_cache", "cache_hit", index, chunkID, 0, 0, duration, nil)
}

func (s *Session) recordCacheMiss(index int64, chunkID string, duration time.Duration) {
	s.recordChunkEvent("local_cache", "cache_miss", index, chunkID, 0, 0, duration, nil)
}

func (s *Session) recordRemoteFetch(index int64, chunkID string, duration time.Duration, shared bool, err error) {
	s.StatsMu.Lock()
	defer s.StatsMu.Unlock()
	if shared {
		s.Stats.DuplicateRemoteFetches++
		s.recordLatencyLocked("remote_fetch_wait", duration)
		if duration >= 100*time.Millisecond || err != nil {
			s.recordSlowLocked(SlowOperation{
				At:         time.Now().UTC().Format(time.RFC3339Nano),
				Op:         "remote_fetch_wait",
				Source:     "remote",
				ChunkIndex: index,
				ChunkID:    chunkID,
				DurationMS: duration.Milliseconds(),
				Error:      errString(err),
			})
		}
		return
	}
	switch {
	case err == nil:
		s.Stats.RemoteFetches++
		incrementChunk(&s.Stats.RemoteFetchChunks, index, chunkID)
		s.Stats.UniqueRemoteFetches = int64(len(s.Stats.RemoteFetchChunks))
	}
	s.recordLatencyLocked("remote_fetch", duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         "remote_fetch",
			Source:     "remote",
			ChunkIndex: index,
			ChunkID:    chunkID,
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
}

func (s *Session) recordZeroFill(index, offset int64, length int) {
	s.StatsMu.Lock()
	s.Stats.ZeroFills++
	s.recordLatencyLocked("zero_fill", 0)
	s.recordSlowLocked(SlowOperation{
		At:         time.Now().UTC().Format(time.RFC3339Nano),
		Op:         "zero_fill",
		Source:     "manifest",
		Offset:     offset,
		Length:     int64(length),
		ChunkIndex: index,
	})
	s.StatsMu.Unlock()
}

func (s *Session) recordBackendRead(offset, length int64, duration time.Duration, err error) {
	s.StatsMu.Lock()
	s.recordLatencyLocked("backend_read", duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         "read",
			Source:     "backend",
			Offset:     offset,
			Length:     length,
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
	s.StatsMu.Unlock()
}

func (s *Session) recordBackendWrite(offset int64, length int, duration time.Duration, err error) {
	s.StatsMu.Lock()
	s.recordLatencyLocked("backend_write", duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         "write",
			Source:     "backend",
			Offset:     offset,
			Length:     int64(length),
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
	s.StatsMu.Unlock()
}

func (s *Session) recordDirtyRead(index int64, duration time.Duration, err error) {
	s.StatsMu.Lock()
	s.recordLatencyLocked("dirty_read", duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         "read",
			Source:     "dirty",
			ChunkIndex: index,
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
	s.StatsMu.Unlock()
}

func (s *Session) recordDirtyWrite(index int64, duration time.Duration, err error) {
	s.StatsMu.Lock()
	s.recordLatencyLocked("dirty_write", duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         "write",
			Source:     "dirty",
			ChunkIndex: index,
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
	s.StatsMu.Unlock()
}

func (s *Session) recordChunkEvent(source, op string, index int64, chunkID string, offset int64, length int, duration time.Duration, err error) {
	s.StatsMu.Lock()
	defer s.StatsMu.Unlock()
	switch op {
	case "cache_hit":
		s.Stats.CacheHits++
		incrementChunk(&s.Stats.CacheHitChunks, index, chunkID)
	case "cache_miss":
		s.Stats.CacheMisses++
		incrementChunk(&s.Stats.CacheMissChunks, index, chunkID)
	case "remote_fetch":
		if err == nil {
			s.Stats.RemoteFetches++
			incrementChunk(&s.Stats.RemoteFetchChunks, index, chunkID)
			s.Stats.UniqueRemoteFetches = int64(len(s.Stats.RemoteFetchChunks))
		}
	}
	s.recordLatencyLocked(source+"_"+op, duration)
	if duration >= 100*time.Millisecond || err != nil {
		s.recordSlowLocked(SlowOperation{
			At:         time.Now().UTC().Format(time.RFC3339Nano),
			Op:         op,
			Source:     source,
			Offset:     offset,
			Length:     int64(length),
			ChunkIndex: index,
			ChunkID:    chunkID,
			DurationMS: duration.Milliseconds(),
			Error:      errString(err),
		})
	}
}

func (s *Session) recordLatencyLocked(name string, duration time.Duration) {
	if s.Stats.Latency == nil {
		s.Stats.Latency = map[string]LatencyStats{}
	}
	stat := s.Stats.Latency[name]
	if stat.Histogram == nil {
		stat.Histogram = map[string]int64{}
	}
	ms := duration.Milliseconds()
	stat.Count++
	stat.TotalMS += ms
	if ms > stat.MaxMS {
		stat.MaxMS = ms
	}
	stat.Histogram[latencyBucket(duration)]++
	s.Stats.Latency[name] = stat
}

func (s *Session) recordSlowLocked(op SlowOperation) {
	s.Stats.SlowOperations = append(s.Stats.SlowOperations, op)
	if len(s.Stats.SlowOperations) > maxSlowOperations {
		s.Stats.SlowOperations = append([]SlowOperation(nil), s.Stats.SlowOperations[len(s.Stats.SlowOperations)-maxSlowOperations:]...)
	}
}

func (s *Session) statsSnapshot() SessionStats {
	s.StatsMu.Lock()
	defer s.StatsMu.Unlock()
	out := s.Stats
	out.CacheHitChunks = cloneCounters(out.CacheHitChunks)
	out.CacheMissChunks = cloneCounters(out.CacheMissChunks)
	out.RemoteFetchChunks = cloneCounters(out.RemoteFetchChunks)
	out.Latency = cloneLatency(out.Latency)
	out.SlowOperations = append([]SlowOperation(nil), out.SlowOperations...)
	return out
}

func incrementChunk(counters *[]ChunkCounter, index int64, chunkID string) {
	for i := range *counters {
		if (*counters)[i].Index == index && (*counters)[i].ChunkID == chunkID {
			(*counters)[i].Count++
			return
		}
	}
	*counters = append(*counters, ChunkCounter{Index: index, Count: 1, ChunkID: chunkID})
	sort.Slice(*counters, func(i, j int) bool {
		if (*counters)[i].Index == (*counters)[j].Index {
			return (*counters)[i].ChunkID < (*counters)[j].ChunkID
		}
		return (*counters)[i].Index < (*counters)[j].Index
	})
}

func cloneCounters(in []ChunkCounter) []ChunkCounter {
	return append([]ChunkCounter(nil), in...)
}

func cloneLatency(in map[string]LatencyStats) map[string]LatencyStats {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]LatencyStats, len(in))
	for k, v := range in {
		hist := make(map[string]int64, len(v.Histogram))
		for bucket, count := range v.Histogram {
			hist[bucket] = count
		}
		v.Histogram = hist
		out[k] = v
	}
	return out
}

func latencyBucket(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return "<1ms"
	case d < 5*time.Millisecond:
		return "1-4ms"
	case d < 10*time.Millisecond:
		return "5-9ms"
	case d < 25*time.Millisecond:
		return "10-24ms"
	case d < 50*time.Millisecond:
		return "25-49ms"
	case d < 100*time.Millisecond:
		return "50-99ms"
	case d < 250*time.Millisecond:
		return "100-249ms"
	case d < time.Second:
		return "250-999ms"
	default:
		return ">=1s"
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
