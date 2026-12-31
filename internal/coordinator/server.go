package coordinator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/auth"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// RepoFetcher abstracts gitrepo.Repo for testing.
type RepoFetcher interface {
	Resolve(ctx context.Context, rev string, branches []string) (gitrepo.Rev, error)
	ResolveDefault(ctx context.Context) (gitrepo.Rev, error)
}

// WorktreeImporter takes uploaded working trees for one-off diffs.
type WorktreeImporter interface {
	Basis(ctx context.Context) ([]string, error)
	ImportScratch(ctx context.Context, sha string, pack io.Reader) (gitrepo.Rev, func(), error)
}

// Limits on uncommitted diffs; variables so tests can shrink them.
var (
	maxWorktreeBytes   int64 = 512 << 20
	worktreeReadWindow       = 10 * time.Minute
	// worktreeDeadline bounds importing and evaluating one upload.
	worktreeDeadline = 20 * time.Minute
	maxWorktreeDiffs = 2
)

// Server serves the stoker coordinator HTTP API and orchestrates fleet deploys.
type Server struct {
	cfg            *config.CoordinatorConfig
	version        string
	authz          *auth.Authorizer
	repo           RepoFetcher
	worktrees      WorktreeImporter // nil unless allow_uncommitted_diff
	worktreeSlots  chan struct{}
	deployBranches []string
	diffBranches   []string
	nixRunner      nix.Runner
	agents         *AgentClient
	healthClient   *http.Client
	history        *HistoryStore

	activeMu        sync.Mutex
	active          map[string]*activeNodeRun
	inFlightDeploys atomic.Int64

	pollInterval time.Duration
}

type ServerOptions struct {
	Version      string
	Repo         RepoFetcher
	NixRunner    nix.Runner
	AgentClient  *AgentClient
	HealthClient *http.Client
	WhoIs        auth.WhoIsClient
	PollInterval time.Duration
	History      *HistoryStore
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
		repo = gitrepo.New(cfg.RepoURL, cfg.Workdir, cfg.DefaultBranch)
	}
	var worktrees WorktreeImporter
	if cfg.AllowUncommittedDiff {
		w, ok := repo.(WorktreeImporter)
		if !ok {
			return nil, errors.New("allow_uncommitted_diff needs a local mirror")
		}
		worktrees = w
	}
	deployBranches := cfg.AllowedBranches
	if len(deployBranches) == 0 {
		deployBranches = []string{cfg.DefaultBranch}
	}
	diffBranches := cfg.DiffBranches
	if len(diffBranches) == 0 {
		diffBranches = deployBranches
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
	history := opts.History
	if history == nil {
		history = NewHistoryStore(filepath.Join(cfg.StateDir, "history.jsonl"), cfg.HistoryLimit)
	}
	return &Server{
		cfg:            cfg,
		version:        opts.Version,
		authz:          authz,
		repo:           repo,
		worktrees:      worktrees,
		worktreeSlots:  make(chan struct{}, maxWorktreeDiffs),
		deployBranches: deployBranches,
		diffBranches:   diffBranches,
		nixRunner:      nixRunner,
		agents:         agents,
		healthClient:   healthClient,
		history:        history,
		active:         make(map[string]*activeNodeRun),
		pollInterval:   poll,
	}, nil
}

// PassthroughRepo hands the rev straight to agents, which fetch it themselves.
type PassthroughRepo struct{}

func (PassthroughRepo) Resolve(_ context.Context, rev string, _ []string) (gitrepo.Rev, error) {
	if rev == "" {
		return gitrepo.Rev{}, errors.New("no local checkout to resolve a default branch; pass an explicit rev")
	}
	return gitrepo.Rev{SHA: rev}, nil
}

func (PassthroughRepo) ResolveDefault(context.Context) (gitrepo.Rev, error) {
	return gitrepo.Rev{}, errors.New("no local checkout")
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		protocol.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
	})
	mux.Handle("GET /status", s.authz.WrapFunc(auth.AccessRead, s.handleStatus))
	mux.Handle("GET /history", s.authz.WrapFunc(auth.AccessRead, s.handleHistory))
	mux.Handle("POST /diff", s.authz.WrapFunc(auth.AccessRead, s.handleDiff))
	if s.worktrees != nil {
		// An upload is code nobody pushed, so it takes write access.
		mux.Handle("GET /diff/worktree/basis", s.authz.WrapFunc(auth.AccessWrite, s.handleWorktreeBasis))
		mux.Handle("POST /diff/worktree", s.authz.WrapFunc(auth.AccessWrite, s.handleDiffWorktree))
	}
	mux.Handle("POST /deploy", s.authz.WrapFunc(auth.AccessWrite, s.handleDeploy))
	mux.Handle("POST /rollback", s.authz.WrapFunc(auth.AccessWrite, s.handleRollback))
	return mux
}

// IsBusy reports whether any deploy or rollback is currently in flight.
func (s *Server) IsBusy() bool {
	if s.inFlightDeploys.Load() > 0 {
		return true
	}
	s.activeMu.Lock()
	busy := len(s.active) > 0
	s.activeMu.Unlock()
	return busy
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
	protocol.WriteJSON(w, http.StatusOK, entries)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.fleetNodes(r.Context())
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
			Active:   s.activeDeployFor(node.Name),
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

	protocol.WriteJSON(w, http.StatusOK, protocol.FleetStatusResponse{
		CoordinatorTime: time.Now().UTC(),
		RepoURL:         s.cfg.RepoURL,
		DefaultBranch:   s.cfg.DefaultBranch,
		Nodes:           results,
	})
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	var req protocol.DiffRequest
	if err := protocol.DecodeJSON(r, &req, true); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	rev, err := s.repo.Resolve(r.Context(), req.Rev, s.diffBranches)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeDiff(r.Context(), w, rev, req.Nodes)
}

func (s *Server) handleWorktreeBasis(w http.ResponseWriter, r *http.Request) {
	commits, err := s.worktrees.Basis(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, protocol.WorktreeBasisResponse{Commits: commits})
}

// handleDiffWorktree diffs an uploaded pack (?rev=<sha>&node=...) and discards it.
func (s *Server) handleDiffWorktree(w http.ResponseWriter, r *http.Request) {
	select {
	case s.worktreeSlots <- struct{}{}:
		defer func() { <-s.worktreeSlots }()
	default:
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many uncommitted diffs in flight", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), worktreeDeadline)
	defer cancel()

	pack, status, err := s.receiveUpload(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	defer func() { _ = pack.Close() }()

	// A fleet read from git must be current, as /diff's fetch makes it.
	if s.cfg.NodesFile != "" && !filepath.IsAbs(s.cfg.NodesFile) {
		if _, err := s.repo.Resolve(ctx, "", []string{s.cfg.DefaultBranch}); err != nil {
			http.Error(w, fmt.Sprintf("refreshing the fleet: %v", err), processingStatus(ctx, err))
			return
		}
	}
	q := r.URL.Query()
	rev, cleanup, err := s.worktrees.ImportScratch(ctx, q.Get("rev"), pack)
	if err != nil {
		http.Error(w, err.Error(), processingStatus(ctx, err))
		return
	}
	defer cleanup()
	s.writeDiff(ctx, w, rev, q["node"])
}

func keyedByName(nodes map[string]config.NodeConfig) map[string]config.NodeConfig {
	out := make(map[string]config.NodeConfig, len(nodes))
	for key, n := range nodes {
		n.Name = key
		out[key] = n
	}
	return out
}

// processingStatus maps a failure after the upload arrived to a status.
func processingStatus(ctx context.Context, err error) int {
	switch {
	case errors.Is(err, gitrepo.ErrBadUpload):
		return http.StatusBadRequest
	case ctx.Err() != nil:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// receiveUpload spools the whole body to disk first, so a slow client holds
// neither git nor the mirror, and failures are classified where they happen.
func (s *Server) receiveUpload(w http.ResponseWriter, r *http.Request) (*os.File, int, error) {
	if r.ContentLength > maxWorktreeBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("upload exceeds %d MiB", maxWorktreeBytes>>20)
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(worktreeReadWindow)); err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("cannot bound the upload: %w", err)
	}
	if err := os.MkdirAll(s.cfg.StateDir, 0o755); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	f, err := os.CreateTemp(s.cfg.StateDir, "upload-*.pack")
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	// Unlinked at once, so a crash cannot leave the upload on disk.
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, http.StatusInternalServerError, fmt.Errorf("unlinking spool: %w", err)
	}
	sink := &fileSink{f: f}
	_, err = io.Copy(sink, http.MaxBytesReader(w, r.Body, maxWorktreeBytes))
	if err == nil {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, http.StatusInternalServerError, fmt.Errorf("rewinding upload: %w", err)
		}
		return f, 0, nil
	}
	_ = f.Close()

	var (
		tooBig *http.MaxBytesError
		netErr net.Error
	)
	switch {
	case sink.err != nil:
		return nil, http.StatusInternalServerError, fmt.Errorf("storing upload: %w", sink.err)
	case errors.As(err, &tooBig):
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("upload exceeds %d MiB", maxWorktreeBytes>>20)
	case errors.As(err, &netErr) && netErr.Timeout():
		return nil, http.StatusRequestTimeout, errors.New("upload took too long")
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("reading upload: %w", err)
	}
}

// fileSink tells a failed disk write apart from a failed network read.
type fileSink struct {
	f   *os.File
	err error
}

func (s *fileSink) Write(p []byte) (int, error) {
	n, err := s.f.Write(p)
	if err != nil {
		s.err = err
	}
	return n, err
}

func (s *Server) writeDiff(ctx context.Context, w http.ResponseWriter, rev gitrepo.Rev, names []string) {
	fleet, err := s.fleetNodes(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	nodes, err := s.diffTargets(ctx, rev, fleet)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// A node is its map key: a JSON "name" must not relabel or re-pair it.
	fleet, nodes = keyedByName(fleet), keyedByName(nodes)
	targets, err := selectNodes(nodes, names)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	results := forEachNode(s.cfg.EvalConcurrency, targets, func(target config.NodeConfig) protocol.DiffNodeResult {
		res := protocol.DiffNodeResult{
			Node:     target.Name,
			System:   target.System,
			Platform: target.Platform,
		}
		ev, err := s.nixRunner.EvalToplevel(ctx, rev.FlakeRef, target.FlakeAttr)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.TargetPath = ev.OutPath
		res.DrvPath = ev.DrvPath
		node, ok := fleet[target.Name]
		if !ok {
			res.New = true
			return res
		}

		st, err := s.agents.Status(ctx, node)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.CurrentSystem = st.CurrentSystem
		res.Changed = st.CurrentSystem != ev.OutPath
		if res.Changed && st.CurrentSystem != "" {
			if diff, err := s.agents.DiffPaths(ctx, node, st.CurrentSystem, ev.OutPath); err == nil {
				res.Diff = diff
			}
		}
		return res
	})

	protocol.WriteJSON(w, http.StatusOK, protocol.DiffResponse{Rev: rev.SHA, Nodes: results})
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	s.inFlightDeploys.Add(1)
	defer s.inFlightDeploys.Add(-1)

	var req protocol.DeployRequest
	if err := protocol.DecodeJSON(r, &req, true); err != nil {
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
	s.Deploy(r.Context(), req, caller, func(ev protocol.Event) {
		ev.Timestamp = time.Now().UTC()
		_ = nw.Write(ev)
	})
}

// Deploy runs a fleet deploy, streaming progress to send. It always ends with
// a PhaseDone event whose status is "ok" or "failed". Calls to send never overlap.
func (s *Server) Deploy(ctx context.Context, req protocol.DeployRequest, caller string, send func(protocol.Event)) {
	var mu sync.Mutex
	emit := func(ev protocol.Event) {
		mu.Lock()
		defer mu.Unlock()
		send(ev)
	}
	emit(protocol.Event{Phase: protocol.PhaseFetch, Msg: "fetching repository"})
	rev, err := s.repo.Resolve(ctx, req.Rev, s.deployBranches)
	if err != nil {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: err.Error()})
		return
	}
	sha, flakeRef := rev.SHA, rev.FlakeRef
	emit(protocol.Event{Phase: protocol.PhaseFetch, Status: "ok", Msg: fmt.Sprintf("resolved commit %s", shortSHA(sha))})

	allNodes, err := s.loadNodes(ctx, rev)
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
		if !s.deployNode(ctx, node, allNodes, sha, flakeRef, req, caller, emit) {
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

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var req protocol.RollbackRequest
	if err := protocol.DecodeJSON(r, &req, false); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if len(req.Nodes) == 0 {
		http.Error(w, "nodes list is required for rollback", http.StatusBadRequest)
		return
	}
	allNodes, err := s.fleetNodes(r.Context())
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
		rbID := "rollback-" + newDeployID()
		rbCtx, release, err := s.startNodeRun(r.Context(), n.Name, protocol.ActiveDeploy{
			DeployID:    rbID,
			Phase:       protocol.PhaseRollback,
			TriggeredBy: caller,
			StartedAt:   start.UTC(),
		}, true)
		if err != nil {
			return protocol.RollbackNodeResult{Node: n.Name, Status: "failed", Error: err.Error()}
		}
		defer release()

		resp, err := s.agents.Rollback(rbCtx, n)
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

	protocol.WriteJSON(w, http.StatusOK, protocol.RollbackResponse{Results: results})
}
