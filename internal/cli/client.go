package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// ClientConfig holds optional user-level CLI defaults.
type ClientConfig struct {
	Coordinator string `toml:"coordinator"`
	Token       string `toml:"token"`
	TokenFile   string `toml:"token_file"`
}

func clientConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "stoker/config.toml"
	}
	return filepath.Join(dir, "stoker", "config.toml")
}

func LoadClientConfig() (ClientConfig, error) {
	path := clientConfigPath()
	var cfg ClientConfig
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ClientConfig{}, nil
		}
		return ClientConfig{}, fmt.Errorf("read client config %s: %w", path, err)
	}
	return cfg, nil
}

// ResolveCoordinatorURL resolves and validates the coordinator URL from flag -> env -> user config.
func ResolveCoordinatorURL(flagVal string, cfg ClientConfig) (string, error) {
	raw := firstNonEmpty(flagVal, os.Getenv("STOKER_COORDINATOR"), cfg.Coordinator)
	if raw == "" {
		return "", fmt.Errorf("coordinator address not set (pass --coordinator, set STOKER_COORDINATOR, or configure %s)", clientConfigPath())
	}
	hasScheme := strings.Contains(raw, "://")
	if !hasScheme {
		if ip := net.ParseIP(raw); ip != nil && ip.To4() == nil {
			raw = "[" + raw + "]"
		}
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid coordinator URL %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported coordinator URL scheme %q (expected http or https)", u.Scheme)
	}
	if !hasScheme && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "7420")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// ResolveToken resolves an optional bearer token from flag -> env -> env file -> config.
func ResolveToken(flagVal string, cfg ClientConfig) (string, error) {
	if t := strings.TrimSpace(flagVal); t != "" {
		return t, nil
	}
	if t, err := config.ResolveToken("STOKER_TOKEN_FILE", os.Getenv("STOKER_TOKEN"), os.Getenv("STOKER_TOKEN_FILE")); err != nil || t != "" {
		return t, err
	}
	return config.ResolveToken("client token_file", cfg.Token, cfg.TokenFile)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

type CoordinatorClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewCoordinatorClient(baseURL, token string) *CoordinatorClient {
	return &CoordinatorClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{},
	}
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func (c *CoordinatorClient) Status(ctx context.Context) (*protocol.FleetStatusResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 20*time.Second)
	defer cancel()
	return protocol.DoHTTPJSON[protocol.FleetStatusResponse](ctx, c.http, "coordinator", http.MethodGet, c.baseURL+"/status", c.token, nil)
}

func (c *CoordinatorClient) History(ctx context.Context, node string, limit int) ([]protocol.HistoryEntry, error) {
	ctx, cancel := withDefaultTimeout(ctx, 15*time.Second)
	defer cancel()
	q := url.Values{}
	if node != "" {
		q.Set("node", node)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/history"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	entries, err := protocol.DoHTTPJSON[[]protocol.HistoryEntry](ctx, c.http, "coordinator", http.MethodGet, c.baseURL+path, c.token, nil)
	if err != nil {
		return nil, err
	}
	return *entries, nil
}

func (c *CoordinatorClient) Diff(ctx context.Context, req protocol.DiffRequest) (*protocol.DiffResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 5*time.Minute)
	defer cancel()
	return protocol.DoHTTPJSON[protocol.DiffResponse](ctx, c.http, "coordinator", http.MethodPost, c.baseURL+"/diff", c.token, req)
}

func (c *CoordinatorClient) WorktreeBasis(ctx context.Context) ([]string, error) {
	ctx, cancel := withDefaultTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := protocol.DoHTTPJSON[protocol.WorktreeBasisResponse](ctx, c.http, "coordinator", http.MethodGet, c.baseURL+"/diff/worktree/basis", c.token, nil)
	if err != nil {
		return nil, err
	}
	return resp.Commits, nil
}

// DiffWorktree uploads a pack whose tip is rev and diffs it without keeping it.
func (c *CoordinatorClient) DiffWorktree(ctx context.Context, rev string, nodes []string, pack []byte) (*protocol.DiffResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 15*time.Minute)
	defer cancel()
	q := url.Values{"rev": {rev}, "node": nodes}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/diff/worktree?"+q.Encode(), bytes.NewReader(pack))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-git-packed-objects")
	return protocol.SendJSON[protocol.DiffResponse](c.http, "coordinator", c.token, req)
}

func (c *CoordinatorClient) Rollback(ctx context.Context, nodes []string) (*protocol.RollbackResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 5*time.Minute)
	defer cancel()
	return protocol.DoHTTPJSON[protocol.RollbackResponse](ctx, c.http, "coordinator", http.MethodPost, c.baseURL+"/rollback", c.token, protocol.RollbackRequest{Nodes: nodes})
}

func (c *CoordinatorClient) Deploy(ctx context.Context, req protocol.DeployRequest, onEvent func(protocol.Event)) (bool, error) {
	resp, err := protocol.DoHTTP(ctx, c.http, "coordinator", http.MethodPost, c.baseURL+"/deploy", c.token, req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	var sawDone, ok bool
	err = protocol.ReadNDJSON(resp.Body, func(ev protocol.Event) error {
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Phase == protocol.PhaseDone {
			sawDone = true
			ok = ev.Status == "ok"
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if !sawDone {
		return false, errors.New("deploy stream ended without completion event")
	}
	return ok, nil
}
