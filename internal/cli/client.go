package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// ClientConfig holds optional user-level CLI defaults from ~/.config/stoker/config.toml.
type ClientConfig struct {
	Coordinator string `toml:"coordinator"`
	Token       string `toml:"token"`
	TokenFile   string `toml:"token_file"`
}

func LoadClientConfig() ClientConfig {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ClientConfig{}
	}
	var cfg ClientConfig
	_, _ = toml.DecodeFile(filepath.Join(dir, "stoker", "config.toml"), &cfg)
	if cfg.Token == "" && cfg.TokenFile != "" {
		if b, err := os.ReadFile(cfg.TokenFile); err == nil {
			cfg.Token = strings.TrimSpace(string(b))
		}
	}
	return cfg
}

// ResolveCoordinatorURL resolves the coordinator URL from flag -> env -> user config.
func ResolveCoordinatorURL(flagVal string, cfg ClientConfig) (string, error) {
	raw := strings.TrimSpace(flagVal)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("STOKER_COORDINATOR"))
	}
	if raw == "" {
		raw = strings.TrimSpace(cfg.Coordinator)
	}
	if raw == "" {
		return "", errors.New("coordinator address not set (pass --coordinator, set STOKER_COORDINATOR, or configure ~/.config/stoker/config.toml)")
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		if !strings.Contains(raw, ":") {
			raw += ":7420"
		}
		raw = "http://" + raw
	}
	return strings.TrimRight(raw, "/"), nil
}

// ResolveToken resolves an optional bearer token from flag -> env -> user config.
func ResolveToken(flagVal string, cfg ClientConfig) string {
	if t := strings.TrimSpace(flagVal); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("STOKER_TOKEN")); t != "" {
		return t
	}
	return cfg.Token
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

func (c *CoordinatorClient) Status(ctx context.Context) (*protocol.FleetStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var resp protocol.FleetStatusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/status", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoordinatorClient) History(ctx context.Context, node string, limit int) ([]protocol.HistoryEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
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
	var resp protocol.DiffResponse
	if err := c.doJSON(ctx, http.MethodPost, "/diff", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoordinatorClient) Rollback(ctx context.Context, nodes []string) (*protocol.RollbackResponse, error) {
	var resp protocol.RollbackResponse
	if err := c.doJSON(ctx, http.MethodPost, "/rollback", protocol.RollbackRequest{Nodes: nodes}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *CoordinatorClient) Deploy(ctx context.Context, req protocol.DeployRequest, onEvent func(protocol.Event)) (bool, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/deploy", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, fmt.Errorf("coordinator POST /deploy: status %d: %s", resp.StatusCode, string(bytes.TrimSpace(msg)))
	}

	ok := false
	err = protocol.ReadNDJSON(resp.Body, func(ev protocol.Event) error {
		if onEvent != nil {
			onEvent(ev)
		}
		if ev.Phase == protocol.PhaseDone {
			ok = ev.Status == "ok"
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return ok, nil
}

func (c *CoordinatorClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("coordinator %s %s: status %d: %s", method, path, resp.StatusCode, string(bytes.TrimSpace(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
