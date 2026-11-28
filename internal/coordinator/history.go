package coordinator

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// HistoryStore keeps a bounded ring buffer of deploy entries in history.jsonl.
type HistoryStore struct {
	mu    sync.Mutex
	path  string
	limit int
}

func NewHistoryStore(path string, limit int) *HistoryStore {
	if limit <= 0 {
		limit = 50
	}
	return &HistoryStore{path: path, limit: limit}
}

func (h *HistoryStore) Append(entry protocol.HistoryEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	entries, err := h.readLocked()
	if err != nil {
		return err
	}
	entries = append(entries, entry)
	if len(entries) > h.limit {
		entries = entries[len(entries)-h.limit:]
	}
	return h.writeLocked(entries)
}

func (h *HistoryStore) List(limit int, nodeFilter string) ([]protocol.HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	entries, err := h.readLocked()
	if err != nil {
		return nil, err
	}
	if nodeFilter != "" {
		filtered := make([]protocol.HistoryEntry, 0, len(entries))
		for _, e := range entries {
			if e.Node == nodeFilter {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	if entries == nil {
		entries = make([]protocol.HistoryEntry, 0)
	}
	return entries, nil
}

func (h *HistoryStore) LatestByNode() map[string]protocol.HistoryEntry {
	h.mu.Lock()
	defer h.mu.Unlock()

	entries, err := h.readLocked()
	if err != nil {
		return nil
	}
	latest := make(map[string]protocol.HistoryEntry)
	for _, e := range entries {
		latest[e.Node] = e
	}
	return latest
}

func (h *HistoryStore) readLocked() ([]protocol.HistoryEntry, error) {
	f, err := os.Open(h.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var entries []protocol.HistoryEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e protocol.HistoryEntry
		if err := json.Unmarshal(line, &e); err == nil {
			entries = append(entries, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func (h *HistoryStore) writeLocked(entries []protocol.HistoryEntry) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(h.path), ".history-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	enc := json.NewEncoder(tmp)
	enc.SetEscapeHTML(false)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, h.path)
}
