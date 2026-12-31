package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

func TestDeployFallsBackToDirectWhenCoordinatorIsDown(t *testing.T) {
	const current = "/nix/store/1123456789abcdfghijklmnpqrsvwxyz-nixos-system-web-1"
	var builds atomic.Int32
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			protocol.WriteJSON(w, http.StatusOK, protocol.AgentStatusResponse{CurrentSystem: current})
		case "/build":
			builds.Add(1)
			var req protocol.BuildRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Rev != "abc123" || req.RepoURL != "https://example.com/fleet.git" || !req.PushCache {
				http.Error(w, "unexpected build request", http.StatusBadRequest)
				return
			}
			_ = protocol.NewNDJSONWriter(w).Write(protocol.BuildEvent{Type: protocol.BuildEventResult, OutPath: current})
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(agentSrv.Close)

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	nodesFile := filepath.Join(t.TempDir(), "nodes.json")
	if err := os.WriteFile(nodesFile, []byte(`{"web":{"address":"`+agentSrv.URL+`","system":"x86_64-linux"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(extra ...string) (string, error) {
		cmd := newDeployCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(append([]string{"--coordinator", deadURL, "--json", "--rev", "abc123",
			"--nodes-file", nodesFile, "--repo-url", "https://example.com/fleet.git"}, extra...))
		err := cmd.Execute()
		return out.String() + errOut.String(), err
	}

	if _, err := run(); err == nil {
		t.Fatalf("without --fallback-direct a dead coordinator should fail the deploy")
	}
	if builds.Load() != 0 {
		t.Fatalf("agents must not be touched without --fallback-direct")
	}

	out, err := run("--fallback-direct", "--push-cache")
	if err != nil {
		t.Fatalf("fallback deploy failed: %v\n%s", err, out)
	}
	if builds.Load() != 1 {
		t.Fatalf("expected one direct build, got %d", builds.Load())
	}
	if !strings.Contains(out, "deploying directly to agents") || !strings.Contains(out, `"status":"skipped"`) {
		t.Fatalf("expected fallback notice and an unchanged node; got:\n%s", out)
	}
}

// Hosts deploy in parallel, but whatever follows the deploy sees one event at a time.
func TestDirectDeployEventsDoNotOverlap(t *testing.T) {
	var nodes []string
	for i := range 4 {
		nodes = append(nodes, fmt.Sprintf(`"n%d":{"address":"127.0.0.1:1","system":"x86_64-linux"}`, i))
	}
	nodesFile := filepath.Join(t.TempDir(), "nodes.json")
	if err := os.WriteFile(nodesFile, []byte("{"+strings.Join(nodes, ",")+"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := newDeployCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--direct", "--json", "--rev", "abc123", "--nodes-file", nodesFile, "--repo-url", "https://example.com/fleet.git"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	offline := 0
	if err := protocol.ReadNDJSON(&out, func(ev protocol.Event) error {
		if ev.Status == "offline" {
			offline++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if offline != 4 {
		t.Fatalf("got %d offline events, want 4", offline)
	}
}
