package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// fakeGitHub records deployment statuses as "node state description".
func fakeGitHub(t *testing.T, createStatus int) func() []string {
	t.Helper()
	var (
		mu    sync.Mutex
		nodes []string
		got   []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing token on %s", r.URL)
		}
		if r.URL.Path == "/repos/me/dots/deployments" {
			if contexts, ok := body["required_contexts"].([]any); body["ref"] != "abc123" || body["auto_merge"] != false || !ok || len(contexts) != 0 {
				t.Errorf("unexpected create body: %v", body)
			}
			nodes = append(nodes, body["environment"].(string))
			w.WriteHeader(createStatus)
			fmt.Fprintf(w, `{"id": %d}`, len(nodes))
			return
		}
		var id int
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/me/dots/deployments/%d/statuses", &id); err != nil {
			t.Errorf("unexpected path %s", r.URL.Path)
			return
		}
		if body["log_url"] != "https://github.com/me/dots/actions/runs/42" {
			t.Errorf("log_url = %v", body["log_url"])
		}
		got = append(got, strings.TrimSpace(fmt.Sprintf("%s %s %s", nodes[id-1], body["state"], body["description"])))
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, "{}")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REPOSITORY", "me/dots")
	t.Setenv("GITHUB_TOKEN", "tok")
	t.Setenv("GITHUB_RUN_ID", "42")
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Sorted(slices.Values(got))
	}
}

func TestGHDeployments(t *testing.T) {
	const eval, build, activate, confirm = protocol.PhaseEval, protocol.PhaseBuild, protocol.PhaseActivate, protocol.PhaseConfirm
	diff := &protocol.ClosureDiff{Updated: make([]protocol.PackageChange, 3)}
	cases := map[string]struct {
		events []protocol.Event
		want   []string
	}{
		"coordinator": {[]protocol.Event{
			{Phase: protocol.PhaseFetch, Msg: "fetching repository"},
			{Node: "same", Phase: eval, Status: "skipped"},
			{Node: "down", Phase: eval, Status: "offline", Error: "no route"},
			{Node: "dry", Phase: eval, Status: "dry_run"},
			{Node: "good", Phase: eval, Status: protocol.StatusChanged}, {Node: "good", Phase: build}, {Node: "good", Phase: activate},
			{Node: "good", Phase: confirm, Status: "ok", DurationMS: 62000, Diff: diff},
			{Node: "bad", Phase: eval, Status: protocol.StatusChanged},
			{Node: "bad", Phase: activate, Status: "rolled_back", Error: "health check\n" + strings.Repeat("x", 500)},
			{Node: "cut", Phase: eval, Status: protocol.StatusChanged},
		}, []string{
			"bad failure health check", "bad in_progress building",
			"cut error deploy ended before this host finished", "cut in_progress building",
			"good in_progress activating", "good in_progress building", "good success deployed in 1m02s ~3",
		}},
		"direct": {[]protocol.Event{
			{Node: "same", Phase: build}, {Node: "same", Phase: build, Status: "skipped"},
			{Node: "good", Phase: build}, {Node: "good", Phase: activate}, {Node: "good", Phase: confirm, Status: "ok", DurationMS: 5000},
			{Node: "bad", Phase: build}, {Node: "bad", Phase: build, Status: "failed", Error: "boom"},
		}, []string{
			"bad failure boom", "good in_progress activating", "good success deployed in 5s",
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			statuses := fakeGitHub(t, http.StatusCreated)
			var stderr strings.Builder
			g, err := newGHDeployments(t.Context(), &stderr, "abc123")
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range tc.events {
				g.HandleEvent(ev)
			}
			g.Close(nil)
			if stderr.Len() > 0 {
				t.Fatal(stderr.String())
			}
			if got := statuses(); !slices.Equal(got, tc.want) {
				t.Fatalf("statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// A GitHub that refuses deployments must cost a warning, not the deploy.
func TestGHDeploymentsRefusedOnlyWarns(t *testing.T) {
	statuses := fakeGitHub(t, http.StatusForbidden)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nw := protocol.NewNDJSONWriter(w)
		for _, ev := range []protocol.Event{
			{Node: "good", Phase: protocol.PhaseEval, Status: protocol.StatusChanged},
			{Node: "good", Phase: protocol.PhaseConfirm, Status: "ok"},
			{Phase: protocol.PhaseDone, Status: "ok"},
		} {
			_ = nw.Write(ev)
		}
	}))
	defer coord.Close()

	var out, stderr strings.Builder
	cmd := newDeployCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--github-deployments", "--rev", "abc123", "--coordinator", coord.URL})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}
	if strings.Count(stderr.String(), "status 403") != 1 {
		t.Errorf("want one warning about the refusal: %q", stderr.String())
	}
	if got := statuses(); len(got) != 0 {
		t.Errorf("statuses sent without a deployment: %v", got)
	}
}
