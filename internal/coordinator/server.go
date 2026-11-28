package coordinator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"tangled.org/dunkirk.sh/stoker/internal/auth"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// RepoFetcher abstracts gitrepo.Repo for testing.
type RepoFetcher interface {
	FetchAndResolve(ctx context.Context, rev string) (sha string, flakeRef string, err error)
	ReadFileAt(ctx context.Context, sha, relPath string) ([]byte, error)
}

// Server serves the stoker coordinator HTTP API and orchestrates fleet deploys.
type Server struct {
	cfg          *config.CoordinatorConfig
	authz        *auth.Authorizer
	repo         RepoFetcher
	nixRunner    nix.Runner
	agents       *AgentClient
	healthClient *http.Client
	history      *HistoryStore

	nodeLocksMu sync.Mutex
	nodeLocks   map[string]chan struct{}

	pollInterval time.Duration
}

type ServerOptions struct {
	Repo         RepoFetcher
	NixRunner    nix.Runner
	AgentClient  *AgentClient
	HealthClient *http.Client
	WhoIs        auth.WhoIsClient
	PollInterval time.Duration
}

func NewServer(cfg *config.CoordinatorConfig, opts ServerOptions) (*Server, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	authz, err := auth.NewAuthorizer(cfg.Auth, opts.WhoIs)
	if err != nil {
		return nil, err
	}
	repo := opts.Repo
	if repo == nil {
		repo = gitrepo.New(cfg.RepoURL, cfg.Workdir, cfg.DefaultBranch, cfg.AllowedBranches)
	}
	nixRunner := opts.NixRunner
	if nixRunner == nil {
		nixRunner = nix.NewCLIRunner()
	}
	agents := opts.AgentClient
	if agents == nil {
		agents = NewAgentClient(nil)
	}
	healthClient := opts.HealthClient
	if healthClient == nil {
		healthClient = &http.Client{Timeout: 15 * time.Second}
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 1 * time.Second
	}
	history := NewHistoryStore(filepath.Join(cfg.StateDir, "history.jsonl"), cfg.HistoryLimit)
	return &Server{
		cfg:          cfg,
		authz:        authz,
		repo:         repo,
		nixRunner:    nixRunner,
		agents:       agents,
		healthClient: healthClient,
		history:      history,
		nodeLocks:    make(map[string]chan struct{}),
		pollInterval: poll,
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /health", http.HandlerFunc(s.handleHealth))
	mux.Handle("GET /status", s.authz.WrapFunc(auth.AccessRead, s.handleStatus))
	mux.Handle("GET /history", s.authz.WrapFunc(auth.AccessRead, s.handleHistory))
	mux.Handle("POST /diff", s.authz.WrapFunc(auth.AccessRead, s.handleDiff))
	mux.Handle("POST /deploy", s.authz.WrapFunc(auth.AccessWrite, s.handleDeploy))
	mux.Handle("POST /rollback", s.authz.WrapFunc(auth.AccessWrite, s.handleRollback))
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := s.history.List(limit, r.URL.Query().Get("node"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.loadNodes(r.Context(), "")
	if err != nil {
		http.Error(w, fmt.Sprintf("load nodes: %v", err), http.StatusInternalServerError)
		return
	}
	targets, _ := selectNodes(nodes, nil)
	latest := s.history.LatestByNode()

	results := forEachNode(s.cfg.EvalConcurrency, targets, func(node config.NodeConfig) protocol.NodeStatusSummary {
		summary := protocol.NodeStatusSummary{
			Node:     node.Name,
			Address:  node.Address,
			System:   node.System,
			Platform: node.Platform,
			Role:     node.Role,
		}
		if h, ok := latest[node.Name]; ok {
			ts := h.Timestamp
			summary.LastDeployAt = &ts
			summary.LastStatus = h.Status
			summary.LastRev = h.Rev
		}
		st, err := s.agents.Status(r.Context(), node)
		if err != nil {
			summary.Error = err.Error()
			return summary
		}
		summary.Reachable = true
		summary.CurrentSystem = st.CurrentSystem
		summary.LastDrv = st.LastDrv
		if st.LastRev != "" {
			summary.LastRev = st.LastRev
		}
		summary.Pending = st.Pending
		summary.UptimeSeconds = st.UptimeSeconds
		return summary
	})

	writeJSON(w, http.StatusOK, protocol.FleetStatusResponse{
		CoordinatorTime: time.Now().UTC(),
		RepoURL:         s.cfg.RepoURL,
		DefaultBranch:   s.cfg.DefaultBranch,
		Nodes:           results,
	})
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	var req protocol.DiffRequest
	if err := decodeJSON(r, &req, true); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}

	sha, flakeRef, err := s.repo.FetchAndResolve(r.Context(), req.Rev)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	nodes, err := s.loadNodes(r.Context(), sha)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	targets, err := selectNodes(nodes, req.Nodes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	results := forEachNode(s.cfg.EvalConcurrency, targets, func(node config.NodeConfig) protocol.DiffNodeResult {
		res := protocol.DiffNodeResult{
			Node:     node.Name,
			System:   node.System,
			Platform: node.Platform,
		}
		ev, err := s.nixRunner.EvalToplevel(r.Context(), flakeRef, node.FlakeAttr)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.TargetPath = ev.OutPath
		res.DrvPath = ev.DrvPath

		st, err := s.agents.Status(r.Context(), node)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.CurrentSystem = st.CurrentSystem
		res.Changed = st.CurrentSystem != ev.OutPath
		if res.Changed && st.CurrentSystem != "" {
			if diff, err := s.agents.DiffPaths(r.Context(), node, st.CurrentSystem, ev.OutPath); err == nil {
				res.Diff = diff
			}
		}
		return res
	})

	writeJSON(w, http.StatusOK, protocol.DiffResponse{Rev: sha, Nodes: results})
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	var req protocol.DeployRequest
	if err := decodeJSON(r, &req, true); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}

	caller := ""
	if id, ok := auth.IdentityFromContext(r.Context()); ok {
		caller = id.Subject
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	nw := protocol.NewNDJSONWriter(w)
	emit := func(ev protocol.Event) {
		ev.Timestamp = time.Now().UTC()
		_ = nw.Write(ev)
	}

	emit(protocol.Event{Phase: protocol.PhaseFetch, Msg: "fetching repository"})
	sha, flakeRef, err := s.repo.FetchAndResolve(r.Context(), req.Rev)
	if err != nil {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: err.Error()})
		return
	}
	emit(protocol.Event{Phase: protocol.PhaseFetch, Status: "ok", Msg: fmt.Sprintf("resolved commit %s", shortSHA(sha))})

	allNodes, err := s.loadNodes(r.Context(), sha)
	if err != nil {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: err.Error()})
		return
	}
	targets, err := selectNodes(allNodes, req.Nodes)
	if err != nil {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: err.Error()})
		return
	}
	if len(targets) == 0 {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "ok", Msg: "no nodes configured"})
		return
	}

	var anyFailed atomic.Bool
	forEachNode(s.cfg.DeployConcurrency, targets, func(node config.NodeConfig) struct{} {
		if !s.deployNode(r.Context(), node, allNodes, sha, flakeRef, req, caller, emit) {
			anyFailed.Store(true)
		}
		return struct{}{}
	})

	if anyFailed.Load() {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Msg: "one or more nodes failed"})
		return
	}
	emit(protocol.Event{Phase: protocol.PhaseDone, Status: "ok", Msg: "deploy complete"})
}

func (s *Server) deployNode(
	ctx context.Context,
	node config.NodeConfig,
	allNodes map[string]config.NodeConfig,
	sha, flakeRef string,
	req protocol.DeployRequest,
	caller string,
	emit func(protocol.Event),
) bool {
	start := time.Now()
	deployID := newDeployID()

	release, err := s.acquireNodeLock(ctx, node.Name)
	if err != nil {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseEval, Status: "failed", Error: err.Error(), DurationMS: time.Since(start).Milliseconds()})
		return false
	}
	defer release()

	record := func(status, targetPath, drvPath string, diff *protocol.ClosureDiff, errMsg string) {
		_ = s.history.Append(protocol.HistoryEntry{
			DeployID:    deployID,
			Timestamp:   time.Now().UTC(),
			Node:        node.Name,
			Rev:         sha,
			TargetPath:  targetPath,
			DrvPath:     drvPath,
			Status:      status,
			DurationMS:  time.Since(start).Milliseconds(),
			Diff:        diff,
			Error:       errMsg,
			TriggeredBy: caller,
		})
	}
	fail := func(phase protocol.EventPhase, status, targetPath, drvPath string, diff *protocol.ClosureDiff, errMsg string) bool {
		if status == "" {
			status = "failed"
		}
		emit(protocol.Event{Node: node.Name, Phase: phase, Status: status, Error: errMsg, DurationMS: time.Since(start).Milliseconds()})
		record(status, targetPath, drvPath, diff, errMsg)
		return false
	}

	emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseEval, Msg: "evaluating " + node.FlakeAttr})

	var (
		evalRes nix.EvalResult
		status  *protocol.AgentStatusResponse
	)
	eg, egctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		var err error
		evalRes, err = s.nixRunner.EvalToplevel(egctx, flakeRef, node.FlakeAttr)
		return err
	})
	eg.Go(func() error {
		var err error
		status, err = s.agents.Status(egctx, node)
		return err
	})
	if err := eg.Wait(); err != nil {
		return fail(protocol.PhaseEval, "failed", "", "", nil, err.Error())
	}

	if !req.Force && status.CurrentSystem == evalRes.OutPath {
		emit(protocol.Event{
			Node:       node.Name,
			Phase:      protocol.PhaseEval,
			Status:     "skipped",
			Msg:        "unchanged",
			DurationMS: time.Since(start).Milliseconds(),
		})
		return true
	}

	emit(protocol.Event{
		Node:  node.Name,
		Phase: protocol.PhaseEval,
		Msg:   fmt.Sprintf("drv changed: %s", filepath.Base(evalRes.OutPath)),
	})

	if req.DryRun {
		emit(protocol.Event{
			Node:       node.Name,
			Phase:      protocol.PhaseEval,
			Status:     "dry_run",
			Msg:        fmt.Sprintf("would deploy %s", evalRes.OutPath),
			DurationMS: time.Since(start).Milliseconds(),
		})
		return true
	}

	builder, routeReason, err := s.chooseBuilder(ctx, node, allNodes, flakeRef)
	if err != nil {
		return fail(protocol.PhaseRoute, "failed", evalRes.OutPath, evalRes.DrvPath, nil, err.Error())
	}
	emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseRoute, Msg: fmt.Sprintf("building on %s (%s)", builder.Name, routeReason)})

	offloaded := builder.Name != node.Name
	outPath, builtDrvs, err := s.agents.Build(ctx, builder, protocol.BuildRequest{
		RepoURL:          s.cfg.RepoURL,
		Rev:              sha,
		FlakeAttr:        node.FlakeAttr,
		System:           node.System,
		PushCache:        s.cfg.PushCacheOnLocalBuild || offloaded,
		RequireCachePush: offloaded,
	}, func(line string) {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseBuild, Msg: line})
	})
	if err != nil {
		return fail(protocol.PhaseBuild, "failed", evalRes.OutPath, evalRes.DrvPath, nil, err.Error())
	}
	emit(protocol.Event{
		Node:   node.Name,
		Phase:  protocol.PhaseBuild,
		Status: "ok",
		Msg:    fmt.Sprintf("built %d derivations -> %s", builtDrvs, filepath.Base(outPath)),
	})

	emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseActivate, Msg: "starting detached activation"})
	_, err = s.agents.Activate(ctx, node, protocol.ActivateRequest{
		DeployID:       deployID,
		TargetPath:     outPath,
		DrvPath:        evalRes.DrvPath,
		Rev:            sha,
		ConfirmTimeout: node.ConfirmTimeout,
		TwoStage:       node.TwoStage,
	})
	if err != nil {
		return fail(protocol.PhaseActivate, "failed", outPath, evalRes.DrvPath, nil, err.Error())
	}

	stateResp, err := s.waitForAwaitingConfirm(ctx, node, deployID)
	if err != nil {
		return fail(protocol.PhaseActivate, "failed", outPath, evalRes.DrvPath, nil, err.Error())
	}
	if stateResp.Status != protocol.ActivationAwaitingConfirm {
		errMsg := stateResp.Error
		if errMsg == "" {
			errMsg = fmt.Sprintf("activation ended with status %s", stateResp.Status)
		}
		return fail(protocol.PhaseActivate, string(stateResp.Status), outPath, evalRes.DrvPath, stateResp.Diff, errMsg)
	}

	if node.HealthCheckURL != "" {
		if err := s.runHealthCheck(ctx, node.HealthCheckURL); err != nil {
			return fail(protocol.PhaseConfirm, "failed", outPath, evalRes.DrvPath, stateResp.Diff,
				fmt.Sprintf("health check failed (letting watchdog rollback): %v", err))
		}
	}

	if _, err := s.agents.Confirm(ctx, node, deployID); err != nil {
		return fail(protocol.PhaseConfirm, "failed", outPath, evalRes.DrvPath, stateResp.Diff, err.Error())
	}

	diff := stateResp.Diff
	if diff != nil {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseDiff, Diff: diff, Msg: diff.Summary})
	}
	emit(protocol.Event{
		Node:       node.Name,
		Phase:      protocol.PhaseConfirm,
		Status:     "ok",
		Msg:        "confirmed",
		DurationMS: time.Since(start).Milliseconds(),
		Diff:       diff,
	})
	record("ok", outPath, evalRes.DrvPath, diff, "")
	return true
}

func (s *Server) chooseBuilder(ctx context.Context, node config.NodeConfig, allNodes map[string]config.NodeConfig, flakeRef string) (config.NodeConfig, string, error) {
	if node.Role != "light" {
		return node, "builder role", nil
	}

	unbuilt, dryErr := s.nixRunner.DryRunBuild(ctx, flakeRef, node.FlakeAttr)
	if ctx.Err() != nil {
		return config.NodeConfig{}, "", ctx.Err()
	}
	var dryReason string
	if dryErr == nil {
		if isLight, reason := nix.IsLightBuild(unbuilt, node.Budget()); isLight {
			return node, reason, nil
		}
	} else {
		dryReason = fmt.Sprintf("dry-run failed: %v", dryErr)
	}

	if node.BuilderFallback != "" {
		fb, ok := allNodes[node.BuilderFallback]
		if !ok {
			return config.NodeConfig{}, "", fmt.Errorf("builder_fallback %q not found in nodes", node.BuilderFallback)
		}
		if !fb.SupportsSystem(node.System) {
			return config.NodeConfig{}, "", fmt.Errorf("builder_fallback %q does not support system %s", fb.Name, node.System)
		}
		if _, err := s.agents.Status(ctx, fb); err == nil {
			if dryReason != "" {
				return fb, fmt.Sprintf("offloaded to %s (%s)", fb.Name, dryReason), nil
			}
			return fb, fmt.Sprintf("offloaded heavy build to %s", fb.Name), nil
		}
		if !node.LocalFallbackAllowed() {
			return config.NodeConfig{}, "", fmt.Errorf("builder_fallback %q is offline and allow_local_fallback=false", fb.Name)
		}
		return node, fmt.Sprintf("builder_fallback %s offline; falling back to local build", fb.Name), nil
	}
	if dryReason != "" {
		return node, fmt.Sprintf("building locally (%s)", dryReason), nil
	}
	return node, "no builder_fallback configured", nil
}

func (s *Server) waitForAwaitingConfirm(ctx context.Context, node config.NodeConfig, deployID string) (*protocol.ActivationStateResponse, error) {
	pollTimeout := 10 * time.Minute
	if node.ConfirmTimeout.Duration > 0 && node.ConfirmTimeout.Duration+5*time.Minute > pollTimeout {
		pollTimeout = node.ConfirmTimeout.Duration + 5*time.Minute
	}
	deadline := time.Now().Add(pollTimeout)
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		st, err := s.agents.ActivationState(ctx, node, deployID)
		if err == nil {
			if st.Status != protocol.ActivationActivating {
				return st, nil
			}
			if st.ConfirmDeadline != nil && st.ConfirmDeadline.After(deadline) {
				deadline = *st.ConfirmDeadline
			}
			lastErr = nil
		} else {
			lastErr = err
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for activation %s on %s (last error: %v)", deployID, node.Name, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Server) runHealthCheck(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := s.healthClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health check %s returned status %d", url, resp.StatusCode)
	}
	return nil
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var req protocol.RollbackRequest
	if err := decodeJSON(r, &req, false); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if len(req.Nodes) == 0 {
		http.Error(w, "nodes list is required for rollback", http.StatusBadRequest)
		return
	}
	allNodes, err := s.loadNodes(r.Context(), "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	targets, err := selectNodes(allNodes, req.Nodes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	caller := ""
	if id, ok := auth.IdentityFromContext(r.Context()); ok {
		caller = id.Subject
	}

	results := forEachNode(s.cfg.DeployConcurrency, targets, func(n config.NodeConfig) protocol.RollbackNodeResult {
		start := time.Now()
		release, err := s.acquireNodeLock(r.Context(), n.Name)
		if err != nil {
			return protocol.RollbackNodeResult{Node: n.Name, Status: "failed", Error: err.Error()}
		}
		defer release()

		resp, err := s.agents.Rollback(r.Context(), n)
		res := protocol.RollbackNodeResult{Node: n.Name}
		if err != nil {
			res.Status = "failed"
			res.Error = err.Error()
		} else {
			res.Status = resp.Status
			res.PreviousPath = resp.PreviousPath
			res.Error = resp.Error
		}
		_ = s.history.Append(protocol.HistoryEntry{
			DeployID:    "rollback-" + newDeployID(),
			Timestamp:   time.Now().UTC(),
			Node:        n.Name,
			TargetPath:  res.PreviousPath,
			Status:      res.Status,
			DurationMS:  time.Since(start).Milliseconds(),
			Error:       res.Error,
			TriggeredBy: caller,
		})
		return res
	})

	writeJSON(w, http.StatusOK, protocol.RollbackResponse{Results: results})
}

func (s *Server) loadNodes(ctx context.Context, sha string) (map[string]config.NodeConfig, error) {
	merged := make(map[string]config.NodeConfig, len(s.cfg.Nodes))
	if s.cfg.NodesFile != "" {
		var (
			fromFile map[string]config.NodeConfig
			err      error
		)
		if filepath.IsAbs(s.cfg.NodesFile) {
			fromFile, err = config.LoadNodesFile(s.cfg.NodesFile)
		} else {
			if sha == "" {
				sha, _, err = s.repo.FetchAndResolve(ctx, "")
			}
			if err == nil {
				var data []byte
				data, err = s.repo.ReadFileAt(ctx, sha, s.cfg.NodesFile)
				if err == nil {
					fromFile, err = config.ParseNodesBytes(data, filepath.Ext(s.cfg.NodesFile), s.cfg.NodesFile)
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("load nodes_file %q: %w", s.cfg.NodesFile, err)
		}
		for k, v := range fromFile {
			if v.AgentToken == "" && s.cfg.AgentToken != "" {
				v.AgentToken = s.cfg.AgentToken
			}
			merged[k] = v
		}
	}
	maps.Copy(merged, s.cfg.Nodes)
	return merged, nil
}

func (s *Server) acquireNodeLock(ctx context.Context, name string) (func(), error) {
	s.nodeLocksMu.Lock()
	sem, ok := s.nodeLocks[name]
	if !ok {
		sem = make(chan struct{}, 1)
		s.nodeLocks[name] = sem
	}
	s.nodeLocksMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func forEachNode[T any](limit int, nodes []config.NodeConfig, fn func(config.NodeConfig) T) []T {
	results := make([]T, len(nodes))
	if len(nodes) == 0 {
		return results
	}
	if limit <= 0 {
		limit = 4
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, n config.NodeConfig) {
			defer wg.Done()
			defer func() { <-sem }()
			results[idx] = fn(n)
		}(i, node)
	}
	wg.Wait()
	return results
}

func decodeJSON(r *http.Request, dst any, allowEmpty bool) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	err := dec.Decode(dst)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func selectNodes(all map[string]config.NodeConfig, requested []string) ([]config.NodeConfig, error) {
	if len(requested) == 0 {
		names := slices.Sorted(maps.Keys(all))
		out := make([]config.NodeConfig, 0, len(names))
		for _, name := range names {
			out = append(out, all[name])
		}
		return out, nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]config.NodeConfig, 0, len(requested))
	for _, name := range requested {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		node, ok := all[name]
		if !ok {
			return nil, fmt.Errorf("unknown node %q", name)
		}
		seen[name] = true
		out = append(out, node)
	}
	return out, nil
}

func newDeployID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d-%s", time.Now().UTC().Unix(), hex.EncodeToString(b[:]))
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
