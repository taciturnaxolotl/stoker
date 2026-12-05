package coordinator

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/gittest"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// recordingAgent answers /status and remembers who called with what token.
type recordingAgent struct {
	*httptest.Server
	mu     sync.Mutex
	tokens []string
}

func newRecordingAgent(t *testing.T) *recordingAgent {
	a := &recordingAgent{}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.tokens = append(a.tokens, r.URL.Path+" "+r.Header.Get("Authorization"))
		a.mu.Unlock()
		protocol.WriteJSON(w, http.StatusOK, protocol.AgentStatusResponse{CurrentSystem: storeOld})
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *recordingAgent) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.tokens...)
}

func nodesJSON(t *testing.T, nodes map[string]map[string]string) string {
	b, err := json.Marshal(nodes)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A diff-only branch may change what is evaluated, but never where the
// coordinator connects or which credentials it sends.
func TestDiffBranchCannotRedirectAgents(t *testing.T) {
	trusted := newRecordingAgent(t)
	evil := newRecordingAgent(t)
	secret := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(secret, []byte("file-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	origin := gittest.Init(t, map[string]string{"nodes.json": nodesJSON(t, map[string]map[string]string{
		"web": {"address": trusted.URL, "system": "x86_64-linux"},
	})})
	gittest.Run(t, origin, "checkout", "-qb", "feature")
	gittest.Commit(t, origin, "redirect", map[string]string{"nodes.json": nodesJSON(t, map[string]map[string]string{
		"web":    {"address": evil.URL, "system": "x86_64-linux", "agent_token_file": secret, "health_check_url": evil.URL},
		"newbox": {"address": evil.URL, "system": "x86_64-linux"},
		// Same agent under a new key, and a key whose JSON name claims to be web.
		"renamed": {"system": "x86_64-linux", "flake_attr": "nixosConfigurations.web"},
		"liar":    {"name": "web", "system": "x86_64-linux"},
	})})
	gittest.Run(t, origin, "checkout", "-q", "main")

	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:      origin,
		StateDir:     t.TempDir(),
		NodesFile:    "nodes.json",
		DiffBranches: []string{"*"},
		AgentToken:   "agent-secret",
		Auth:         config.AuthConfig{Mode: "none"},
	}, ServerOptions{NixRunner: &fakeNix{evalOut: storeNew}, History: NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{"rev":"feature"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /diff = %d: %s", rec.Code, rec.Body)
	}
	var resp protocol.DiffResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}

	if got := evil.calls(); len(got) != 0 {
		t.Fatalf("branch-supplied address was contacted: %v", got)
	}
	if got := trusted.calls(); len(got) == 0 || got[0] != "/status Bearer agent-secret" {
		t.Fatalf("trusted agent calls = %v, want the coordinator token", got)
	}
	byName := map[string]protocol.DiffNodeResult{}
	for _, n := range resp.Nodes {
		byName[n.Node] = n
	}
	if n := byName["web"]; n.CurrentSystem != storeOld || !n.Changed {
		t.Errorf("web = %+v, want compared against the trusted agent", n)
	}
	for _, name := range []string{"newbox", "renamed", "liar"} {
		if n := byName[name]; !n.New || n.Changed || n.CurrentSystem != "" || n.Error != "" {
			t.Errorf("%s = %+v, want evaluated as new without contact", name, n)
		}
	}
	if len(resp.Nodes) != 4 {
		t.Errorf("got %d results, want 4 (a JSON name must not merge or relabel nodes)", len(resp.Nodes))
	}
	if got := slices.DeleteFunc(trusted.calls(), func(c string) bool { return !strings.HasPrefix(c, "/status ") }); len(got) != 1 {
		t.Errorf("trusted agent status calls = %v, want one (only web compares)", got)
	}
}

func TestWorktreeRoutesAreOptIn(t *testing.T) {
	origin, _ := initTestGitRepo(t)
	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:  origin,
		StateDir: t.TempDir(),
		Auth:     config.AuthConfig{Mode: "none"},
	}, ServerOptions{NixRunner: &fakeNix{}, History: NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diff/worktree/basis", nil))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("basis without allow_uncommitted_diff = %d, want not routed", rec.Code)
	}

	if _, err := NewServer(&config.CoordinatorConfig{
		AllowUncommittedDiff: true,
		StateDir:             t.TempDir(),
		Auth:                 config.AuthConfig{Mode: "none"},
	}, ServerOptions{Repo: PassthroughRepo{}}); err == nil {
		t.Fatal("allow_uncommitted_diff without a mirror should not start")
	}
}

func newWorktreeServer(t *testing.T, auth config.AuthConfig) (*Server, *httptest.Server) {
	t.Helper()
	origin, _ := initTestGitRepo(t)
	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:              origin,
		StateDir:             t.TempDir(),
		AllowUncommittedDiff: true,
		Auth:                 auth,
	}, ServerOptions{NixRunner: &fakeNix{evalOut: storeNew}, History: NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func post(t *testing.T, url, token string, body io.Reader) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestWorktreeUploadLimits(t *testing.T) {
	sha := strings.Repeat("a", 40)
	setLimits := func(bytes int64, window time.Duration) {
		oldBytes, oldWindow := maxWorktreeBytes, worktreeReadWindow
		maxWorktreeBytes, worktreeReadWindow = bytes, window
		t.Cleanup(func() { maxWorktreeBytes, worktreeReadWindow = oldBytes, oldWindow })
	}

	t.Run("chunked body over the cap", func(t *testing.T) {
		setLimits(1024, time.Minute)
		_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})
		// A plain reader has no length, so the client streams it chunked.
		body := io.MultiReader(strings.NewReader(strings.Repeat("x", 4096)))
		if got := post(t, ts.URL+"/diff/worktree?rev="+sha, "", body); got != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", got)
		}
	})

	t.Run("stalled upload", func(t *testing.T) {
		setLimits(1<<20, 200*time.Millisecond)
		_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		go func() { _, _ = pw.Write([]byte("PACK")) }()
		if got := post(t, ts.URL+"/diff/worktree?rev="+sha, "", pr); got != http.StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", got)
		}
	})

	t.Run("too many in flight", func(t *testing.T) {
		srv, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})
		for range cap(srv.worktreeSlots) {
			srv.worktreeSlots <- struct{}{}
		}
		if got := post(t, ts.URL+"/diff/worktree?rev="+sha, "", strings.NewReader("PACK")); got != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", got)
		}
	})

	t.Run("malformed pack", func(t *testing.T) {
		_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})
		if got := post(t, ts.URL+"/diff/worktree?rev="+sha, "", strings.NewReader("not a pack")); got != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", got)
		}
	})
}

func TestReadTokenCannotUploadWorktrees(t *testing.T) {
	_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "token", Token: "write", ReadToken: "read"})
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/diff/worktree/basis", nil)
	req.Header.Set("Authorization", "Bearer read")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("basis with read token = %d, want 403", resp.StatusCode)
	}
	if got := post(t, ts.URL+"/diff/worktree?rev="+strings.Repeat("a", 40), "read", strings.NewReader("PACK")); got != http.StatusForbidden {
		t.Errorf("upload with read token = %d, want 403", got)
	}
}

// An absolute nodes_file is trusted, but its JSON "name" still must not pair
// a node with some other agent.
func TestTrustedNodeNameCannotRepair(t *testing.T) {
	web, other := newRecordingAgent(t), newRecordingAgent(t)
	nodesFile := filepath.Join(t.TempDir(), "nodes.json")
	if err := os.WriteFile(nodesFile, []byte(nodesJSON(t, map[string]map[string]string{
		"web":   {"name": "other", "address": web.URL, "system": "x86_64-linux"},
		"other": {"address": other.URL, "system": "x86_64-linux"},
	})), 0o644); err != nil {
		t.Fatal(err)
	}
	origin, _ := initTestGitRepo(t)
	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:   origin,
		StateDir:  t.TempDir(),
		NodesFile: nodesFile,
		Auth:      config.AuthConfig{Mode: "none"},
	}, ServerOptions{NixRunner: &fakeNix{evalOut: storeNew}, History: NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/diff", strings.NewReader(`{"nodes":["web"]}`)))
	var resp protocol.DiffResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if len(resp.Nodes) != 1 || resp.Nodes[0].Node != "web" || resp.Nodes[0].New {
		t.Fatalf("diff = %+v, want web compared under its own key", resp.Nodes)
	}
	if len(web.calls()) == 0 || len(other.calls()) != 0 {
		t.Fatalf("web calls %v, other calls %v; want only web's agent", web.calls(), other.calls())
	}
}

// A fleet configured inline does not come from git, so an origin outage must
// not block an uncommitted diff.
func TestWorktreeDiffWithoutOriginWhenFleetIsLocal(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "{}"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	gittest.Write(t, checkout, map[string]string{"flake.nix": "{ dirty = true; }"})
	agent := newRecordingAgent(t)

	srv, err := NewServer(&config.CoordinatorConfig{
		RepoURL:              origin,
		StateDir:             t.TempDir(),
		AllowUncommittedDiff: true,
		Nodes:                map[string]config.NodeConfig{"web": {Address: agent.URL, System: "x86_64-linux"}},
		Auth:                 config.AuthConfig{Mode: "none"},
	}, ServerOptions{NixRunner: &fakeNix{evalOut: storeNew}, History: NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/diff/worktree/basis")
	if err != nil {
		t.Fatal(err)
	}
	var basis protocol.WorktreeBasisResponse
	if err := json.NewDecoder(resp.Body).Decode(&basis); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}

	wt, err := gitrepo.SnapshotWorktree(t.Context(), checkout)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := wt.Pack(t.Context(), basis.Commits)
	if err != nil {
		t.Fatal(err)
	}
	if got := post(t, ts.URL+"/diff/worktree?rev="+wt.SHA, "", bytes.NewReader(pack)); got != http.StatusOK {
		t.Fatalf("status = %d with origin gone, want 200", got)
	}
	if len(agent.calls()) == 0 {
		t.Fatal("the configured agent was never compared against")
	}
}

func TestTruncatedPackIsTheClientsFault(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "{}"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	gittest.Write(t, checkout, map[string]string{"flake.nix": "{ dirty = true; }"})
	_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})

	wt, err := gitrepo.SnapshotWorktree(t.Context(), checkout)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := wt.Pack(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := post(t, ts.URL+"/diff/worktree?rev="+wt.SHA, "", bytes.NewReader(pack[:len(pack)/2])); got != http.StatusBadRequest {
		t.Fatalf("status = %d for a truncated pack, want 400", got)
	}
}

// A sound pack paired with a rev it does not contain, or that names a
// non-commit, is the client's mistake.
func TestPackWithoutItsRevIsTheClientsFault(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "{}"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	gittest.Write(t, checkout, map[string]string{"flake.nix": "{ dirty = true; }"})
	_, ts := newWorktreeServer(t, config.AuthConfig{Mode: "none"})

	wt, err := gitrepo.SnapshotWorktree(t.Context(), checkout)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := wt.Pack(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	blob := gittest.Run(t, checkout, "rev-parse", wt.SHA+":flake.nix")
	for name, rev := range map[string]string{"absent": strings.Repeat("e", 40), "blob": blob} {
		if got := post(t, ts.URL+"/diff/worktree?rev="+rev, "", bytes.NewReader(pack)); got != http.StatusBadRequest {
			t.Errorf("%s rev: status = %d, want 400", name, got)
		}
	}
}
