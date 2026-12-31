package agent

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
)

// startAgent runs an agent whose uploads go through push, and returns its log and a stop func.
func startAgent(t *testing.T, persistDir string, push func(context.Context, string) error) (*Server, *bytes.Buffer, func()) {
	t.Helper()
	srv, err := NewServer(&config.AgentConfig{
		Platform:     "nixos",
		StateDir:     t.TempDir(),
		PersistDir:   persistDir,
		CachePushCmd: []string{"push"},
		Auth:         config.AuthConfig{Mode: "none"},
	}, ServerOptions{Platform: &fakePlatform{name: "nixos"}, NixRunner: &fakeNixRunner{push: push}, SelfBin: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	srv.pusher.retry = time.Millisecond
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.PushQueued(ctx, log.New(&out, "", 0))
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return srv, &out, stop
}

func build(t *testing.T, srv *Server) {
	t.Helper()
	rec := httptest.NewRecorder()
	body := strings.NewReader(`{"drv_path":"` + testDrvStore + `","push_cache":true}`)
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/build", body))
	if !strings.Contains(rec.Body.String(), testTargetStore) {
		t.Fatalf("build failed: %s", rec.Body.String())
	}
}

func receive(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no upload")
		return ""
	}
}

func waitIdle(t *testing.T, srv *Server) {
	t.Helper()
	for range 500 {
		if path, err := srv.pusher.queued(); err != nil {
			t.Fatal(err)
		} else if path == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("upload was never cleared")
}

// A deploy that restarts the agent kills the upload of the system it just built.
func TestCachePushResumesAfterRestart(t *testing.T) {
	persistDir := t.TempDir()
	started := make(chan string, 1)
	srv, out, stop := startAgent(t, persistDir, func(ctx context.Context, path string) error {
		started <- path
		<-ctx.Done()
		return ctx.Err()
	})
	build(t, srv)
	receive(t, started)
	stop()
	if out.Len() > 0 {
		t.Errorf("being stopped is not a failure: %s", out)
	}

	pushed := make(chan string, 1)
	srv, _, stop = startAgent(t, persistDir, func(_ context.Context, path string) error {
		pushed <- path
		return nil
	})
	if got := receive(t, pushed); got != testTargetStore {
		t.Fatalf("resumed %q, want %q", got, testTargetStore)
	}
	waitIdle(t, srv)
	stop()

	_, _, stop = startAgent(t, persistDir, func(_ context.Context, path string) error {
		t.Errorf("uploaded %s again", path)
		return nil
	})
	time.Sleep(50 * time.Millisecond)
	stop()
}

func TestCachePushRetriesAndLogsFailures(t *testing.T) {
	tries := 0
	srv, out, stop := startAgent(t, t.TempDir(), func(context.Context, string) error {
		if tries++; tries < 3 {
			return errors.New("connection refused")
		}
		return nil
	})
	build(t, srv)
	waitIdle(t, srv)
	stop()
	if got := strings.Count(out.String(), "connection refused"); got != 2 {
		t.Errorf("logged %d failures, want 2:\n%s", got, out)
	}
	if !strings.Contains(out.String(), "pushed "+testTargetStore) {
		t.Errorf("no success in log:\n%s", out)
	}
}

func TestCachePushKeepsBuildQueuedMidUpload(t *testing.T) {
	started, release := make(chan string, 2), make(chan struct{})
	srv, _, _ := startAgent(t, t.TempDir(), func(_ context.Context, path string) error {
		started <- path
		<-release
		return nil
	})
	build(t, srv)
	receive(t, started)
	if err := srv.pusher.Queue(testPrevStore); err != nil {
		t.Fatal(err)
	}
	close(release)
	if got := receive(t, started); got != testPrevStore {
		t.Fatalf("uploaded %q next, want %q", got, testPrevStore)
	}
	waitIdle(t, srv)
}
