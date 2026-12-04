package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// cursorStore keeps each worker's last processed event position across helper
// restarts, so a restart resumes from it instead of waking for the unread
// backlog again. Only the first start of a worker (no saved position) wakes
// for its unread backlog, and only once a state file exists.
type cursorStore struct {
	mu      sync.Mutex
	path    string
	cursors map[string]string
	// existed is false when no state file was found: the helper then only
	// records positions and sends no backlog wakes (a fresh install, or the
	// first run of this version on a machine that already had wakes).
	existed bool
}

func openCursorStore(path string) *cursorStore {
	s := &cursorStore{path: path, cursors: map[string]string{}}
	if data, err := os.ReadFile(path); err == nil {
		s.existed = json.Unmarshal(data, &s.cursors) == nil
	}
	return s
}

func (s *cursorStore) get(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursors[key]
}

func (s *cursorStore) set(key, cursor string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursors[key] == cursor {
		return
	}
	s.cursors[key] = cursor
	data, err := json.Marshal(s.cursors)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o700)
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}
