package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"tangled.org/dunkirk.sh/stoker/internal/config"
)

type fakeWhoIs struct {
	resp *apitype.WhoIsResponse
	err  error
}

func (f fakeWhoIs) WhoIs(_ context.Context, _ string) (*apitype.WhoIsResponse, error) {
	return f.resp, f.err
}

func TestTailscaleAuth(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := IdentityFromContext(r.Context())
		if !ok {
			t.Fatal("missing identity in context")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(id.Subject))
	})

	tests := []struct {
		name       string
		cfg        config.AuthConfig
		who        *apitype.WhoIsResponse
		whoErr     error
		level      AccessLevel
		wantStatus int
	}{
		{
			name: "allowed tag on write",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedTags: []string{"tag:deploy"}},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{ComputedName: "ci-runner", Tags: []string{"tag:deploy"}},
			},
			level:      AccessWrite,
			wantStatus: http.StatusOK,
		},
		{
			name: "tagged node cannot match allowed_users",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedUsers: []string{"alice@example.com"}},
			who: &apitype.WhoIsResponse{
				Node:        &tailcfg.Node{ComputedName: "ci", Tags: []string{"tag:other"}},
				UserProfile: &tailcfg.UserProfile{LoginName: "alice@example.com"},
			},
			level:      AccessWrite,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "untagged user matches allowed_users",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedUsers: []string{"alice@example.com"}},
			who: &apitype.WhoIsResponse{
				Node:        &tailcfg.Node{ComputedName: "laptop"},
				UserProfile: &tailcfg.UserProfile{LoginName: "Alice@Example.com"},
			},
			level:      AccessWrite,
			wantStatus: http.StatusOK,
		},
		{
			name: "FQDN pinning rejects different tailnet with same short name",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedNodes: []string{"coord.tail1234.ts.net"}},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{
					ComputedName: "coord",
					Name:         "coord.other-tailnet.ts.net.",
				},
			},
			level:      AccessWrite,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "FQDN pinning accepts exact tailnet FQDN",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedNodes: []string{"coord.tail1234.ts.net"}},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{
					ComputedName: "coord",
					Name:         "coord.tail1234.ts.net.",
				},
			},
			level:      AccessWrite,
			wantStatus: http.StatusOK,
		},
		{
			name: "spoofed OS Hostinfo hostname does not bypass allowed_nodes",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowedNodes: []string{"coord"}},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{
					ComputedName: "attacker",
					Name:         "attacker.tail1234.ts.net.",
					Hostinfo:     (&tailcfg.Hostinfo{Hostname: "coord"}).View(),
				},
			},
			level:      AccessWrite,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "allow_all_tailnet_read permits read but not write",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowAllTailnetRead: true},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{ComputedName: "monitor"},
			},
			level:      AccessRead,
			wantStatus: http.StatusOK,
		},
		{
			name: "allow_all_tailnet_read denies write",
			cfg:  config.AuthConfig{Mode: "tailscale", AllowAllTailnetRead: true},
			who: &apitype.WhoIsResponse{
				Node: &tailcfg.Node{ComputedName: "monitor"},
			},
			level:      AccessWrite,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "WhoIs failure returns 403",
			cfg:        config.AuthConfig{Mode: "tailscale", AllowAllTailnetRead: true},
			whoErr:     errors.New("not a tailscale peer"),
			level:      AccessRead,
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authz, err := NewAuthorizer(tc.cfg, fakeWhoIs{resp: tc.who, err: tc.whoErr})
			if err != nil {
				t.Fatalf("NewAuthorizer: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, "/status", nil)
			req.RemoteAddr = "100.64.0.10:12345"
			rec := httptest.NewRecorder()
			authz.Wrap(tc.level, okHandler).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestTokenAuth(t *testing.T) {
	authz, err := NewAuthorizer(config.AuthConfig{
		Mode:      "token",
		Token:     "write-secret",
		ReadToken: "read-secret",
	}, nil)
	if err != nil {
		t.Fatalf("NewAuthorizer: %v", err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	cases := []struct {
		name       string
		header     string
		level      AccessLevel
		wantStatus int
		wantWWW    bool
	}{
		{"missing token", "", AccessRead, http.StatusUnauthorized, true},
		{"wrong token", "Bearer nope", AccessRead, http.StatusUnauthorized, true},
		{"read token on read", "Bearer read-secret", AccessRead, http.StatusOK, false},
		{"read token on write gets 403", "Bearer read-secret", AccessWrite, http.StatusForbidden, false},
		{"write token on write", "Bearer write-secret", AccessWrite, http.StatusOK, false},
		{"write token on read", "Bearer write-secret", AccessRead, http.StatusOK, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/deploy", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			authz.Wrap(tc.level, ok).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantWWW && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatalf("expected WWW-Authenticate header on 401")
			}
		})
	}
}
