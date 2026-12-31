package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

func TestResolveCoordinatorURL(t *testing.T) {
	t.Setenv("STOKER_COORDINATOR", "")
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{"bare host gets default port", "coord", "http://coord:7420", false},
		{"host with port", "coord:8420", "http://coord:8420", false},
		{"bare IPv6 gets brackets and port", "fd7a:115c:a1e0::1", "http://[fd7a:115c:a1e0::1]:7420", false},
		{"bracketed IPv6 gets port", "[fd7a:115c:a1e0::1]", "http://[fd7a:115c:a1e0::1]:7420", false},
		{"explicit https preserves default 443", "https://stoker.example.com/", "https://stoker.example.com", false},
		{"explicit https with path", "https://stoker.example.com/api/", "https://stoker.example.com/api", false},
		{"rejects non-http scheme", "ftp://coord", "", true},
		{"empty fails", "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCoordinatorURL(tc.input, ClientConfig{})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeployTruncatedStreamReturnsError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"phase":"fetch","msg":"fetching"}` + "\n"))
	}))
	defer ts.Close()

	c := NewCoordinatorClient(ts.URL, "")
	_, err := c.Deploy(context.Background(), protocol.DeployRequest{}, nil)
	if err == nil {
		t.Fatalf("expected error when deploy stream ends without done event")
	}
}

func TestUIFormatHelpers(t *testing.T) {
	if got := shortStoreName("/nix/store/h69nk9w7wxgq4mjiqinzbcjhmya0k8dv-darwin-system-26.05.d31953c"); got != "darwin-system-26.05.d31953c" {
		t.Fatalf("shortStoreName = %q", got)
	}
	rawErr := `agent terebithia GET http://terebithia:7421/status: Get "http://terebithia:7421/status": dial tcp 100.105.182.50:7421: connect: connection refused`
	if got := cleanError(rawErr); got != "connection refused" {
		t.Fatalf("cleanError = %q, want %q", got, "connection refused")
	}

	wrapped := wrapLines("✗ prattle  eval  decode eval json for nixosConfigurations.prattle: unexpected token", 40, "    ")
	if len(wrapped) < 2 {
		t.Fatalf("expected line to wrap at width 40, got %v", wrapped)
	}
	if wrapped[1][:4] != "    " {
		t.Fatalf("expected continuation indent, got %q", wrapped[1])
	}

	if got := formatClock(62 * time.Second); got != "1m02s" {
		t.Fatalf("formatClock = %q", got)
	}

	if _, ok := formatLogBody("remote: Enumerating objects: 55, done."); ok {
		t.Fatalf("expected noisy git remote line to be filtered")
	}
	if body, ok := formatLogBody("building '/nix/store/4bpfqpxg441kqfvxy1pn26k99f6ww2yh-stoker-ba6dc52.drv'..."); !ok || !strings.Contains(body, "stoker-ba6dc52") || strings.Contains(body, "/nix/store/") {
		t.Fatalf("formatLogBody legacy nix build = (%q, %v)", body, ok)
	}
	if got := cleanBuildSummary("built 8 derivations -> qn5gbsf9mz0yv5iffbs3rvb8sr0kanpr-darwin-system-26.05.d31953c"); got != "built 8 derivations → darwin-system-26.05.d31953c" {
		t.Fatalf("cleanBuildSummary = %q", got)
	}
}

func TestRenderStatusCompact(t *testing.T) {
	now := time.Now().Add(-5 * time.Minute)
	var buf bytes.Buffer
	renderStatus(&buf, &protocol.FleetStatusResponse{
		Nodes: []protocol.NodeStatusSummary{
			{
				Node:          "beef",
				System:        "aarch64-darwin",
				Role:          "builder",
				Reachable:     true,
				CurrentSystem: "/nix/store/h69nk9w7wxgq4mjiqinzbcjhmya0k8dv-darwin-system-26.05.d31953c",
				LastRev:       "c84f45002ed9abc",
				LastDeployAt:  &now,
			},
			{
				Node:      "terebithia",
				System:    "aarch64-linux",
				Role:      "light",
				Reachable: false,
				Error:     `agent terebithia GET http://terebithia:7421/status: Get "http://terebithia:7421/status": dial tcp 100.105.182.50:7421: connect: connection refused`,
			},
		},
	})
	out := ansi.Strip(buf.String())
	for _, want := range []string{"● beef", "5m ago", "darwin-system-26.05.d31953c", "c84f45002e", "✗ terebithia", "unreachable", "connection refused"} {
		if !strings.Contains(out, want) {
			t.Fatalf("renderStatus missing %q in:\n%s", want, out)
		}
	}
	t.Log("\n" + out)
}

func TestWatchSelfUpgradeWaitsUntilIdle(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "v1")
	v2 := filepath.Join(dir, "v2")
	_ = os.WriteFile(v1, []byte("1"), 0o644)
	_ = os.WriteFile(v2, []byte("2"), 0o644)
	link := filepath.Join(dir, "unit.service")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}

	var busy atomic.Bool
	busy.Store(true)
	restarted := make(chan struct{}, 1)

	startSelfUpgradeWatch(t.Context(), link, 15*time.Millisecond, busy.Load, nil, func() {
		restarted <- struct{}{}
	})

	// Flip symlink while busy — must NOT restart yet.
	_ = os.Remove(link)
	if err := os.Symlink(v2, link); err != nil {
		t.Fatal(err)
	}
	select {
	case <-restarted:
		t.Fatalf("restarted while coordinator was still busy")
	case <-time.After(60 * time.Millisecond):
	}

	// Mark idle — should restart promptly.
	busy.Store(false)
	select {
	case <-restarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("expected restart once coordinator became idle")
	}
}

func TestDixRows(t *testing.T) {
	strip := ansi.Strip
	d := &protocol.ClosureDiff{
		Updated: []protocol.PackageChange{
			{Name: "linux-firmware", Status: "upgraded", Selection: "unselected", SizeDelta: 9900,
				Versions: []protocol.VersionDiff{{Old: "20260221", New: "20260309", OldCount: 1, NewCount: 1}}},
			{Name: "source", Status: "changed", Selection: "selected", SizeDelta: -2 << 20},
		},
		Added:     []protocol.PackageChange{{Name: "foo", Status: "added", Selection: "selected", Versions: []protocol.VersionDiff{{New: "1.0.0", NewCount: 2}}}},
		FromPaths: 7529, ToPaths: 7536, AddedPaths: 5054, RemovedPaths: 5047,
		FromBytes: 1 << 30, ToBytes: 1<<30 + 12<<20,
	}
	got := strip(strings.Join(formatDiffLines(d, 0, ""), "\n"))
	for _, want := range []string{
		"CHANGED (2)",
		"[U.] linux-firmware 20260221 -> 20260309, +9.67 KiB",
		"[C*] source -2.00 MiB",
		"ADDED (1)",
		"[A*] foo 1.0.0 ×2",
		"PATHS: 7529 -> 7536 (+5054, -5047)",
		"SIZE: 1.00 GiB -> 1.01 GiB (+12.0 MiB)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	t.Log("\n" + got)
}

func TestActivityRows(t *testing.T) {
	cases := map[string]protocol.ActiveBuild{
		"⏵ stoker-1 on beef (buildPhase) ⏱ 12s":                    {Kind: "build", Name: "stoker-1", Host: "beef", Phase: "buildPhase"},
		"↓ ⏵ foo-1.2 from cache.nixos.org 1.00 MiB/2.00 MiB ⏱ 12s": {Kind: "fetch", Name: "foo-1.2", Host: "cache.nixos.org", BytesDone: 1 << 20, BytesExp: 2 << 20},
		"⚠ bar-1 failed after ⏱ 12s in checkPhase":                 {Kind: "build", Name: "bar-1", Status: "failed", Phase: "checkPhase"},
	}
	for want, a := range cases {
		if got := ansi.Strip(formatActivity(a, 12*time.Second)); got != want {
			t.Fatalf("formatActivity = %q, want %q", got, want)
		}
	}
}

func TestPlainDeployUIForCI(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("NO_COLOR", "1")
	summary := filepath.Join(t.TempDir(), "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summary)

	var buf bytes.Buffer
	ui := newDeployUI(&buf)
	act := func(a ...protocol.ActiveBuild) *[]protocol.ActiveBuild { return &a }
	events := []protocol.Event{
		{Phase: protocol.PhaseFetch, Msg: "fetching repository"},
		{Phase: protocol.PhaseFetch, Status: "ok", Msg: "resolved commit 43a1c25b8779"},
		{Node: "beef", Phase: protocol.PhaseEval, Msg: "evaluating darwinConfigurations.beef"},
		{Node: "prattle", Phase: protocol.PhaseEval, Msg: "evaluating nixosConfigurations.prattle"},
		{Node: "beef", Phase: protocol.PhaseEval, Status: "skipped", Msg: "unchanged", DurationMS: 13100},
		{Node: "prattle", Phase: protocol.PhaseEval, Status: protocol.StatusChanged, Msg: "drv changed: x"},
		{Node: "prattle", Phase: protocol.PhaseRoute, Msg: "building on prattle (builder role)"},
		{Node: "prattle", Phase: protocol.PhaseBuild, Msg: "building etc", Active: act(protocol.ActiveBuild{Kind: "build", Name: "etc"})},
		{Node: "prattle", Phase: protocol.PhaseBuild, Msg: "building etc (buildPhase)", Active: act(protocol.ActiveBuild{Kind: "build", Name: "etc", Phase: "buildPhase"})},
		{Node: "prattle", Phase: protocol.PhaseBuild, Active: act(
			protocol.ActiveBuild{Kind: "build", Name: "etc", Status: "done", ElapsedMS: 2000},
			protocol.ActiveBuild{Kind: "fetch", Name: "go-1.25", Status: "done", BytesDone: 1 << 20},
		), BuildStats: &protocol.BuildStats{Done: 1, Expected: 1, FetchDone: 1, FetchExpected: 1}},
		{Node: "prattle", Phase: protocol.PhaseBuild, Active: act(protocol.ActiveBuild{Kind: "build", Name: "etc", Status: "done", ElapsedMS: 2000})},
		{Node: "prattle", Phase: protocol.PhaseBuild, Status: "ok", Msg: "built 1 derivations -> birh7mcjmqblqli2i1hlg1h3fm163rar-nixos-system-prattle"},
		{Node: "prattle", Phase: protocol.PhaseActivate, Msg: "starting detached activation"},
		{Node: "prattle", Phase: protocol.PhaseConfirm, Status: "ok", DurationMS: 49800, Diff: &protocol.ClosureDiff{
			Updated:   []protocol.PackageChange{{Name: "stoker", Status: "changed", Selection: "selected", Versions: []protocol.VersionDiff{{Old: "5b3262a", New: "9f65a6d", OldCount: 1, NewCount: 1}}}},
			FromPaths: 10, ToPaths: 11, AddedPaths: 2, RemovedPaths: 1,
		}},
		{Phase: protocol.PhaseDone, Status: "ok", Msg: "deploy complete"},
	}
	for _, ev := range events {
		ui.HandleEvent(ev)
	}
	ui.Close(nil)
	out := buf.String()
	t.Log("\n" + out)

	for _, want := range []string{
		"> Deploying 43a1c25b8779",
		"beef > eval evaluating darwinConfigurations.beef",
		"beef unchanged 13s",
		"prattle ✔ etc ⏱ 2s",
		"::group::prattle deployed 50s ~1",
		"[C*] stoker 5b3262a -> 9f65a6d",
		"::endgroup::",
		"1 deployed, 1 unchanged in",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(out, "✔ etc") != 1 {
		t.Errorf("finished build should be reported exactly once")
	}
	if strings.Contains(out, "go-1.25") {
		t.Errorf("individual downloads should not be listed in CI output")
	}
	md, _ := os.ReadFile(summary)
	for _, want := range []string{
		"| beef | · unchanged | 13s |  |  |  |",
		"| prattle | ✔ deployed | 50s | ~1 | 11 (+2, -1) |  |",
		"<details open><summary>package changes (~1)</summary>",
		"[C*] stoker 5b3262a -> 9f65a6d",
	} {
		if !strings.Contains(string(md), want) {
			t.Errorf("step summary is missing %q", want)
		}
	}
	t.Log("\n" + string(md))
}

func TestGraphRowsLikeNom(t *testing.T) {
	d := func(n string) string { return "/nix/store/" + strings.Repeat("0", 32) + "-" + n + ".drv" }
	// The darwin closure from a real deploy: stoker feeds both system-path and system-applications.
	names := []string{"darwin-system", "etc", "system-path", "etc-registry.json", "system-applications", "stoker-1"}
	g := &protocol.BuildGraph{}
	for _, n := range names {
		g.Nodes = append(g.Nodes, protocol.GraphNode{Drv: d(n), Name: n})
	}
	for _, e := range [][2]int{{0, 1}, {0, 4}, {1, 2}, {1, 3}, {2, 5}, {4, 5}} {
		g.Nodes[e[0]].Deps = append(g.Nodes[e[0]].Deps, e[1])
	}
	np := &nodeProgress{graph: g, activeAt: time.Now(), active: []protocol.ActiveBuild{
		{Kind: "build", Name: "stoker-1", Drv: d("stoker-1"), Phase: "buildPhase", ElapsedMS: 9000, EstimateMS: 16000},
		{Kind: "build", Name: "etc-registry.json", Drv: d("etc-registry.json"), Status: "done"},
	}}
	np.noteDrvStates(np.active)

	got := ansi.Strip(strings.Join(formatGraphRows(np, 12, np.activeAt), "\n"))
	want := strings.Join([]string{
		"┌─ ⏸ system-applications waiting for 1 ⏵",
		"│     ┌─ ⏵ stoker-1 (buildPhase) ⏱ 9s (∅ 16s)",
		"│  ┌─ ⏸ system-path",
		"│  ├─ ✔ etc-registry.json",
		"├─ ⏸ etc",
		"⏸ darwin-system",
	}, "\n")
	if got != want {
		t.Fatalf("graph rows:\n%s\nwant:\n%s", got, want)
	}
}

func TestGraphRowsKeepDeepRunningBuild(t *testing.T) {
	d := func(n string) string { return "/nix/store/" + strings.Repeat("0", 32) + "-" + n + ".drv" }
	// A long planned chain from the system down to one running leaf.
	g := &protocol.BuildGraph{}
	for i := range 10 {
		node := protocol.GraphNode{Drv: d(fmt.Sprintf("step-%d", i)), Name: fmt.Sprintf("step-%d", i)}
		if i < 9 {
			node.Deps = []int{i + 1}
		}
		g.Nodes = append(g.Nodes, node)
	}
	np := &nodeProgress{graph: g, activeAt: time.Now(), active: []protocol.ActiveBuild{
		{Kind: "build", Name: "step-9", Drv: d("step-9"), Phase: "buildPhase"},
	}}
	got := ansi.Strip(strings.Join(formatGraphRows(np, 3, np.activeAt), "\n"))
	if !strings.Contains(got, "⏵ step-9") {
		t.Fatalf("running build must stay visible:\n%s", got)
	}
	if strings.Contains(got, "more") || strings.Count(got, "\n") > 2 {
		t.Fatalf("planned chain should collapse, not truncate:\n%s", got)
	}
}
