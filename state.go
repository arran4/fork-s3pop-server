package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// deletionState records committed deletions independently of the source. The
// snapshot and each group of additions are atomic from the caller's view.
type deletionState interface {
	deleted(context.Context) (map[objectIdentity]struct{}, error)
	record(context.Context, []objectIdentity) error
}

type stateConfig struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

type fileState struct {
	path string
	mu   sync.Mutex
}

type stateFile struct {
	Version int              `json:"version"`
	Deleted []objectIdentity `json:"deleted"`
}

func openState(ctx context.Context, cfg *stateConfig) (deletionState, error) {
	if cfg == nil || cfg.Path == "" {
		return nil, errors.New("immutable mode requires a file state backend with a state.path")
	}
	if cfg.Type != "" && cfg.Type != "file" {
		return nil, errors.New("unsupported state backend type; use file")
	}
	path, err := filepath.Abs(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve state path: %w", err)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open state directory: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("state.path must be in an existing directory")
	}
	state := &fileState{path: path}
	if _, err := state.deleted(ctx); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *fileState) load() (stateFile, error) {
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return stateFile{Version: 1}, nil
	}
	if err != nil {
		return stateFile{}, fmt.Errorf("inspect state file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return stateFile{}, errors.New("state.path must name a regular file")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return stateFile{}, fmt.Errorf("read state file: %w", err)
	}
	var file stateFile
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&file); err != nil || file.Version != 1 || file.Deleted == nil {
		return stateFile{}, errors.New("invalid or unsupported state file; restore a known good backup")
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return stateFile{}, errors.New("unexpected trailing data in state file")
	}
	for _, id := range file.Deleted {
		if id.Namespace == "" || id.Bucket == "" || id.Key == "" || id.ETag == "" || id.Size < 0 || id.Modified.IsZero() {
			return stateFile{}, errors.New("invalid object identity in state file")
		}
	}
	return file, nil
}

func deletedSet(file stateFile) map[objectIdentity]struct{} {
	deleted := make(map[objectIdentity]struct{}, len(file.Deleted))
	for _, id := range file.Deleted {
		deleted[id] = struct{}{}
	}
	return deleted
}

func (s *fileState) deleted(ctx context.Context) (map[objectIdentity]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := s.load()
	if err != nil {
		return nil, err
	}
	return deletedSet(file), nil
}

func (s *fileState) record(ctx context.Context, ids []objectIdentity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := s.load()
	if err != nil {
		return err
	}
	known := deletedSet(file)
	count := len(file.Deleted)
	for _, id := range ids {
		if _, exists := known[id]; !exists {
			known[id] = struct{}{}
			file.Deleted = append(file.Deleted, id)
		}
	}
	if len(file.Deleted) == count {
		return nil
	}
	return s.save(ctx, file)
}

func (s *fileState) save(ctx context.Context, file stateFile) error {
	dir := filepath.Dir(s.path)
	temp, err := os.CreateTemp(dir, ".s3pop-state-*")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	defer func() {
		_ = temp.Close()
		_ = os.Remove(temp.Name())
	}()
	if err := json.NewEncoder(temp).Encode(file); err != nil {
		return fmt.Errorf("write state file: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync state file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close state file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), s.path); err != nil {
		return fmt.Errorf("replace state file: %w", err)
	}
	if runtime.GOOS == "windows" {
		return nil // Windows does not support syncing a directory handle this way.
	}
	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open state directory to sync: %w", err)
	}
	defer func() { _ = directory.Close() }()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	return nil
}
