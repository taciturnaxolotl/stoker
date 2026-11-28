package coordinator

import (
	"context"
	"fmt"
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
		// Rely on per-call context deadlines (not ResponseHeaderTimeout) so
		// synchronous /confirm and /rollback calls >30s are never aborted early.
		httpClient = &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				IdleConnTimeout:     90 * time.Second,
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

func (c *AgentClient) Build(ctx context.Context, node config.NodeConfig, req protocol.BuildRequest, onLog func(line string, active *[]protocol.ActiveBuild)) (outPath string, builtDrvs int, err error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultBuildTimeout)
		defer cancel()
	}

	resp, err := protocol.DoHTTP(ctx, c.http, "agent "+node.Name, http.MethodPost, node.BaseURL()+"/build", node.AgentToken, req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	var buildErr error
	err = protocol.ReadNDJSON(resp.Body, func(ev protocol.BuildEvent) error {
		switch ev.Type {
		case protocol.BuildEventLog:
			if onLog != nil {
				onLog(ev.Line, ev.Active)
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
	return protocol.DoHTTPJSON[T](ctx, c.http, "agent "+node.Name, method, node.BaseURL()+path, node.AgentToken, reqBody)
}
