package storage

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

func (s *Session) hasDirtyChunk(index int64) bool {
	_, ok := s.Dirty[index]
	return ok
}

func (s *Session) dirtyPath(index int64) string {
	return filepath.Join(s.DirtyDir, strconv.FormatInt(index, 10))
}

func (s *Session) readDirtyChunk(index, chunkSize int64) ([]byte, error) {
	chunk, err := os.ReadFile(s.dirtyPath(index))
	if err != nil {
		return nil, err
	}
	return normalizeChunk(chunk, chunkSize)
}

func (s *Session) readDirtyRange(index, offset int64, length int) ([]byte, error) {
	file, err := os.Open(s.dirtyPath(index))
	if err != nil {
		return nil, err
	}
	defer file.Close()

	out := make([]byte, length)
	n, err := file.ReadAt(out, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n < length {
		clear(out[n:])
	}
	return out, nil
}

func (s *Session) writeDirtyChunk(index int64, chunk []byte) error {
	return os.WriteFile(s.dirtyPath(index), chunk, 0o644)
}

func (s *Session) writeDirtyRange(index, offset int64, data []byte) error {
	file, err := os.OpenFile(s.dirtyPath(index), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	written := 0
	for written < len(data) {
		n, err := file.WriteAt(data[written:], offset+int64(written))
		written += n
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) flushDirtyOverlay() error {
	for index := range s.Dirty {
		file, err := os.OpenFile(s.dirtyPath(index), os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	dir, err := os.Open(s.DirtyDir)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}

func (s *Session) clearDirtyOverlay() error {
	if err := os.RemoveAll(s.DirtyDir); err != nil {
		return err
	}
	if err := os.MkdirAll(s.DirtyDir, 0o755); err != nil {
		return err
	}
	s.Dirty = map[int64]struct{}{}
	return nil
}
