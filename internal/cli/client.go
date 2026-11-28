package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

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
	if cfg.Token == "" && cfg.TokenFile != "" {
		b, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return ClientConfig{}, fmt.Errorf("read client token_file %s: %w", cfg.TokenFile, err)
		}
		cfg.Token = strings.TrimSpace(string(b))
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

// ResolveToken resolves an optional bearer token from flag -> env -> token file env -> user config.
func ResolveToken(flagVal string, cfg ClientConfig) (string, error) {
	if t := strings.TrimSpace(flagVal); t != "" {
		return t, nil
	}
	if t := strings.TrimSpace(os.Getenv("STOKER_TOKEN")); t != "" {
		return t, nil
	}
	if path := strings.TrimSpace(os.Getenv("STOKER_TOKEN_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read STOKER_TOKEN_FILE %q: %w", path, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return cfg.Token, nil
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
	var resp protocol.FleetStatusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/status", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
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
	var entries []protocol.HistoryEntry
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (c *CoordinatorClient) Diff(ctx context.Context, req protocol.DiffRequest) (*protocol.DiffResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 5*time.Minute)
	defer cancel()
	var resp protocol.DiffResponse
	if err := c.doJSON(ctx, http.MethodPost, "/diff", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoordinatorClient) Rollback(ctx context.Context, nodes []string) (*protocol.RollbackResponse, error) {
	ctx, cancel := withDefaultTimeout(ctx, 5*time.Minute)
	defer cancel()
	var resp protocol.RollbackResponse
	if err := c.doJSON(ctx, http.MethodPost, "/rollback", protocol.RollbackRequest{Nodes: nodes}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoordinatorClient) Deploy(ctx context.Context, req protocol.DeployRequest, onEvent func(protocol.Event)) (bool, error) {
	resp, err := c.do(ctx, http.MethodPost, "/deploy", req)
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

func (c *CoordinatorClient) do(ctx context.Context, method, path string, reqBody any) (*http.Response, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("coordinator %s %s: status %d: %s", method, path, resp.StatusCode, string(bytes.TrimSpace(msg)))
	}
	return resp, nil
}

func (c *CoordinatorClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	resp, err := c.do(ctx, method, path, reqBody)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
