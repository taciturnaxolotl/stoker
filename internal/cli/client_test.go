package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
