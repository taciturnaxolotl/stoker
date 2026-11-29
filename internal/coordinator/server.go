package coordinator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
	FetchAndResolve(ctx context.Context, rev string) (sha string, flakeRef string, err error)
	ResolveLocal(ctx context.Context, rev string) (sha string, err error)
	ReadFileAt(ctx context.Context, sha, relPath string) ([]byte, error)
}

// Server serves the stoker coordinator HTTP API and orchestrates fleet deploys.
type Server struct {
	cfg          *config.CoordinatorConfig
	version      string
	authz        *auth.Authorizer
	repo         RepoFetcher
	nixRunner    nix.Runner
	agents       *AgentClient
	healthClient *http.Client
	history      *HistoryStore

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
	history := opts.History
	if history == nil {
		history = NewHistoryStore(filepath.Join(cfg.StateDir, "history.jsonl"), cfg.HistoryLimit)
	}
	return &Server{
		cfg:          cfg,
		version:      opts.Version,
		authz:        authz,
		repo:         repo,
		nixRunner:    nixRunner,
		agents:       agents,
		healthClient: healthClient,
		history:      history,
		active:       make(map[string]*activeNodeRun),
		pollInterval: poll,
	}, nil
}

// PassthroughRepo hands the rev straight to agents, which fetch it themselves.
type PassthroughRepo struct{}

func (PassthroughRepo) FetchAndResolve(_ context.Context, rev string) (string, string, error) {
	if rev == "" {
		return "", "", errors.New("no local checkout to resolve a default branch; pass an explicit rev")
	}
	return rev, "", nil
}

func (PassthroughRepo) ResolveLocal(context.Context, string) (string, error) {
	return "", errors.New("no local checkout")
}

func (PassthroughRepo) ReadFileAt(context.Context, string, string) ([]byte, error) {
	return nil, errors.New("no local checkout")
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		protocol.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
	})
	mux.Handle("GET /status", s.authz.WrapFunc(auth.AccessRead, s.handleStatus))
	mux.Handle("GET /history", s.authz.WrapFunc(auth.AccessRead, s.handleHistory))
	mux.Handle("POST /diff", s.authz.WrapFunc(auth.AccessRead, s.handleDiff))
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

	protocol.WriteJSON(w, http.StatusOK, protocol.DiffResponse{Rev: sha, Nodes: results})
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

// Deploy runs a fleet deploy, streaming progress to emit. It always ends with
// a PhaseDone event whose status is "ok" or "failed".
func (s *Server) Deploy(ctx context.Context, req protocol.DeployRequest, caller string, emit func(protocol.Event)) {
	emit(protocol.Event{Phase: protocol.PhaseFetch, Msg: "fetching repository"})
	sha, flakeRef, err := s.repo.FetchAndResolve(ctx, req.Rev)
	if err != nil {
		emit(protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: err.Error()})
		return
	}
	emit(protocol.Event{Phase: protocol.PhaseFetch, Status: "ok", Msg: fmt.Sprintf("resolved commit %s", shortSHA(sha))})

	allNodes, err := s.loadNodes(ctx, sha)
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
