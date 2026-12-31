package agent

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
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
	version   string
	authz     *auth.Authorizer
	state     *StateStore
	plat      Platform
	nixRunner nix.Runner
	repo      *gitrepo.Repo
	pusher    *cachePusher
	startedAt time.Time
	selfBin   string
}

type ServerOptions struct {
	Version   string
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
		r := nix.NewCLIRunner()
		r.BuildTimes = nix.LoadBuildTimes(filepath.Join(cfg.PersistDir, "build-times.json"))
		nixRunner = r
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
		version:   opts.Version,
		authz:     authz,
		state:     state,
		plat:      plat,
		nixRunner: nixRunner,
		repo:      gitrepo.New("", cfg.RepoDir, ""),
		pusher: newCachePusher(state.QueuedPushPath(), func(ctx context.Context, storePath string) error {
			return nixRunner.PushCache(ctx, cfg.CachePushCmd, storePath)
		}),
		startedAt: time.Now(),
		selfBin:   selfBin,
	}, nil
}

// PushQueued uploads builds to the cache in the background until ctx ends.
func (s *Server) PushQueued(ctx context.Context, logger *log.Logger) {
	if len(s.cfg.CachePushCmd) > 0 {
		s.pusher.Run(ctx, logger)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		protocol.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
	})
	mux.Handle("GET /status", s.authz.WrapFunc(auth.AccessRead, s.handleStatus))
	mux.Handle("POST /build", s.authz.WrapFunc(auth.AccessWrite, s.handleBuild))
	mux.Handle("POST /activate", s.authz.WrapFunc(auth.AccessWrite, s.handleActivate))
	mux.Handle("GET /activation/{id}", s.authz.WrapFunc(auth.AccessRead, s.handleActivationState))
	mux.Handle("POST /confirm/{id}", s.authz.WrapFunc(auth.AccessWrite, s.handleConfirm))
	mux.Handle("POST /rollback", s.authz.WrapFunc(auth.AccessWrite, s.handleRollback))
	mux.Handle("POST /diff", s.authz.WrapFunc(auth.AccessRead, s.handleDiff))
	return mux
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	hostname, _ := os.Hostname()
	current, err := s.plat.CurrentSystem()
	if err != nil {
		http.Error(w, fmt.Sprintf("resolve current system: %v", err), http.StatusInternalServerError)
		return
	}
	pending, err := s.state.ReadPending()
	if err != nil {
		http.Error(w, fmt.Sprintf("read pending state: %v", err), http.StatusInternalServerError)
		return
	}
	last, _ := s.state.ReadLastResult()

	locked := pending != nil && pending.Status.IsActive()
	resp := protocol.AgentStatusResponse{
		Hostname:      hostname,
		System:        s.cfg.System,
		Platform:      s.cfg.Platform,
		CurrentSystem: current,
		Pending:       pending,
		Locked:        locked,
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
	}
	if locked {
		resp.ActiveDeploy = pending.DeployID
	}
	if last != nil && last.Status == protocol.ActivationConfirmed {
		resp.LastDrv = last.DrvPath
		resp.LastRev = last.Rev
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBuild(w http.ResponseWriter, r *http.Request) {
	var req protocol.BuildRequest
	if err := protocol.DecodeJSON(r, &req, false); err != nil {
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
	if req.RequireCachePush && len(s.cfg.CachePushCmd) == 0 {
		http.Error(w, "offloaded build requires cache_push_cmd on builder agent, but none is configured", http.StatusPreconditionFailed)
		return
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
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: fmt.Sprintf("fetching %s @ %.7s", strings.TrimSuffix(path.Base(req.RepoURL), ".git"), req.Rev)})
		rev, err := s.repo.FetchURL(r.Context(), req.RepoURL, req.Rev)
		if err != nil {
			emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: err.Error()})
			return
		}
		flakeRef = rev.FlakeRef
	}

	outPath, builtDrvs, err := s.nixRunner.Build(r.Context(), flakeRef, req.FlakeAttr, req.DrvPath, func(ev nix.BuildProgress) {
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: ev.Line, Active: ev.Active, BuildStats: ev.Stats, Graph: ev.Graph, Log: ev.Log})
	})
	if err != nil {
		emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: err.Error()})
		return
	}

	if req.RequireCachePush {
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: fmt.Sprintf("pushing %s to binary cache", outPath)})
		if err := s.nixRunner.PushCache(r.Context(), s.cfg.CachePushCmd, outPath); err != nil {
			emit(protocol.BuildEvent{Type: protocol.BuildEventError, Error: fmt.Sprintf("cache push failed: %v", err)})
			return
		}
		emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: "cache push complete"})
	} else if req.PushCache && len(s.cfg.CachePushCmd) > 0 {
		if err := s.pusher.Queue(outPath); err != nil {
			emit(protocol.BuildEvent{Type: protocol.BuildEventLog, Line: fmt.Sprintf("warning: cache push not queued: %v", err)})
		}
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
	if err := protocol.DecodeJSON(r, &req, false); err != nil {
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
		if existing != nil && existing.Status.IsActive() {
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
			"--activation-timeout", s.cfg.ActivationTimeout.String(),
			"--self-bin", s.selfBin,
		}
		pid, err := s.plat.SpawnDetached(r.Context(), unitName, s.selfBin, args, logFile)
		if err != nil {
			_ = s.state.RemovePending()
			spawnErr = err
			return nil //nolint:nilerr // reported via spawnErr after the lock is released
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
		protocol.WriteJSON(w, http.StatusConflict, map[string]string{
			"error":         "activation already in progress",
			"active_deploy": conflictID,
		})
		return
	}
	if spawnErr != nil {
		http.Error(w, fmt.Sprintf("spawn detached activator: %v", spawnErr), http.StatusInternalServerError)
		return
	}

	protocol.WriteJSON(w, http.StatusAccepted, protocol.ActivateResponse{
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
		protocol.WriteJSON(w, http.StatusOK, protocol.ActivationStateResponse{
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
		protocol.WriteJSON(w, http.StatusOK, protocol.ActivationStateResponse{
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
		protocol.WriteJSON(w, http.StatusOK, protocol.ConfirmResponse{DeployID: id, Status: protocol.ActivationConfirmed})
		return
	}
	if conflictErr != nil {
		http.Error(w, conflictErr.Error(), http.StatusConflict)
		return
	}

	s.plat.StopDetached(claimed.WatchdogUnit, claimed.WatchdogPID)

	// Detach from HTTP cancellation so a client disconnect never SIGKILLs boot finalization.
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

	protocol.WriteJSON(w, http.StatusOK, protocol.ConfirmResponse{
		DeployID: id,
		Status:   protocol.ActivationConfirmed,
	})
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	var (
		targetPath  string
		claimed     *protocol.PendingState
		conflictMsg string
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
			targetPath = pending.PreviousPath
			return nil
		}

		last, _ := s.state.ReadLastResult()
		if last == nil || last.PreviousPath == "" {
			return nil
		}
		current, err := s.plat.CurrentSystem()
		if err != nil {
			return fmt.Errorf("resolve current system: %w", err)
		}
		// Write a synthetic pending record so manual rollbacks hold the exact same lock.
		synthetic := &protocol.PendingState{
			DeployID:     "manual-rollback",
			PreviousPath: current,
			TargetPath:   last.PreviousPath,
			Platform:     s.cfg.Platform,
			StartedAt:    time.Now().UTC(),
			Status:       protocol.ActivationRollingBack,
		}
		if err := s.state.WritePending(synthetic); err != nil {
			return err
		}
		claimed = synthetic
		targetPath = last.PreviousPath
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
	if targetPath == "" || claimed == nil {
		http.Error(w, "no previous generation recorded to roll back to", http.StatusConflict)
		return
	}

	s.plat.StopDetached(claimed.WatchdogUnit, claimed.WatchdogPID)
	s.plat.StopDetached(claimed.ActivatorUnit, claimed.ActivatorPID)

	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.cfg.ActivationTimeout.Duration)
	defer cancel()

	if err := s.plat.Rollback(rbCtx, targetPath, nil); err != nil {
		_ = s.state.WithLock(func() error {
			return s.state.FinishPending(claimed, protocol.ActivationFailed, fmt.Sprintf("manual rollback failed: %v", err))
		})
		protocol.WriteJSON(w, http.StatusInternalServerError, protocol.AgentRollbackResponse{
			Status:       "failed",
			PreviousPath: targetPath,
			Error:        err.Error(),
		})
		return
	}

	_ = s.state.WithLock(func() error {
		return s.state.FinishPending(claimed, protocol.ActivationRolledBack, "manual rollback")
	})

	protocol.WriteJSON(w, http.StatusOK, protocol.AgentRollbackResponse{
		Status:       "rolled_back",
		PreviousPath: targetPath,
	})
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	var req protocol.DiffPathsRequest
	if err := protocol.DecodeJSON(r, &req, false); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	diff, err := s.nixRunner.ClosureDiff(r.Context(), req.FromPath, req.ToPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, diff)
}
