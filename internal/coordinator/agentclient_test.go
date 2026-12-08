package coordinator

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

func TestBuildHonorsNodeBuildTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	node := config.NodeConfig{Name: "slow", Address: srv.URL}
	node.BuildTimeout.Duration = 50 * time.Millisecond

	start := time.Now()
	_, _, err := NewAgentClient(nil).Build(context.Background(), node, protocol.BuildRequest{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("build took %s, the node's build_timeout was ignored", elapsed)
	}
}
