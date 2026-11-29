package agent

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const rollbackTimeout = 5 * time.Minute

// RunActivate executes the detached activation flow for the pending deploy.
func RunActivate(ctx context.Context, state *StateStore, plat Platform, nixRunner nix.Runner, selfBin string, activationTimeout time.Duration, log io.Writer) error {
	if log == nil {
		log = os.Stderr
	}

	var pending *protocol.PendingState
	if err := state.WithLock(func() error {
		var err error
		pending, err = state.ReadPending()
		return err
	}); err != nil {
		return fmt.Errorf("read pending state: %w", err)
	}
	if pending == nil {
		return fmt.Errorf("no pending state found at %s", state.PendingPath())
	}

	watchdogUnit := "stoker-watchdog-" + pending.DeployID
	watchdogArgs := []string{
		"watchdog",
		"--state-dir", state.stateDir,
		"--persist-dir", state.persistDir,
		"--platform", plat.Name(),
		"--deploy-id", pending.DeployID,
	}
	watchdogPID, err := plat.SpawnDetached(ctx, watchdogUnit, selfBin, watchdogArgs, pending.LogFile)
	if err != nil {
		return failPendingLocked(state, pending.DeployID, fmt.Errorf("arm watchdog: %w", err), log)
	}

	var active bool
	updated, err := state.UpdatePending(pending.DeployID, func(cur *protocol.PendingState) (bool, error) {
		if cur.Status != protocol.ActivationActivating {
			return false, nil
		}
		cur.WatchdogUnit = watchdogUnit
		cur.WatchdogPID = watchdogPID
		active = true
		return true, nil
	})
	if err != nil {
		plat.StopDetached(watchdogUnit, watchdogPID)
		return fmt.Errorf("record watchdog info: %w", err)
	}
	if !active || updated == nil {
		plat.StopDetached(watchdogUnit, watchdogPID)
		return nil
	}
	pending = updated

	actCtx := ctx
	var cancel context.CancelFunc
	if activationTimeout > 0 {
		actCtx, cancel = context.WithTimeout(ctx, activationTimeout)
		defer cancel()
	}

	fmt.Fprintf(log, "[stoker] realizing %s\n", pending.TargetPath)
	if err := nixRunner.Realize(actCtx, pending.TargetPath, func(line string) {
		fmt.Fprintln(log, line)
	}); err != nil {
		plat.StopDetached(watchdogUnit, watchdogPID)
		return failPendingLocked(state, pending.DeployID, fmt.Errorf("realize target: %w", err), log)
	}

	var diff *protocol.ClosureDiff
	if pending.PreviousPath != "" {
		if d, err := nixRunner.ClosureDiff(actCtx, pending.PreviousPath, pending.TargetPath); err != nil {
			fmt.Fprintf(log, "[stoker] closure diff warning: %v\n", err)
		} else {
			diff = d
		}
	}

	fmt.Fprintf(log, "[stoker] activating %s (two_stage=%v)\n", pending.TargetPath, pending.TwoStage)
	if err := plat.Activate(actCtx, pending.TargetPath, pending.TwoStage, log); err != nil {
		fmt.Fprintf(log, "[stoker] activation failed (%v), rolling back immediately to %s\n", err, pending.PreviousPath)
		plat.StopDetached(watchdogUnit, watchdogPID)
		return rollbackClaimed(state, plat, pending.DeployID, fmt.Errorf("activation failed: %w", err), diff, log)
	}

	confirmTimeout := pending.ConfirmTimeout.Duration
	if confirmTimeout <= 0 {
		confirmTimeout = 60 * time.Second
	}
	var deadline time.Time
	_, err = state.UpdatePending(pending.DeployID, func(cur *protocol.PendingState) (bool, error) {
		if cur.Status != protocol.ActivationActivating {
			return false, nil
		}
		cur.Status = protocol.ActivationAwaitingConfirm
		cur.ConfirmDeadline = time.Now().UTC().Add(confirmTimeout)
		cur.Diff = diff
		deadline = cur.ConfirmDeadline
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("write awaiting_confirm state: %w", err)
	}
	if !deadline.IsZero() {
		fmt.Fprintf(log, "[stoker] awaiting confirmation until %s\n", deadline.Format(time.RFC3339))
	}
	return nil
}

// RunWatchdog monitors pending.json for deployID and rolls back if confirm_deadline expires.
func RunWatchdog(ctx context.Context, state *StateStore, plat Platform, deployID string, pollInterval time.Duration, log io.Writer) error {
	if log == nil {
		log = os.Stderr
	}
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		var (
			done    bool
			expired *protocol.PendingState
		)
		err := state.WithLock(func() error {
			p, err := state.ReadPending()
			if err != nil {
				return err
			}
			if p == nil || p.DeployID != deployID ||
				!p.Status.IsActive() ||
				p.Status == protocol.ActivationConfirming ||
				p.Status == protocol.ActivationRollingBack {
				done = true
				return nil
			}
			if time.Now().UTC().After(p.ConfirmDeadline) {
				p.Status = protocol.ActivationRollingBack
				if err := state.WritePending(p); err != nil {
					return err
				}
				expired = p
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(log, "[stoker-watchdog] state lock/read error: %v\n", err)
		}
		if done {
			return nil
		}
		if expired != nil {
			fmt.Fprintf(log, "[stoker-watchdog] deadline %s expired for deploy %s; stopping activator and rolling back to %s\n",
				expired.ConfirmDeadline.Format(time.RFC3339), deployID, expired.PreviousPath)
			plat.StopDetached(expired.ActivatorUnit, expired.ActivatorPID)
			return finishRollback(state, plat, expired,
				fmt.Errorf("confirmation deadline expired (%s)", expired.ConfirmDeadline.Format(time.RFC3339)),
				log)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func failPendingLocked(state *StateStore, deployID string, cause error, log io.Writer) error {
	fmt.Fprintf(log, "[stoker] deploy %s failed before switch: %v\n", deployID, cause)
	_ = state.WithLock(func() error {
		cur, err := state.ReadPending()
		if err != nil || cur == nil || cur.DeployID != deployID {
			return err
		}
		return state.FinishPending(cur, protocol.ActivationFailed, cause.Error())
	})
	return cause
}

func rollbackClaimed(state *StateStore, plat Platform, deployID string, cause error, diff *protocol.ClosureDiff, log io.Writer) error {
	var claimed *protocol.PendingState
	_, _ = state.UpdatePending(deployID, func(cur *protocol.PendingState) (bool, error) {
		if cur.Status == protocol.ActivationRollingBack || cur.Status == protocol.ActivationConfirming {
			return false, nil
		}
		cur.Status = protocol.ActivationRollingBack
		if diff != nil {
			cur.Diff = diff
		}
		claimed = cur
		return true, nil
	})
	if claimed == nil {
		return cause
	}
	return finishRollback(state, plat, claimed, cause, log)
}

func finishRollback(state *StateStore, plat Platform, pending *protocol.PendingState, cause error, log io.Writer) error {
	rbCtx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()

	var rbErr error
	if pending.PreviousPath != "" {
		rbErr = plat.Rollback(rbCtx, pending.PreviousPath, log)
	}
	errMsg := cause.Error()
	finalStatus := protocol.ActivationRolledBack
	if rbErr != nil {
		finalStatus = protocol.ActivationFailed
		errMsg = fmt.Sprintf("%s (rollback error: %v)", errMsg, rbErr)
		fmt.Fprintf(log, "[stoker] rollback error: %v\n", rbErr)
	} else {
		fmt.Fprintf(log, "[stoker] rolled back cleanly to %s\n", pending.PreviousPath)
	}

	_ = state.WithLock(func() error {
		return state.FinishPending(pending, finalStatus, errMsg)
	})
	if rbErr != nil {
		return fmt.Errorf("%w; rollback failed: %v", cause, rbErr)
	}
	return cause
}
