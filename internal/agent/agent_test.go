package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const (
	testPrevStore   = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-nixos-system-old-1"
	testTargetStore = "/nix/store/1123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2"
	testDrvStore    = "/nix/store/2123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2.drv"
)

type fakePlatform struct {
	mu             sync.Mutex
	name           string
	current        string
	activateErr    error
	finalizeCalled bool
	rollbackCalled bool
	rollbackTo     string
	stoppedUnits   []string
	onSpawn        func(unitName string, args []string)
}

func (f *fakePlatform) Name() string { return f.name }
func (f *fakePlatform) CurrentSystem() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}
func (f *fakePlatform) Activate(_ context.Context, storePath string, _ bool, _ io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activateErr != nil {
		return f.activateErr
	}
	f.current = storePath
	return nil
}
func (f *fakePlatform) FinalizeBoot(_ context.Context, _ string, _ io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finalizeCalled = true
	return nil
}
func (f *fakePlatform) Rollback(_ context.Context, previousPath string, _ io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollbackCalled = true
	f.rollbackTo = previousPath
	f.current = previousPath
	return nil
}
func (f *fakePlatform) SpawnDetached(_ context.Context, unitName, _ string, args []string, _ string) (int, error) {
	if f.onSpawn != nil {
		f.onSpawn(unitName, args)
	}
	return 0, nil
}
func (f *fakePlatform) StopDetached(unitName string, _ int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stoppedUnits = append(f.stoppedUnits, unitName)
}

type fakeNixRunner struct {
	realizeErr error
	push       func(context.Context, string) error
	diff       *protocol.ClosureDiff
}

func (f *fakeNixRunner) EvalToplevel(context.Context, string, string) (nix.EvalResult, error) {
	return nix.EvalResult{OutPath: testTargetStore, DrvPath: testDrvStore}, nil
}
func (f *fakeNixRunner) DryRunBuild(context.Context, string, string) ([]string, error) {
	return nil, nil
}
func (f *fakeNixRunner) Build(context.Context, string, string, string, func(nix.BuildProgress)) (string, int, error) {
	return testTargetStore, 1, nil
}
func (f *fakeNixRunner) Realize(context.Context, string, func(string)) error {
	return f.realizeErr
}
func (f *fakeNixRunner) ClosureDiff(context.Context, string, string) (*protocol.ClosureDiff, error) {
	return f.diff, nil
}
func (f *fakeNixRunner) PushCache(ctx context.Context, _ []string, storePath string) error {
	return f.push(ctx, storePath)
}

func TestActivateAndConfirmFlow(t *testing.T) {
	stateDir := t.TempDir()
	persistDir := t.TempDir()

	plat := &fakePlatform{name: "nixos", current: testPrevStore}
	runner := &fakeNixRunner{
		diff: &protocol.ClosureDiff{Summary: "+0 -0 ~1 (foo: 1 -> 2)"},
	}

	cfg := &config.AgentConfig{
		Platform:       "nixos",
		StateDir:       stateDir,
		PersistDir:     persistDir,
		ConfirmTimeout: protocol.Duration{Duration: 5 * time.Second},
		Auth:           config.AuthConfig{Mode: "none"},
	}

	srv, err := NewServer(cfg, ServerOptions{
		Platform:  plat,
		NixRunner: runner,
		SelfBin:   "/bin/true",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Reject path traversal in deploy_id.
	badBody, _ := json.Marshal(protocol.ActivateRequest{
		DeployID:   "../escape",
		TargetPath: testTargetStore,
	})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/activate", bytes.NewReader(badBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal deploy_id, got %d", rec.Code)
	}

	// Start activation.
	body, _ := json.Marshal(protocol.ActivateRequest{
		DeployID:   "dep-1",
		TargetPath: testTargetStore,
		DrvPath:    testDrvStore,
		Rev:        "deadbeef",
	})
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/activate", bytes.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /activate = %d (%s), want 202", rec.Code, rec.Body.String())
	}

	// Confirming before activation finishes must be rejected with 409.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/confirm/dep-1", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("early confirm = %d, want 409", rec.Code)
	}

	// Run detached activator in-process.
	var logBuf bytes.Buffer
	if err := RunActivate(context.Background(), srv.state, plat, runner, "/bin/true", 10*time.Second, &logBuf); err != nil {
		t.Fatalf("RunActivate: %v", err)
	}

	// Concurrent second activate must return 409.
	body2, _ := json.Marshal(protocol.ActivateRequest{DeployID: "dep-2", TargetPath: testTargetStore})
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/activate", bytes.NewReader(body2)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("concurrent activate = %d, want 409", rec.Code)
	}

	// Confirm now succeeds and triggers FinalizeBoot on two-stage NixOS.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/confirm/dep-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /confirm/dep-1 = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if !plat.finalizeCalled {
		t.Fatalf("expected FinalizeBoot to be called on two-stage NixOS")
	}

	// Status should now show unlocked and last_rev == deadbeef.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var st protocol.AgentStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.Locked || st.LastRev != "deadbeef" || st.CurrentSystem != testTargetStore {
		t.Fatalf("unexpected final status: %+v", st)
	}
}

func TestWatchdogTriggersRollbackOnExpiry(t *testing.T) {
	state := NewStateStore(t.TempDir(), t.TempDir())
	if err := state.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	plat := &fakePlatform{name: "darwin", current: testTargetStore}

	pending := &protocol.PendingState{
		DeployID:        "dep-expire",
		PreviousPath:    testPrevStore,
		TargetPath:      testTargetStore,
		Platform:        "darwin",
		Status:          protocol.ActivationAwaitingConfirm,
		ConfirmDeadline: time.Now().UTC().Add(50 * time.Millisecond),
		ActivatorUnit:   "stoker-activate-dep-expire",
	}
	if err := state.WritePending(pending); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := RunWatchdog(ctx, state, plat, "dep-expire", 20*time.Millisecond, &logBuf)
	if err == nil {
		t.Fatalf("expected watchdog to return expiry error")
	}
	if !plat.rollbackCalled || plat.rollbackTo != testPrevStore {
		t.Fatalf("expected rollback to %s, got called=%v to=%s", testPrevStore, plat.rollbackCalled, plat.rollbackTo)
	}
	if p, _ := state.ReadPending(); p != nil {
		t.Fatalf("expected pending.json removed after rollback, got %+v", p)
	}
	last, _ := state.ReadLastResult()
	if last == nil || last.Status != protocol.ActivationRolledBack {
		t.Fatalf("expected last-result rolled_back, got %+v", last)
	}
}
