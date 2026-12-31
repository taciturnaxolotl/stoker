package coordinator

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"golang.org/x/sync/errgroup"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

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

	runCtx, release, err := s.startNodeRun(ctx, node.Name, protocol.ActiveDeploy{
		DeployID:    deployID,
		Phase:       protocol.PhaseEval,
		Rev:         sha,
		TriggeredBy: caller,
		StartedAt:   start.UTC(),
	}, req.CancelInProgress)
	if err != nil {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseEval, Status: "failed", Error: err.Error(), DurationMS: time.Since(start).Milliseconds()})
		return false
	}
	defer release()
	ctx = runCtx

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
	finish := func(phase protocol.EventPhase, status, targetPath, drvPath string, diff *protocol.ClosureDiff, errMsg string) {
		emit(protocol.Event{Node: node.Name, Phase: phase, Status: status, Error: errMsg, DurationMS: time.Since(start).Milliseconds()})
		record(status, targetPath, drvPath, diff, errMsg)
	}
	fail := func(phase protocol.EventPhase, status, targetPath, drvPath string, diff *protocol.ClosureDiff, errMsg string) bool {
		finish(phase, cmp.Or(status, "failed"), targetPath, drvPath, diff, errMsg)
		return false
	}
	skip := func(phase protocol.EventPhase) bool {
		emit(protocol.Event{Node: node.Name, Phase: phase, Status: "skipped", Msg: "unchanged", DurationMS: time.Since(start).Milliseconds()})
		return true
	}

	emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseEval, Msg: "evaluating " + node.FlakeAttr})

	var (
		evalRes   nix.EvalResult
		status    *protocol.AgentStatusResponse
		statusErr error
	)
	eg, egctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		res, err := s.nixRunner.EvalToplevel(egctx, flakeRef, node.FlakeAttr)
		if errors.Is(err, nix.ErrNoLocalEval) {
			return nil
		}
		evalRes = res
		return err
	})
	eg.Go(func() error {
		status, statusErr = s.agents.Status(egctx, node)
		return statusErr
	})
	if err := eg.Wait(); err != nil {
		// A box that is down misses this deploy, not the fleet; the next one catches it up.
		if statusErr != nil && errors.Is(err, statusErr) && ctx.Err() == nil && protocol.IsUnreachable(statusErr) {
			finish(protocol.PhaseEval, "offline", "", "", nil, statusErr.Error())
			return true
		}
		return fail(protocol.PhaseEval, "failed", "", "", nil, err.Error())
	}

	// Without a local evaluator the target is only known once the agent builds it.
	targetKnown := evalRes.OutPath != ""
	if targetKnown {
		if !req.Force && status.CurrentSystem == evalRes.OutPath {
			return skip(protocol.PhaseEval)
		}
	}

	if req.DryRun {
		if !targetKnown {
			return fail(protocol.PhaseEval, "failed", "", "", nil, "dry-run needs a local evaluator; this deploy has none")
		}
		emit(protocol.Event{
			Node:       node.Name,
			Phase:      protocol.PhaseEval,
			Status:     "dry_run",
			Msg:        fmt.Sprintf("would deploy %s", evalRes.OutPath),
			DurationMS: time.Since(start).Milliseconds(),
		})
		return true
	}

	if targetKnown {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseEval, Status: protocol.StatusChanged, Msg: fmt.Sprintf("drv changed: %s", filepath.Base(evalRes.OutPath))})
	}

	s.setNodePhase(node.Name, deployID, protocol.PhaseRoute)
	builder, routeReason, err := s.chooseBuilder(ctx, node, allNodes, flakeRef)
	if err != nil {
		return fail(protocol.PhaseRoute, "failed", evalRes.OutPath, evalRes.DrvPath, nil, err.Error())
	}
	emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseRoute, Msg: fmt.Sprintf("building on %s (%s)", builder.Name, routeReason), PrevRev: status.LastRev})

	s.setNodePhase(node.Name, deployID, protocol.PhaseBuild)
	offloaded := builder.Name != node.Name
	outPath, builtDrvs, err := s.agents.Build(ctx, builder, protocol.BuildRequest{
		RepoURL:          s.cfg.RepoURL,
		Rev:              sha,
		FlakeAttr:        node.FlakeAttr,
		System:           node.System,
		PushCache:        s.cfg.PushCacheOnLocalBuild || offloaded,
		RequireCachePush: offloaded,
	}, func(ev protocol.BuildEvent) {
		emit(protocol.Event{Node: node.Name, Phase: protocol.PhaseBuild, Msg: ev.Line, Active: ev.Active, BuildStats: ev.BuildStats, Graph: ev.Graph, Log: ev.Log})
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
	if !req.Force && outPath == status.CurrentSystem {
		return skip(protocol.PhaseBuild)
	}

	s.setNodePhase(node.Name, deployID, protocol.PhaseActivate)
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

	s.setNodePhase(node.Name, deployID, protocol.PhaseConfirm)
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

	var offloadReason string
	if dryErr == nil {
		isLight, reason := nix.IsLightBuild(unbuilt, node.Budget())
		if isLight {
			return node, reason, nil
		}
		offloadReason = reason
	} else {
		offloadReason = fmt.Sprintf("dry-run failed: %v", dryErr)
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
			return fb, fmt.Sprintf("offloaded to %s (%s)", fb.Name, offloadReason), nil
		}
		if !node.LocalFallbackAllowed() {
			return config.NodeConfig{}, "", fmt.Errorf("builder_fallback %q is offline and allow_local_fallback=false", fb.Name)
		}
		return node, fmt.Sprintf("builder_fallback %s offline; falling back to local build", fb.Name), nil
	}
	return node, fmt.Sprintf("building locally (%s; no builder_fallback)", offloadReason), nil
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
			return nil, fmt.Errorf("timed out waiting for activation %s on %s (last error: %v)", deployID, node.Name, lastErr) //nolint:errorlint // lastErr may be nil; it is context, not the cause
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
