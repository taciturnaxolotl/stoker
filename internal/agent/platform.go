package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"tangled.org/dunkirk.sh/stoker/internal/nix"
)

const systemProfilePath = "/nix/var/nix/profiles/system"

// Platform abstracts OS-specific activation, rollback, and detached execution.
type Platform interface {
	Name() string
	CurrentSystem() (string, error)
	Activate(ctx context.Context, storePath string, twoStage bool, log io.Writer) error
	FinalizeBoot(ctx context.Context, storePath string, log io.Writer) error
	Rollback(ctx context.Context, previousPath string, log io.Writer) error
	SpawnDetached(ctx context.Context, unitName string, bin string, args []string, logFile string) (int, error)
	StopDetached(unitName string, pid int)
}

func NewPlatform(name string) (Platform, error) {
	switch name {
	case "nixos":
		return nixosPlatform{}, nil
	case "darwin":
		return darwinPlatform{}, nil
	default:
		return nil, fmt.Errorf("unsupported platform %q", name)
	}
}

func readCurrentSystem() (string, error) {
	resolved, err := filepath.EvalSymlinks("/run/current-system")
	if err != nil {
		return "", fmt.Errorf("resolve /run/current-system: %w", err)
	}
	return resolved, nil
}

func setSystemProfile(ctx context.Context, storePath string, log io.Writer) error {
	if err := nix.ValidateStorePath(storePath); err != nil {
		return err
	}
	return runLogged(ctx, log, "nix-env", "-p", systemProfilePath, "--set", storePath)
}

func runLogged(ctx context.Context, log io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, nix.ResolveBin(name), args...)
	cmd.Env = nix.CleanEnv()
	if log != nil {
		fmt.Fprintf(log, "$ %s %s\n", name, strings.Join(args, " "))
		cmd.Stdout = log
		cmd.Stderr = log
		return cmd.Run()
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

// --- NixOS ---

type nixosPlatform struct{}

func (nixosPlatform) Name() string                   { return "nixos" }
func (nixosPlatform) CurrentSystem() (string, error) { return readCurrentSystem() }

func runSwitchToConfig(ctx context.Context, storePath, action string, log io.Writer) error {
	if err := nix.ValidateStorePath(storePath); err != nil {
		return err
	}
	return runLogged(ctx, log, filepath.Join(storePath, "bin", "switch-to-configuration"), action)
}

func (nixosPlatform) Activate(ctx context.Context, storePath string, twoStage bool, log io.Writer) error {
	if twoStage {
		// Defer system profile + boot entry updates until /confirm succeeds.
		return runSwitchToConfig(ctx, storePath, "test", log)
	}
	if err := setSystemProfile(ctx, storePath, log); err != nil {
		return err
	}
	return runSwitchToConfig(ctx, storePath, "switch", log)
}

func (nixosPlatform) FinalizeBoot(ctx context.Context, storePath string, log io.Writer) error {
	if err := setSystemProfile(ctx, storePath, log); err != nil {
		return err
	}
	return runSwitchToConfig(ctx, storePath, "boot", log)
}

func (nixosPlatform) Rollback(ctx context.Context, previousPath string, log io.Writer) error {
	if err := setSystemProfile(ctx, previousPath, log); err != nil {
		return err
	}
	return runSwitchToConfig(ctx, previousPath, "switch", log)
}

func (nixosPlatform) SpawnDetached(ctx context.Context, unitName string, bin string, args []string, logFile string) (int, error) {
	sdArgs := []string{
		"--unit=" + unitName,
		"--collect",
		"--no-block",
		"--service-type=exec",
	}
	if logFile != "" {
		sdArgs = append(sdArgs, "--property=StandardOutput=append:"+logFile, "--property=StandardError=append:"+logFile)
	}
	sdArgs = append(sdArgs, "--", bin)
	sdArgs = append(sdArgs, args...)
	cmd := exec.CommandContext(ctx, "systemd-run", sdArgs...)
	cmd.Env = nix.CleanEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("systemd-run %s: %w: %s", unitName, err, strings.TrimSpace(string(out)))
	}
	return 0, nil
}

func (nixosPlatform) StopDetached(unitName string, pid int) {
	if unitName != "" {
		_ = exec.Command("systemctl", "stop", unitName+".service").Run()
	}
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}

// --- nix-darwin ---

type darwinPlatform struct{}

func (darwinPlatform) Name() string                   { return "darwin" }
func (darwinPlatform) CurrentSystem() (string, error) { return readCurrentSystem() }

func (darwinPlatform) Activate(ctx context.Context, storePath string, _ bool, log io.Writer) error {
	if err := setSystemProfile(ctx, storePath, log); err != nil {
		return err
	}
	return activateDarwin(ctx, storePath, log)
}

func (darwinPlatform) FinalizeBoot(_ context.Context, _ string, _ io.Writer) error {
	return nil
}

func (darwinPlatform) Rollback(ctx context.Context, previousPath string, log io.Writer) error {
	if err := setSystemProfile(ctx, previousPath, log); err != nil {
		return err
	}
	return activateDarwin(ctx, previousPath, log)
}

func activateDarwin(ctx context.Context, storePath string, log io.Writer) error {
	if err := nix.ValidateStorePath(storePath); err != nil {
		return err
	}
	activate := filepath.Join(storePath, "activate")
	if _, err := os.Stat(activate); err != nil {
		return fmt.Errorf("missing darwin activate script at %s: %w", activate, err)
	}
	if err := runLogged(ctx, log, activate); err != nil {
		return fmt.Errorf("darwin activate: %w", err)
	}
	return nil
}

func (darwinPlatform) SpawnDetached(_ context.Context, _ string, bin string, args []string, logFile string) (int, error) {
	// Requires AbandonProcessGroup=true on the stoker-agent launchd daemon so
	// restarting the agent does not kill this session leader or its children.
	cmd := exec.Command(bin, args...)
	cmd.Env = nix.CleanEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if logFile != "" {
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return 0, fmt.Errorf("open log file %s: %w", logFile, err)
		}
		defer f.Close()
		cmd.Stdout = f
		cmd.Stderr = f
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("spawn detached %s: %w", bin, err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

func (darwinPlatform) StopDetached(_ string, pid int) {
	if pid > 0 {
		// Signal the entire process group created by Setsid.
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}
