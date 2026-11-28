package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/auth"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// Server serves the stoker agent HTTP API.
type Server struct {
	cfg       *config.AgentConfig
	authz     *auth.Authorizer
	state     *StateStore
	plat      Platform
	nixRunner nix.Runner
	startedAt time.Time
	selfBin   string
	repoMu    sync.Mutex // serializes git fetches against cfg.RepoDir
}

type ServerOptions struct {
	Platform  Platform
	NixRunner nix.Runner
	WhoIs     auth.WhoIsClient
	SelfBin   string
}

func NewServer(cfg *config.AgentConfig, opts ServerOptions) (*Server, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	authz, err := auth.NewAuthorizer(cfg.Auth, opts.WhoIs)
	if err != nil {
		return nil, err
	}
	plat := opts.Platform
	if plat == nil {
		plat, err = NewPlatform(cfg.Platform)
		if err != nil {
			return nil, err
		}
	}
	nixRunner := opts.NixRunner
	if nixRunner == nil {
		nixRunner = nix.NewCLIRunner()
	}
	selfBin := opts.SelfBin
	if selfBin == "" {
		selfBin = cfg.BinaryPath
	}
	if selfBin == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		selfBin = exe
	}
	state := NewStateStore(cfg.StateDir, cfg.PersistDir)
	if err := state.EnsureDirs(); err != nil {
		return nil, err
	}
	return &Server{
		cfg:       cfg,
		authz:     authz,
		state:     state,
		plat:      plat,
		nixRunner: nixRunner,
		startedAt: time.Now(),
		selfBin:   selfBin,
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /health", http.HandlerFunc(s.handleHealth))
	mux.Handle("GET /status", s.authz.WrapFunc(auth.AccessRead, s.handleStatus))
	mux.Handle("POST /build", s.authz.WrapFunc(auth.AccessWrite, s.handleBuild))
	mux.Handle("POST /activate", s.authz.WrapFunc(auth.AccessWrite, s.handleActivate))
	mux.Handle("GET /activation/{id}", s.authz.WrapFunc(auth.AccessRead, s.handleActivationState))
	mux.Handle("POST /confirm/{id}", s.authz.WrapFunc(auth.AccessWrite, s.handleConfirm))
	mux.Handle("POST /rollback", s.authz.WrapFunc(auth.AccessWrite, s.handleRollback))
	mux.Handle("POST /diff", s.authz.WrapFunc(auth.AccessRead, s.handleDiff))
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	hostname, _ := os.Hostname()
	current, _ := s.plat.CurrentSystem()
	pending, _ := s.state.ReadPending()
	last, _ := s.state.ReadLastResult()

	resp := protocol.AgentStatusResponse{
		Hostname:      hostname,
		System:        s.cfg.System,
		Platform:      s.cfg.Platform,
		CurrentSystem: current,
		Pending:       pending,
		Locked:        pending != nil && isActiveStatus(pending.Status),
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
	}
	if pending != nil && isActiveStatus(pending.Status) {
		resp.ActiveDeploy = pending.DeployID
	}
	if last != nil && last.Status == protocol.ActivationConfirmed {
		resp.LastDrv = last.DrvPath
		resp.LastRev = last.Rev
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBuild(w http.ResponseWriter, r *http.Request) {
	var req protocol.BuildRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if req.DrvPath == "" && (req.RepoURL == "" || req.FlakeAttr == "") {
		http.Error(w, "either drv_path or (repo_url + flake_attr) is required", http.StatusBadRequest)
		return
	}
	if req.DrvPath != "" {
		if err := nix.ValidateDrvPath(req.DrvPath); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	nw := protocol.NewNDJSONWriter(w)
	emit := func(ev protocol.BuildEvent) {
		ev.Timestamp = time.Now().UTC()
		_ = nw.Write(ev)
	}

	var flakeRef string
	if req.DrvPath == "" {
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: fmt.Sprintf("fetching %s @ %s", req.RepoURL, req.Rev)})
		s.repoMu.Lock()
		repo := gitrepo.New(req.RepoURL, s.cfg.RepoDir, "", []string{"*"})
		_, ref, err := repo.FetchAndResolve(r.Context(), req.Rev)
		s.repoMu.Unlock()
		if err != nil {
			emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: err.Error()})
			return
		}
		flakeRef = ref
	}

	outPath, builtDrvs, err := s.nixRunner.Build(r.Context(), flakeRef, req.FlakeAttr, req.DrvPath, func(line string) {
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: line})
	})
	if err != nil {
		emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: err.Error()})
		return
	}

	if req.RequireCachePush {
		if len(s.cfg.CachePushCmd) == 0 {
			emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: "offloaded build requires cache_push_cmd on builder agent, but none is configured"})
			return
		}
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: fmt.Sprintf("pushing %s to binary cache", outPath)})
		if err := s.nixRunner.PushCache(r.Context(), s.cfg.CachePushCmd, outPath); err != nil {
			emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: fmt.Sprintf("cache push failed: %v", err)})
			return
		}
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: "cache push complete"})
	} else if req.PushCache && len(s.cfg.CachePushCmd) > 0 {
		go func(p string) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_ = s.nixRunner.PushCache(ctx, s.cfg.CachePushCmd, p)
		}(outPath)
	}

	emit(protocol.BuildEvent{
		Type:      protocol.BuildEventResult,
		OutPath:   outPath,
		DrvPath:   req.DrvPath,
		BuiltDrvs: builtDrvs,
	})
}

func (s *Server) handleActivate(w http.ResponseWriter, r *http.Request) {
	var req protocol.ActivateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	if err := ValidateDeployID(req.DeployID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := nix.ValidateStorePath(req.TargetPath); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.DrvPath != "" {
		if err := nix.ValidateDrvPath(req.DrvPath); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	confirmTimeout := s.cfg.ConfirmTimeout.Duration
	if req.ConfirmTimeout.Duration > 0 {
		confirmTimeout = req.ConfirmTimeout.Duration
	} else if req.ConfirmTimeout.Duration < 0 {
		http.Error(w, "invalid confirm_timeout", http.StatusBadRequest)
		return
	}

	twoStage := s.cfg.UseTwoStage()
	if req.TwoStage != nil && s.cfg.Platform == "nixos" {
		twoStage = *req.TwoStage
	}

	var (
		conflictID string
		prevPath   string
		spawnErr   error
	)
	err := s.state.WithLock(func() error {
		existing, err := s.state.ReadPending()
		if err != nil {
			return fmt.Errorf("read pending state: %w", err)
		}
		if existing != nil && isActiveStatus(existing.Status) {
			conflictID = existing.DeployID
			return nil
		}

		prevPath, err = s.plat.CurrentSystem()
		if err != nil {
			return fmt.Errorf("resolve current system: %w", err)
		}

		now := time.Now().UTC()
		logFile := s.state.LogPath(req.DeployID)
		unitName := "stoker-activate-" + req.DeployID
		pending := &protocol.PendingState{
			DeployID:        req.DeployID,
			PreviousPath:    prevPath,
			TargetPath:      req.TargetPath,
			DrvPath:         req.DrvPath,
			Rev:             req.Rev,
			Platform:        s.cfg.Platform,
			TwoStage:        twoStage,
			ConfirmTimeout:  protocol.Duration{Duration: confirmTimeout},
			StartedAt:       now,
			ConfirmDeadline: now.Add(s.cfg.ActivationTimeout.Duration + confirmTimeout),
			Status:          protocol.ActivationActivating,
			ActivatorUnit:   unitName,
			LogFile:         logFile,
		}
		if err := s.state.WritePending(pending); err != nil {
			return fmt.Errorf("write pending state: %w", err)
		}

		args := []string{
			"activate-worker",
			"--state-dir", s.cfg.StateDir,
			"--persist-dir", s.cfg.PersistDir,
			"--platform", s.cfg.Platform,
			"--activation-timeout", s.cfg.ActivationTimeout.Duration.String(),
			"--self-bin", s.selfBin,
		}
		pid, err := s.plat.SpawnDetached(r.Context(), unitName, s.selfBin, args, logFile)
		if err != nil {
			_ = s.state.RemovePending()
			spawnErr = err
			return nil
		}
		if pid > 0 {
			pending.ActivatorPID = pid
			_ = s.state.WritePending(pending)
		}
		return nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if conflictID != "" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":         "activation already in progress",
			"active_deploy": conflictID,
		})
		return
	}
	if spawnErr != nil {
		http.Error(w, fmt.Sprintf("spawn detached activator: %v", spawnErr), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusAccepted, protocol.ActivateResponse{
		DeployID:     req.DeployID,
		Status:       protocol.ActivationActivating,
		PreviousPath: prevPath,
		TargetPath:   req.TargetPath,
	})
}

func (s *Server) handleActivationState(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := ValidateDeployID(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	pending, err := s.state.ReadPending()
	if err != nil {
		http.Error(w, fmt.Sprintf("read pending: %v", err), http.StatusInternalServerError)
		return
	}
	if pending != nil && pending.DeployID == id {
		deadline := pending.ConfirmDeadline
		writeJSON(w, http.StatusOK, protocol.ActivationStateResponse{
			DeployID:        pending.DeployID,
			Status:          pending.Status,
			PreviousPath:    pending.PreviousPath,
			TargetPath:      pending.TargetPath,
			ConfirmDeadline: &deadline,
			Error:           pending.Error,
			LogTail:         s.state.ReadLogTail(pending.LogFile, 16*1024),
			Diff:            pending.Diff,
		})
		return
	}

	last, err := s.state.ReadLastResult()
	if err != nil {
		http.Error(w, fmt.Sprintf("read last result: %v", err), http.StatusInternalServerError)
		return
	}
	if last != nil && last.DeployID == id {
		writeJSON(w, http.StatusOK, protocol.ActivationStateResponse{
			DeployID:     last.DeployID,
			Status:       last.Status,
			PreviousPath: last.PreviousPath,
			TargetPath:   last.TargetPath,
			Error:        last.Error,
			LogTail:      s.state.ReadLogTail(s.state.LogPath(id), 16*1024),
			Diff:         last.Diff,
		})
		return
	}

	http.Error(w, "activation not found", http.StatusNotFound)
}

func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := ValidateDeployID(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var (
		claimed          *protocol.PendingState
		alreadyConfirmed bool
		conflictErr      error
	)
	err := s.state.WithLock(func() error {
		pending, err := s.state.ReadPending()
		if err != nil {
			return fmt.Errorf("read pending: %w", err)
		}
		if err := ValidateConfirmable(pending, id); err != nil {
			if last, _ := s.state.ReadLastResult(); last != nil && last.DeployID == id && last.Status == protocol.ActivationConfirmed {
				alreadyConfirmed = true
				return nil
			}
			conflictErr = err
			return nil
		}
		// Atomically claim confirmation so the watchdog immediately disarms and
		// cannot race into rollback while FinalizeBoot runs.
		pending.Status = protocol.ActivationConfirming
		if err := s.state.WritePending(pending); err != nil {
			return fmt.Errorf("write confirming state: %w", err)
		}
		claimed = pending
		return nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if alreadyConfirmed {
		writeJSON(w, http.StatusOK, protocol.ConfirmResponse{DeployID: id, Status: protocol.ActivationConfirmed})
		return
	}
	if conflictErr != nil {
		http.Error(w, conflictErr.Error(), http.StatusConflict)
		return
	}

	s.plat.StopDetached(claimed.WatchdogUnit, claimed.WatchdogPID)

	// Detach from HTTP request cancellation so a client disconnect cannot
	// SIGKILL switch-to-configuration boot mid-execution.
	bootCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.cfg.ActivationTimeout.Duration)
	defer cancel()

	if claimed.TwoStage {
		if err := s.plat.FinalizeBoot(bootCtx, claimed.TargetPath, nil); err != nil {
			_ = s.state.WithLock(func() error {
				return s.state.FinishPending(claimed, protocol.ActivationFailed, fmt.Sprintf("finalize boot: %v", err))
			})
			http.Error(w, fmt.Sprintf("finalize boot entry: %v", err), http.StatusInternalServerError)
			return
		}
	}

	if err := s.state.WithLock(func() error {
		return s.state.FinishPending(claimed, protocol.ActivationConfirmed, "")
	}); err != nil {
		http.Error(w, fmt.Sprintf("finalize state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, protocol.ConfirmResponse{
		DeployID: id,
		Status:   protocol.ActivationConfirmed,
	})
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var (
		previousPath string
		claimed      *protocol.PendingState
		conflictMsg  string
	)
	err := s.state.WithLock(func() error {
		pending, err := s.state.ReadPending()
		if err != nil {
			return err
		}
		if pending != nil {
			if pending.Status == protocol.ActivationRollingBack || pending.Status == protocol.ActivationConfirming {
				conflictMsg = fmt.Sprintf("activation %s is already %s", pending.DeployID, pending.Status)
				return nil
			}
			pending.Status = protocol.ActivationRollingBack
			if err := s.state.WritePending(pending); err != nil {
				return err
			}
			claimed = pending
			previousPath = pending.PreviousPath
			return nil
		}
		if last, _ := s.state.ReadLastResult(); last != nil {
			previousPath = last.PreviousPath
		}
		return nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if conflictMsg != "" {
		http.Error(w, conflictMsg, http.StatusConflict)
		return
	}
	if previousPath == "" {
		http.Error(w, "no previous generation recorded to roll back to", http.StatusConflict)
		return
	}

	if claimed != nil {
		s.plat.StopDetached(claimed.WatchdogUnit, claimed.WatchdogPID)
		s.plat.StopDetached(claimed.ActivatorUnit, claimed.ActivatorPID)
	}

	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.cfg.ActivationTimeout.Duration)
	defer cancel()

	if err := s.plat.Rollback(rbCtx, previousPath, nil); err != nil {
		_ = s.state.WithLock(func() error {
			if claimed != nil {
				return s.state.FinishPending(claimed, protocol.ActivationFailed, fmt.Sprintf("manual rollback failed: %v", err))
			}
			return nil
		})
		writeJSON(w, http.StatusInternalServerError, protocol.AgentRollbackResponse{
			Status:       "failed",
			PreviousPath: previousPath,
			Error:        err.Error(),
		})
		return
	}

	_ = s.state.WithLock(func() error {
		if claimed != nil {
			return s.state.FinishPending(claimed, protocol.ActivationRolledBack, "manual rollback")
		}
		return s.state.WriteLastResult(&LastResult{
			DeployID:     "manual-rollback",
			Status:       protocol.ActivationRolledBack,
			PreviousPath: previousPath,
			TargetPath:   previousPath,
			FinishedAt:   time.Now().UTC(),
		})
	})

	writeJSON(w, http.StatusOK, protocol.AgentRollbackResponse{
		Status:       "rolled_back",
		PreviousPath: previousPath,
	})
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	var req protocol.DiffPathsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	diff, err := s.nixRunner.ClosureDiff(r.Context(), req.FromPath, req.ToPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, diff)
}

func isActiveStatus(st protocol.ActivationStatus) bool {
	return st == protocol.ActivationActivating ||
		st == protocol.ActivationAwaitingConfirm ||
		st == protocol.ActivationConfirming ||
		st == protocol.ActivationRollingBack
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
