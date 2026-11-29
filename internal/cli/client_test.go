package cli

import (
	"bytes"
	"context"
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
	out := buf.String()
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
	strip := func(s string) string { return ansi.Strip(s) }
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
		"[C*] source         -2.00 MiB",
		"ADDED (1)",
		"[A*] foo            1.0.0 ×2",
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
		"⏵ stoker-1 on beef (buildPhase) ⏱ 12s": {Kind: "build", Name: "stoker-1", Host: "beef", Phase: "buildPhase"},
		"↓ ⏵ foo-1.2 from cache.nixos.org 1.00 MiB/2.00 MiB ⏱ 12s": {Kind: "fetch", Name: "foo-1.2", Host: "cache.nixos.org", BytesDone: 1 << 20, BytesExp: 2 << 20},
		"⚠ bar-1 failed after ⏱ 12s in checkPhase": {Kind: "build", Name: "bar-1", Status: "failed", Phase: "checkPhase"},
	}
	for want, a := range cases {
		if got := ansi.Strip(formatActivity(a, 12*time.Second)); got != want {
			t.Fatalf("formatActivity = %q, want %q", got, want)
		}
	}
}
