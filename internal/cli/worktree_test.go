package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/coordinator"
	"tangled.org/dunkirk.sh/stoker/internal/gittest"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
)

// recordingNix captures the flake refs the coordinator evaluates.
type recordingNix struct {
	nix.NoEval
	mu   sync.Mutex
	refs []string
}

func (r *recordingNix) EvalToplevel(_ context.Context, flakeRef, _ string) (nix.EvalResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs = append(r.refs, flakeRef)
	return nix.EvalResult{OutPath: "/nix/store/1123456789abcdfghijklmnpqrsvwxyz-nixos-system-new-2"}, nil
}

func TestDiffWorktreeEndToEnd(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "{}", "nodes.json": "{}"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	// The node exists only in the uncommitted tree, so seeing it proves the
	// coordinator read the upload rather than main.
	gittest.Write(t, checkout, map[string]string{"nodes.json": `{"web": {"address": "127.0.0.1:1", "system": "x86_64-linux"}}`})
	t.Chdir(checkout)

	stateDir := t.TempDir()
	runner := &recordingNix{}
	srv, err := coordinator.NewServer(&config.CoordinatorConfig{
		RepoURL:              origin,
		StateDir:             stateDir,
		NodesFile:            "nodes.json",
		AllowUncommittedDiff: true,
		Auth:                 config.AuthConfig{Mode: "none"},
	}, coordinator.ServerOptions{NixRunner: runner, History: coordinator.NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	wt, err := snapshotHere(context.Background(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	client := NewCoordinatorClient(ts.URL, "")
	if _, err := client.WorktreeBasis(context.Background()); err != nil {
		t.Fatal(err)
	}
	// main moves after the coordinator last fetched; the upload must see it.
	gittest.Commit(t, origin, "fleet grows", map[string]string{"nodes.json": `{"web": {"address": "127.0.0.1:1", "system": "x86_64-linux"}}`})
	resp, err := diffWorktree(context.Background(), client, wt, nil)
	if err != nil {
		t.Fatalf("diffWorktree: %v", err)
	}
	if len(resp.Nodes) != 1 || resp.Nodes[0].Node != "web" || resp.Nodes[0].New {
		t.Fatalf("diff = %+v, want web found in the freshly fetched fleet", resp.Nodes)
	}
	if len(runner.refs) != 1 || !strings.Contains(runner.refs[0], "-scratch/") || !strings.HasSuffix(runner.refs[0], "?rev="+resp.Rev) {
		t.Fatalf("evaluated %v, want the uploaded rev %s in a scratch repo", runner.refs, resp.Rev)
	}
	if left, _ := os.ReadDir(filepath.Join(stateDir, "repo-scratch")); len(left) != 0 {
		t.Fatalf("upload outlived its request: %d scratch dir(s)", len(left))
	}
}

func TestDiffWorktreeNeedsOptIn(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "{}"})
	t.Chdir(origin)
	srv, err := coordinator.NewServer(&config.CoordinatorConfig{
		RepoURL:  origin,
		StateDir: t.TempDir(),
		Auth:     config.AuthConfig{Mode: "none"},
	}, coordinator.ServerOptions{NixRunner: &recordingNix{}, History: coordinator.NewHistoryStore("", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	wt, err := snapshotHere(context.Background(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = diffWorktree(context.Background(), NewCoordinatorClient(ts.URL, ""), wt, nil)
	if err == nil || !strings.Contains(err.Error(), "allow_uncommitted_diff") {
		t.Fatalf("expected the coordinator to refuse, got %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("refusal should be immediate")
	}
}
