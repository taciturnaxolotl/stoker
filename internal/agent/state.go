package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

var deployIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateDeployID ensures deploy IDs are safe for file paths and systemd unit names.
func ValidateDeployID(id string) error {
	if !deployIDPattern.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid deploy_id %q", id)
	}
	return nil
}

// ValidateConfirmable checks that pending is in awaiting_confirm for deployID.
func ValidateConfirmable(p *protocol.PendingState, deployID string) error {
	if p == nil {
		return errors.New("no pending activation")
	}
	if p.DeployID != deployID {
		return fmt.Errorf("deploy_id mismatch: active=%q requested=%q", p.DeployID, deployID)
	}
	if p.Status != protocol.ActivationAwaitingConfirm {
		return fmt.Errorf("activation %s is %s, not awaiting_confirm", deployID, p.Status)
	}
	return nil
}

// LastResult records the outcome of the most recent activation on this host.
type LastResult struct {
	DeployID     string                    `json:"deploy_id"`
	Status       protocol.ActivationStatus `json:"status"`
	PreviousPath string                    `json:"previous_path,omitempty"`
	TargetPath   string                    `json:"target_path,omitempty"`
	DrvPath      string                    `json:"drv_path,omitempty"`
	Rev          string                    `json:"rev,omitempty"`
	Error        string                    `json:"error,omitempty"`
	FinishedAt   time.Time                 `json:"finished_at"`
	Diff         *protocol.ClosureDiff     `json:"diff,omitempty"`
}

// StateStore manages atomic JSON files synchronized across processes via flock.
type StateStore struct {
	stateDir   string
	persistDir string
}

func NewStateStore(stateDir, persistDir string) *StateStore {
	return &StateStore{stateDir: stateDir, persistDir: persistDir}
}

func (s *StateStore) EnsureDirs() error {
	if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
		return fmt.Errorf("mkdir state_dir %s: %w", s.stateDir, err)
	}
	if err := os.MkdirAll(s.persistDir, 0o755); err != nil {
		return fmt.Errorf("mkdir persist_dir %s: %w", s.persistDir, err)
	}
	return nil
}

func (s *StateStore) PendingPath() string { return filepath.Join(s.stateDir, "pending.json") }
func (s *StateStore) LockPath() string    { return filepath.Join(s.stateDir, "deploy.lock") }
func (s *StateStore) LastPath() string    { return filepath.Join(s.persistDir, "last-result.json") }

func (s *StateStore) QueuedPushPath() string {
	return filepath.Join(s.persistDir, "queued-push.json")
}

func (s *StateStore) LogPath(deployID string) string {
	return filepath.Join(s.stateDir, fmt.Sprintf("activate-%s.log", deployID))
}

// WithLock acquires a blocking cross-process exclusive flock around fn.
func (s *StateStore) WithLock(fn func() error) error {
	if err := os.MkdirAll(s.stateDir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.LockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("flock %s: %w", s.LockPath(), err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// UpdatePending atomically reads pending.json for deployID, applies fn, and writes back if fn returns true.
func (s *StateStore) UpdatePending(deployID string, fn func(*protocol.PendingState) (bool, error)) (*protocol.PendingState, error) {
	var out *protocol.PendingState
	err := s.WithLock(func() error {
		cur, err := s.ReadPending()
		if err != nil || cur == nil || cur.DeployID != deployID {
			return err
		}
		save, err := fn(cur)
		if err != nil {
			return err
		}
		if save {
			if err := s.WritePending(cur); err != nil {
				return err
			}
		}
		out = cur
		return nil
	})
	return out, err
}

func (s *StateStore) ReadPending() (*protocol.PendingState, error) {
	return readJSONFile[protocol.PendingState](s.PendingPath())
}

func (s *StateStore) WritePending(p *protocol.PendingState) error {
	return writeJSONAtomic(s.PendingPath(), p)
}

func (s *StateStore) RemovePending() error {
	err := os.Remove(s.PendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *StateStore) ReadLastResult() (*LastResult, error) {
	return readJSONFile[LastResult](s.LastPath())
}

func (s *StateStore) WriteLastResult(r *LastResult) error {
	return writeJSONAtomic(s.LastPath(), r)
}

// FinishPending records a terminal LastResult and removes pending.json.
func (s *StateStore) FinishPending(p *protocol.PendingState, status protocol.ActivationStatus, errMsg string) error {
	if err := s.WriteLastResult(&LastResult{
		DeployID:     p.DeployID,
		Status:       status,
		PreviousPath: p.PreviousPath,
		TargetPath:   p.TargetPath,
		DrvPath:      p.DrvPath,
		Rev:          p.Rev,
		Error:        errMsg,
		FinishedAt:   time.Now().UTC(),
		Diff:         p.Diff,
	}); err != nil {
		return err
	}
	return s.RemovePending()
}

// ReadLogTail returns up to the last maxBytes of the activation log file.
func (s *StateStore) ReadLogTail(logPath string, maxBytes int64) string {
	if logPath == "" {
		return ""
	}
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	if size > maxBytes {
		_, _ = f.Seek(size-maxBytes, 0)
	}
	buf := make([]byte, min(size, maxBytes))
	n, _ := f.Read(buf)
	return string(buf[:n])
}

func readJSONFile[T any](path string) (*T, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return &v, nil
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return protocol.WriteFileAtomic(path, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}
