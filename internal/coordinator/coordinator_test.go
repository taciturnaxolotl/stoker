package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/agent"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gittest"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const (
	storeOld = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-nixos-system-old-1"
	storeNew = "/nix/store/1123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2"
	drvNew   = "/nix/store/2123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2.drv"
)

type fakeNix struct {
	evalOut    string
	dryRunDrvs []string
	pushCalled bool
	pushMu     sync.Mutex
	diff       *protocol.ClosureDiff
}

func (f *fakeNix) EvalToplevel(context.Context, string, string) (nix.EvalResult, error) {
	return nix.EvalResult{OutPath: f.evalOut, DrvPath: drvNew}, nil
}
func (f *fakeNix) DryRunBuild(context.Context, string, string) ([]string, error) {
	return f.dryRunDrvs, nil
}
func (f *fakeNix) Build(_ context.Context, _, _, _ string, onLine func(nix.BuildProgress)) (string, int, error) {
	if onLine != nil {
		onLine(nix.BuildProgress{Line: "building '/nix/store/2123456789abcdfghijklmnpqrsvwxyz-etc.drv'..."})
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
	dir := gittest.Init(t, map[string]string{"flake.nix": "{}"})
	return dir, gittest.Run(t, dir, "rev-parse", "HEAD")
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

	var changed []string
	for _, ev := range events {
		if ev.Status == protocol.StatusChanged {
			changed = append(changed, ev.Node)
		}
	}
	if !slices.Equal(changed, []string{"vps"}) {
		t.Fatalf("only vps should be announced as changed, got %v", changed)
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

	// The next deploy says which commit it replaces.
	var prev []string
	coordSrv.Deploy(t.Context(), protocol.DeployRequest{Nodes: []string{"vps"}, Force: true}, "test", func(ev protocol.Event) {
		if ev.Phase == protocol.PhaseRoute {
			prev = append(prev, ev.PrevRev)
		}
	})
	if !slices.Equal(prev, []string{sha}) {
		t.Fatalf("previous commit = %v, want %s", prev, sha)
	}
}

func TestUnreachableAgentIsOfflineNotFailed(t *testing.T) {
	repoPath, _ := initTestGitRepo(t)

	liveNix := &fakeNix{evalOut: storeNew}
	liveTS, livePlat := newTestAgent(t, "nixos", storeOld, nil, liveNix)

	// A server that existed and is gone: dials are refused, like a rebooting box.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	cfg := &config.CoordinatorConfig{
		RepoURL:       repoPath,
		DefaultBranch: "main",
		StateDir:      t.TempDir(),
		AgentToken:    "agent-secret",
		Auth:          config.AuthConfig{Mode: "none"},
		Nodes: map[string]config.NodeConfig{
			"live": {Address: liveTS.URL, System: "x86_64-linux", Platform: "nixos"},
			"down": {Address: deadURL, System: "x86_64-linux", Platform: "nixos"},
		},
	}
	coordSrv, err := NewServer(cfg, ServerOptions{
		NixRunner:    &fakeNix{evalOut: storeNew},
		PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("coordinator.NewServer: %v", err)
	}

	rec := httptest.NewRecorder()
	coordSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/deploy", nil))
	var events []protocol.Event
	if err := protocol.ReadNDJSON(bytes.NewReader(rec.Body.Bytes()), func(ev protocol.Event) error {
		events = append(events, ev)
		return nil
	}); err != nil {
		t.Fatalf("ReadNDJSON: %v", err)
	}

	var downOffline, doneOK bool
	for _, ev := range events {
		if ev.Node == "down" && ev.Status == "offline" {
			downOffline = true
		}
		if ev.Node == "down" && ev.Status == "failed" {
			t.Fatalf("unreachable node reported failed: %+v", ev)
		}
		if ev.Phase == protocol.PhaseDone && ev.Status == "ok" {
			doneOK = true
		}
	}
	if !downOffline || !doneOK {
		t.Fatalf("expected down=offline and done=ok; events=%+v", events)
	}
	if !livePlat.finalizeHit {
		t.Fatalf("live node should still deploy when another node is offline")
	}
}

func TestDirectDeployWithoutCoordinator(t *testing.T) {
	repoPath, sha := initTestGitRepo(t)

	sameTS, samePlat := newTestAgent(t, "nixos", storeNew, nil, &fakeNix{evalOut: storeNew})
	changedNix := &fakeNix{evalOut: storeNew}
	changedTS, changedPlat := newTestAgent(t, "nixos", storeOld, []string{"attic", "push", "cache"}, changedNix)

	cfg := &config.CoordinatorConfig{
		RepoURL:               repoPath,
		StateDir:              t.TempDir(),
		AgentToken:            "agent-secret",
		PushCacheOnLocalBuild: true,
		Auth:                  config.AuthConfig{Mode: "none"},
		Nodes: map[string]config.NodeConfig{
			"same":    {Address: sameTS.URL, System: "x86_64-linux", Platform: "nixos"},
			"changed": {Address: changedTS.URL, System: "x86_64-linux", Platform: "nixos"},
		},
	}
	// nix.NoEval panics on anything but evaluation, so the caller never builds.
	srv, err := NewServer(cfg, ServerOptions{
		Repo:         PassthroughRepo{},
		NixRunner:    nix.NoEval{},
		History:      NewHistoryStore("", 0),
		PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var events []protocol.Event
	var mu sync.Mutex
	srv.Deploy(t.Context(), protocol.DeployRequest{Rev: sha}, "test", func(ev protocol.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	var sameSkipped, changedConfirmed, doneOK bool
	for _, ev := range events {
		switch {
		case ev.Node == "same" && ev.Status == "skipped" && ev.Phase == protocol.PhaseBuild:
			sameSkipped = true
		case ev.Node == "changed" && ev.Phase == protocol.PhaseConfirm && ev.Status == "ok":
			changedConfirmed = true
		case ev.Phase == protocol.PhaseDone && ev.Status == "ok":
			doneOK = true
		}
	}
	if !sameSkipped || !changedConfirmed || !doneOK {
		t.Fatalf("want same=skipped, changed=confirmed, done=ok; events=%+v", events)
	}
	if samePlat.finalizeHit {
		t.Fatalf("unchanged node must not be activated")
	}
	if !changedPlat.finalizeHit {
		t.Fatalf("changed node should be activated and finalized")
	}

	// Without --rev there is nothing to hand the agents.
	var noRev []protocol.Event
	srv.Deploy(t.Context(), protocol.DeployRequest{}, "test", func(ev protocol.Event) { noRev = append(noRev, ev) })
	if last := noRev[len(noRev)-1]; last.Phase != protocol.PhaseDone || last.Status != "failed" {
		t.Fatalf("direct deploy without rev should fail; got %+v", last)
	}
}

func TestDirectDeployOffloadsLightNodes(t *testing.T) {
	repoPath, sha := initTestGitRepo(t)

	builderNix := &fakeNix{evalOut: storeNew}
	builderTS, builderPlat := newTestAgent(t, "nixos", storeNew, []string{"attic", "push", "cache"}, builderNix)
	lightTS, lightPlat := newTestAgent(t, "nixos", storeOld, nil, &fakeNix{evalOut: storeNew})

	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:    repoPath,
		StateDir:   t.TempDir(),
		AgentToken: "agent-secret",
		Auth:       config.AuthConfig{Mode: "none"},
		Nodes: map[string]config.NodeConfig{
			"builder": {Address: builderTS.URL, System: "x86_64-linux", Platform: "nixos", Role: "builder", ExtraSystems: []string{"aarch64-linux"}},
			"vps":     {Address: lightTS.URL, System: "aarch64-linux", Platform: "nixos", Role: "light", BuilderFallback: "builder"},
		},
	}, ServerOptions{Repo: PassthroughRepo{}, NixRunner: nix.NoEval{}, History: NewHistoryStore("", 0), PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	var events []protocol.Event
	var mu sync.Mutex
	srv.Deploy(t.Context(), protocol.DeployRequest{Rev: sha, Nodes: []string{"vps"}}, "test", func(ev protocol.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	if last := events[len(events)-1]; last.Phase != protocol.PhaseDone || last.Status != "ok" {
		t.Fatalf("want done=ok; events=%+v", events)
	}
	if !builderNix.pushCalled || !lightPlat.finalizeHit || builderPlat.finalizeHit {
		t.Fatalf("want build+push on builder and activation on vps only; push=%v vps=%v builder=%v",
			builderNix.pushCalled, lightPlat.finalizeHit, builderPlat.finalizeHit)
	}
}

func TestActiveNodeRunFailFastAndReplace(t *testing.T) {
	srv, err := NewServer(&config.CoordinatorConfig{
		StateDir: t.TempDir(),
		Auth:     config.AuthConfig{Mode: "none"},
	}, ServerOptions{})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx1, release1, err := srv.startNodeRun(context.Background(), "web", protocol.ActiveDeploy{
		DeployID:  "d1",
		Phase:     protocol.PhaseBuild,
		Rev:       "aaaa1111",
		StartedAt: time.Now().UTC(),
	}, false)
	if err != nil {
		t.Fatalf("first startNodeRun: %v", err)
	}

	if active := srv.activeDeployFor("web"); active == nil || active.DeployID != "d1" || active.Phase != protocol.PhaseBuild {
		t.Fatalf("unexpected active deploy: %+v", active)
	}

	// Second deploy without cancelExisting must fail fast.
	if _, _, err := srv.startNodeRun(context.Background(), "web", protocol.ActiveDeploy{DeployID: "d2", Phase: protocol.PhaseEval}, false); err == nil {
		t.Fatalf("expected fail-fast error when deploy already in progress")
	}

	// Second deploy with cancelExisting cancels d1 and takes over once d1 releases.
	go func() {
		<-ctx1.Done()
		release1()
	}()
	ctx2, release2, err := srv.startNodeRun(context.Background(), "web", protocol.ActiveDeploy{
		DeployID:  "d2",
		Phase:     protocol.PhaseEval,
		Rev:       "bbbb2222",
		StartedAt: time.Now().UTC(),
	}, true)
	if err != nil {
		t.Fatalf("replace startNodeRun: %v", err)
	}
	defer release2()
	if ctx1.Err() == nil {
		t.Fatalf("expected d1 context to be canceled")
	}
	if ctx2.Err() != nil {
		t.Fatalf("expected d2 context to be active")
	}

	// Once d2 enters PhaseActivate, --replace must refuse to cancel mid-activation.
	srv.setNodePhase("web", "d2", protocol.PhaseActivate)
	if _, _, err := srv.startNodeRun(context.Background(), "web", protocol.ActiveDeploy{DeployID: "d3", Phase: protocol.PhaseEval}, true); err == nil {
		t.Fatalf("expected error refusing to cancel mid-activation deploy")
	}
}
