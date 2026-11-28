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

	if stats, rest := splitBuildStats("↓ 3/12 ↑ 1/4  building stoker (buildPhase)"); stats != "↓ 3/12 ↑ 1/4" || rest != "building stoker (buildPhase)" {
		t.Fatalf("splitBuildStats = (%q, %q)", stats, rest)
	}

	if _, _, ok := formatLogBody("remote: Enumerating objects: 55, done."); ok {
		t.Fatalf("expected noisy git remote line to be filtered")
	}
	if _, body, ok := formatLogBody("building '/nix/store/4bpfqpxg441kqfvxy1pn26k99f6ww2yh-stoker-ba6dc52.drv'..."); !ok || !strings.Contains(body, "stoker-ba6dc52") || strings.Contains(body, "/nix/store/") {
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startSelfUpgradeWatch(ctx, link, 15*time.Millisecond, busy.Load, func() {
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
