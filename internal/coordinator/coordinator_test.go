package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/agent"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const (
	storeOld = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-nixos-system-old-1"
	storeNew = "/nix/store/1123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2"
	drvNew   = "/nix/store/2123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2.drv"
)

type fakeRepo struct {
	sha      string
	flakeRef string
}

func (f fakeRepo) FetchAndResolve(_ context.Context, _ string) (string, string, error) {
	return f.sha, f.flakeRef, nil
}
func (f fakeRepo) ReadFileAt(_ context.Context, _, _ string) ([]byte, error) {
	return nil, nil
}

type fakeNix struct {
	evalOut      string
	dryRunDrvs   []string
	pushCalled   bool
	pushMu       sync.Mutex
	diff         *protocol.ClosureDiff
}

func (f *fakeNix) EvalToplevel(context.Context, string, string) (nix.EvalResult, error) {
	return nix.EvalResult{OutPath: f.evalOut, DrvPath: drvNew}, nil
}
func (f *fakeNix) DryRunBuild(context.Context, string, string) ([]string, error) {
	return f.dryRunDrvs, nil
}
func (f *fakeNix) Build(_ context.Context, _, _, _ string, onLine func(string)) (string, int, error) {
	if onLine != nil {
		onLine("building '/nix/store/2123456789abcdfghijklmnpqrsvwxyz-etc.drv'...")
	}
	return f.evalOut, 1, nil
}
func (f *fakeNix) Realize(context.Context, string, func(string)) error { return nil }
func (f *fakeNix) ClosureDiff(context.Context, string, string) (*protocol.ClosureDiff, error) {
	return f.diff, nil
}
func (f *fakeNix) PushCache(context.Context, []string, string) error {
	f.pushMu.Lock()
	f.pushCalled = true
	f.pushMu.Unlock()
	return nil
}

type testPlatform struct {
	mu          sync.Mutex
	name        string
	current     string
	state       *agent.StateStore
	nixRunner   nix.Runner
	finalizeHit bool
}

func (p *testPlatform) Name() string { return p.name }
func (p *testPlatform) CurrentSystem() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current, nil
}
func (p *testPlatform) Activate(_ context.Context, storePath string, _ bool, _ io.Writer) error {
	p.mu.Lock()
	p.current = storePath
	p.mu.Unlock()
	return nil
}
func (p *testPlatform) FinalizeBoot(context.Context, string, io.Writer) error {
	p.mu.Lock()
	p.finalizeHit = true
	p.mu.Unlock()
	return nil
}
func (p *testPlatform) Rollback(_ context.Context, prev string, _ io.Writer) error {
	p.mu.Lock()
	p.current = prev
	p.mu.Unlock()
	return nil
}
func (p *testPlatform) SpawnDetached(_ context.Context, unitName, _ string, args []string, _ string) (int, error) {
	if len(args) > 0 && args[0] == "activate-worker" {
		// Simulate detached systemd-run / launchd activator asynchronously.
		go func() {
			var buf bytes.Buffer
			_ = agent.RunActivate(context.Background(), p.state, p, p.nixRunner, "/bin/true", 10*time.Second, &buf)
		}()
	}
	return 0, nil
}
func (p *testPlatform) StopDetached(string, int) {}

func newTestAgent(t *testing.T, platformName, initialStore string, cacheCmd []string, runner *fakeNix) (*httptest.Server, *testPlatform) {
	t.Helper()
	stateDir := t.TempDir()
	persistDir := t.TempDir()
	plat := &testPlatform{
		name:      platformName,
		current:   initialStore,
		state:     agent.NewStateStore(stateDir, persistDir),
		nixRunner: runner,
	}
	cfg := &config.AgentConfig{
		Platform:       platformName,
		StateDir:       stateDir,
		PersistDir:     persistDir,
		ConfirmTimeout: protocol.Duration{Duration: 5 * time.Second},
		CachePushCmd:   cacheCmd,
		Auth:           config.AuthConfig{Mode: "token", Token: "agent-secret"},
	}
	srv, err := agent.NewServer(cfg, agent.ServerOptions{
		Platform:  plat,
		NixRunner: runner,
		SelfBin:   "/bin/true",
	})
	if err != nil {
		t.Fatalf("agent.NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, plat
}

func initTestGitRepo(t *testing.T) (repoPath string, sha string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "flake.nix"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "flake.nix")
	run("commit", "-m", "init")
	return dir, run("rev-parse", "HEAD")
}

func TestEndToEndDeploySkipAndOffload(t *testing.T) {
	repoPath, sha := initTestGitRepo(t)

	builderNix := &fakeNix{
		evalOut: storeNew,
		diff:    &protocol.ClosureDiff{Summary: "+0 -0 ~1 (app: 1.0 -> 2.0)"},
	}
	lightNix := &fakeNix{
		evalOut: storeNew,
		diff:    &protocol.ClosureDiff{Summary: "+0 -0 ~1 (app: 1.0 -> 2.0)"},
	}
	coordNix := &fakeNix{
		evalOut:    storeNew,
		dryRunDrvs: []string{"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-rustc-1.85.0.drv"},
	}

	builderTS, builderPlat := newTestAgent(t, "nixos", storeNew, []string{"attic", "push", "cache"}, builderNix)
	lightTS, lightPlat := newTestAgent(t, "nixos", storeOld, nil, lightNix)

	cfg := &config.CoordinatorConfig{
		RepoURL:       repoPath,
		DefaultBranch: "main",
		StateDir:      t.TempDir(),
		AgentToken:    "agent-secret",
		Auth:          config.AuthConfig{Mode: "none"},
		Nodes: map[string]config.NodeConfig{
			"builder": {
				Address:      builderTS.URL,
				System:       "x86_64-linux",
				Platform:     "nixos",
				Role:         "builder",
				ExtraSystems: []string{"aarch64-linux"},
			},
			"vps": {
				Address:         lightTS.URL,
				System:          "aarch64-linux",
				Platform:        "nixos",
				Role:            "light",
				BuilderFallback: "builder",
			},
		},
	}

	coordSrv, err := NewServer(cfg, ServerOptions{
		NixRunner:    coordNix,
		PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("coordinator.NewServer: %v", err)
	}
	_ = sha

	// Empty-body POST /deploy should be accepted and deploy all nodes.
	rec := httptest.NewRecorder()
	coordSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /deploy = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	var events []protocol.Event
	if err := protocol.ReadNDJSON(bytes.NewReader(rec.Body.Bytes()), func(ev protocol.Event) error {
		events = append(events, ev)
		return nil
	}); err != nil {
		t.Fatalf("ReadNDJSON: %v", err)
	}

	var (
		builderSkipped bool
		vpsConfirmed   bool
		doneOK         bool
	)
	for _, ev := range events {
		if ev.Node == "builder" && ev.Status == "skipped" {
			builderSkipped = true
		}
		if ev.Node == "vps" && ev.Phase == protocol.PhaseConfirm && ev.Status == "ok" {
			vpsConfirmed = true
		}
		if ev.Phase == protocol.PhaseDone && ev.Status == "ok" {
			doneOK = true
		}
	}

	if !builderSkipped {
		t.Fatalf("expected unchanged builder node to be skipped; events=%+v", events)
	}
	if !vpsConfirmed || !doneOK {
		t.Fatalf("expected vps confirmed and done=ok; events=%+v", events)
	}
	if !builderNix.pushCalled {
		t.Fatalf("expected offloaded build to synchronously push cache on builder")
	}
	if !lightPlat.finalizeHit {
		t.Fatalf("expected FinalizeBoot on vps after confirm")
	}
	if builderPlat.finalizeHit {
		t.Fatalf("unchanged builder should not have been activated")
	}

	// History should record the vps deploy.
	hRec := httptest.NewRecorder()
	coordSrv.Handler().ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/history", nil))
	var hist []protocol.HistoryEntry
	if err := json.Unmarshal(hRec.Body.Bytes(), &hist); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(hist) != 1 || hist[0].Node != "vps" || hist[0].Status != "ok" {
		t.Fatalf("unexpected history: %+v", hist)
	}
}
