package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const defaultBuildTimeout = 30 * time.Minute

// AgentClient talks to a stoker-agent HTTP server over Tailscale (or token-authed HTTP).
type AgentClient struct {
	http *http.Client
}

func NewAgentClient(httpClient *http.Client) *AgentClient {
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				IdleConnTimeout:       90 * time.Second,
			},
		}
	}
	return &AgentClient{http: httpClient}
}

func (c *AgentClient) Status(ctx context.Context, node config.NodeConfig) (*protocol.AgentStatusResponse, error) {
	return doAgentJSON[protocol.AgentStatusResponse](ctx, c, 10*time.Second, http.MethodGet, node, "/status", nil)
}

func (c *AgentClient) Activate(ctx context.Context, node config.NodeConfig, req protocol.ActivateRequest) (*protocol.ActivateResponse, error) {
	return doAgentJSON[protocol.ActivateResponse](ctx, c, 15*time.Second, http.MethodPost, node, "/activate", req)
}

func (c *AgentClient) ActivationState(ctx context.Context, node config.NodeConfig, deployID string) (*protocol.ActivationStateResponse, error) {
	return doAgentJSON[protocol.ActivationStateResponse](ctx, c, 10*time.Second, http.MethodGet, node, "/activation/"+url.PathEscape(deployID), nil)
}

func (c *AgentClient) Confirm(ctx context.Context, node config.NodeConfig, deployID string) (*protocol.ConfirmResponse, error) {
	return doAgentJSON[protocol.ConfirmResponse](ctx, c, 60*time.Second, http.MethodPost, node, "/confirm/"+url.PathEscape(deployID), nil)
}

func (c *AgentClient) Rollback(ctx context.Context, node config.NodeConfig) (*protocol.AgentRollbackResponse, error) {
	return doAgentJSON[protocol.AgentRollbackResponse](ctx, c, 120*time.Second, http.MethodPost, node, "/rollback", nil)
}

func (c *AgentClient) DiffPaths(ctx context.Context, node config.NodeConfig, fromPath, toPath string) (*protocol.ClosureDiff, error) {
	return doAgentJSON[protocol.ClosureDiff](ctx, c, 30*time.Second, http.MethodPost, node, "/diff", protocol.DiffPathsRequest{
		FromPath: fromPath,
		ToPath:   toPath,
	})
}

func (c *AgentClient) Build(ctx context.Context, node config.NodeConfig, req protocol.BuildRequest, onLog func(string)) (outPath string, builtDrvs int, err error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultBuildTimeout)
		defer cancel()
	}

	body, err := json.Marshal(req)
	if err != nil {
		return "", 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, node.BaseURL()+"/build", bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	applyAuth(httpReq, node.AgentToken)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return "", 0, fmt.Errorf("agent %s POST /build: %w", node.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", 0, fmt.Errorf("agent %s POST /build: status %d: %s", node.Name, resp.StatusCode, string(bytes.TrimSpace(msg)))
	}

	var buildErr error
	err = protocol.ReadNDJSON(resp.Body, func(ev protocol.BuildEvent) error {
		switch ev.Type {
		case protocol.BuildEventLog:
			if onLog != nil {
				onLog(ev.Line)
			}
		case protocol.BuildEventResult:
			outPath = ev.OutPath
			builtDrvs = ev.BuiltDrvs
		case protocol.BuildEventError:
			buildErr = fmt.Errorf("remote build on %s failed: %s", node.Name, ev.Error)
		}
		return nil
	})
	if err != nil {
		return "", builtDrvs, fmt.Errorf("read build stream from %s: %w", node.Name, err)
	}
	if buildErr != nil {
		return "", builtDrvs, buildErr
	}
	if outPath == "" {
		return "", builtDrvs, fmt.Errorf("agent %s build stream ended without result", node.Name)
	}
	return outPath, builtDrvs, nil
}

func doAgentJSON[T any](ctx context.Context, c *AgentClient, timeout time.Duration, method string, node config.NodeConfig, path string, reqBody any) (*T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, node.BaseURL()+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	applyAuth(req, node.AgentToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agent %s %s %s: %w", node.Name, method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("agent %s %s %s: status %d: %s", node.Name, method, path, resp.StatusCode, string(bytes.TrimSpace(msg)))
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode response from %s %s: %w", node.Name, path, err)
	}
	return &out, nil
}

func applyAuth(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}
