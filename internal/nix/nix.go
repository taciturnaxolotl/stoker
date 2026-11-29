package nix

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// StorePathPattern matches valid Nix store paths: /nix/store/<32-char nixbase32>-<name>.
var StorePathPattern = regexp.MustCompile(`^/nix/store/[0-9a-df-np-sv-z]{32}-[A-Za-z0-9+_?=.][A-Za-z0-9+_?.=-]*$`)

var nixExtraFlags = []string{"--extra-experimental-features", "nix-command flakes"}

// ValidateStorePath ensures p is a clean, valid /nix/store/... path with no traversal.
func ValidateStorePath(p string) error {
	if p == "" {
		return errors.New("empty store path")
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("non-canonical store path %q", p)
	}
	if !StorePathPattern.MatchString(p) {
		return fmt.Errorf("invalid nix store path %q", p)
	}
	return nil
}

// ValidateDrvPath ensures p is a valid .drv store path.
func ValidateDrvPath(p string) error {
	if err := ValidateStorePath(p); err != nil {
		return err
	}
	if !strings.HasSuffix(p, ".drv") {
		return fmt.Errorf("not a derivation path: %q", p)
	}
	return nil
}

// ToplevelTarget returns the flake installable for a node's system toplevel.
// If flakeAttr already specifies a concrete toplevel path, it is used verbatim.
func ToplevelTarget(flakeRef, flakeAttr string) string {
	if strings.HasSuffix(flakeAttr, ".toplevel") || strings.Contains(flakeAttr, ".system.build.") {
		return fmt.Sprintf("%s#%s", flakeRef, flakeAttr)
	}
	return fmt.Sprintf("%s#%s.config.system.build.toplevel", flakeRef, flakeAttr)
}

// CleanEnv returns an environment suitable for running Nix tools as root on
// both NixOS and nix-darwin (including Determinate Nix).
func CleanEnv() []string {
	pathParts := []string{
		"/run/current-system/sw/bin",
		"/nix/var/nix/profiles/default/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}
	if cur := os.Getenv("PATH"); cur != "" {
		pathParts = append(pathParts, cur)
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	foundPath := false
	foundHome := false
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "PATH="):
			out = append(out, "PATH="+strings.Join(pathParts, ":"))
			foundPath = true
		case strings.HasPrefix(kv, "HOME="):
			if strings.TrimPrefix(kv, "HOME=") != "" {
				out = append(out, kv)
				foundHome = true
			}
		default:
			out = append(out, kv)
		}
	}
	if !foundPath {
		out = append(out, "PATH="+strings.Join(pathParts, ":"))
	}
	if !foundHome {
		out = append(out, "HOME=/root")
	}
	return out
}

// ResolveBin finds a tool on the CleanEnv PATH. exec.Command resolves
// bare names against the parent's PATH, and units started by systemd-run on
// NixOS have no Nix on theirs, so plain "nix" would fail there.
func ResolveBin(name string) string {
	if strings.ContainsRune(name, '/') {
		return name
	}
	for _, kv := range CleanEnv() {
		path, ok := strings.CutPrefix(kv, "PATH=")
		if !ok {
			continue
		}
		for dir := range strings.SplitSeq(path, ":") {
			if dir == "" {
				continue
			}
			full := filepath.Join(dir, name)
			if fi, err := os.Stat(full); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				return full
			}
		}
	}
	return name
}

// EvalResult holds the evaluated toplevel output and derivation paths for a node.
type EvalResult struct {
	OutPath string `json:"outPath"`
	DrvPath string `json:"drvPath"`
}

// Runner abstracts Nix CLI operations so coordinator/agent logic can be unit-tested.
type Runner interface {
	EvalToplevel(ctx context.Context, flakeRef, flakeAttr string) (EvalResult, error)
	DryRunBuild(ctx context.Context, flakeRef, flakeAttr string) (unbuiltDrvs []string, err error)
	Build(ctx context.Context, flakeRef, flakeAttr, drvPath string, onEvent func(BuildProgress)) (outPath string, builtDrvs int, err error)
	Realize(ctx context.Context, storePath string, onLine func(string)) error
	ClosureDiff(ctx context.Context, fromPath, toPath string) (*protocol.ClosureDiff, error)
	PushCache(ctx context.Context, cmd []string, storePath string) error
}

// CLIRunner shells out to the local `nix` and `nix-store` binaries.
type CLIRunner struct {
	NixBin      string
	NixStoreBin string
	// BuildTimes, when set, feeds build estimates and records new durations.
	BuildTimes *BuildTimes

	// noJSONFormat is set once `nix path-info` rejects --json-format (Nix
	// before 2.34, Lix), so later calls skip straight to bare --json.
	noJSONFormat atomic.Bool
}

func NewCLIRunner() *CLIRunner {
	return &CLIRunner{
		NixBin:      "nix",
		NixStoreBin: "nix-store",
	}
}

func (r *CLIRunner) nixCmd(ctx context.Context, args ...string) *exec.Cmd {
	bin := r.NixBin
	if bin == "" {
		bin = "nix"
	}
	full := make([]string, 0, len(nixExtraFlags)+len(args))
	full = append(full, nixExtraFlags...)
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, ResolveBin(bin), full...)
	cmd.Env = CleanEnv()
	return cmd
}

func (r *CLIRunner) nixStoreBin() string {
	if r.NixStoreBin != "" {
		return r.NixStoreBin
	}
	return "nix-store"
}

// EvalToplevel evaluates both outPath and drvPath in a single nix eval call.
func (r *CLIRunner) EvalToplevel(ctx context.Context, flakeRef, flakeAttr string) (EvalResult, error) {
	target := ToplevelTarget(flakeRef, flakeAttr)
	// Do not name the JSON key `outPath`: Nix's builtins.toJSON coerces any attrset
	// containing `outPath` into a bare string.
	cmd := r.nixCmd(ctx, "eval", "--json", "--apply", "x: { out = x.outPath; drv = x.drvPath; }", target)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return EvalResult{}, fmt.Errorf("eval %s: %w: %s", flakeAttr, err, strings.TrimSpace(stderr.String()))
	}
	var raw struct {
		Out string `json:"out"`
		Drv string `json:"drv"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return EvalResult{}, fmt.Errorf("decode eval json for %s: %w", flakeAttr, err)
	}
	res := EvalResult{OutPath: raw.Out, DrvPath: raw.Drv}
	if err := ValidateStorePath(res.OutPath); err != nil {
		return EvalResult{}, fmt.Errorf("eval returned invalid outPath: %w", err)
	}
	if err := ValidateDrvPath(res.DrvPath); err != nil {
		return EvalResult{}, fmt.Errorf("eval returned invalid drvPath: %w", err)
	}
	return res, nil
}

// DryRunBuild runs `nix build --dry-run` and returns unbuilt .drv paths.
func (r *CLIRunner) DryRunBuild(ctx context.Context, flakeRef, flakeAttr string) ([]string, error) {
	target := ToplevelTarget(flakeRef, flakeAttr)
	cmd := r.nixCmd(ctx, "build", "--dry-run", "--no-link", target)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nix build --dry-run %s: %w: %s", target, err, strings.TrimSpace(stderr.String()))
	}
	return ParseDryRunDrvs(stderr.String() + "\n" + stdout.String()), nil
}

// ParseDryRunDrvs extracts .drv paths listed under "these N derivations will be built:".
func ParseDryRunDrvs(output string) []string {
	var drvs []string
	inBuildSection := false
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		lower := strings.ToLower(line)
		if strings.Contains(lower, "derivation") && strings.Contains(lower, "will be built") {
			inBuildSection = true
			continue
		}
		if strings.Contains(lower, "will be fetched") {
			inBuildSection = false
			continue
		}
		if inBuildSection && strings.HasPrefix(line, "/nix/store/") && strings.HasSuffix(line, ".drv") {
			drvs = append(drvs, line)
		}
	}
	return drvs
}

var cheapDrvSubstrings = []string{
	"-etc.drv",
	"-system-units.drv",
	"-user-units.drv",
	"-unit-",
	"-activate.drv",
	"-activate-",
	"-nixos-system-",
	"-darwin-system-",
	"-dry-activate.drv",
	"-boot.json.drv",
	"-system-path.drv",
	"-manifest.drv",
	"-dbus-1.drv",
	"-X-Restart-Triggers",
	"-tmpfiles.d.drv",
	"-sysctl.d.drv",
	"-udev-rules.drv",
	"-set-environment.drv",
	"-profile.drv",
	"-wrapped.drv",
	"-hosts.drv",
	"-issue.drv",
	"-motd.drv",
	"-nix.conf.drv",
}

// IsLightBuild returns true if unbuiltDrvs is within budget and contains only
// cheap configuration-assembly derivations. A budget of 0 forces offload when
// any derivation needs building.
func IsLightBuild(unbuiltDrvs []string, budget int) (bool, string) {
	if len(unbuiltDrvs) == 0 {
		return true, "0 derivations to build (all cached)"
	}
	if len(unbuiltDrvs) > budget {
		return false, fmt.Sprintf("%d unbuilt derivations exceeds light budget %d", len(unbuiltDrvs), budget)
	}
	for _, drv := range unbuiltDrvs {
		if !isCheapDrv(drv) {
			return false, fmt.Sprintf("heavy derivation detected: %s", filepath.Base(drv))
		}
	}
	return true, fmt.Sprintf("%d cheap config derivations within budget %d", len(unbuiltDrvs), budget)
}

func isCheapDrv(drv string) bool {
	base := filepath.Base(drv)
	for _, sub := range cheapDrvSubstrings {
		if strings.Contains(base, sub) {
			return true
		}
	}
	return false
}

// Build realizes either a flake attribute or a concrete .drv path, streaming
// compact nom-style progress lines via onLine.
func (r *CLIRunner) Build(ctx context.Context, flakeRef, flakeAttr, drvPath string, onEvent func(BuildProgress)) (string, int, error) {
	var args []string
	if drvPath != "" {
		if err := ValidateDrvPath(drvPath); err != nil {
			return "", 0, err
		}
		args = []string{"build", "--no-link", "--print-out-paths", "--log-format", "internal-json", "-v", drvPath + "^out"}
	} else {
		args = []string{"build", "--no-link", "--print-out-paths", "--log-format", "internal-json", "-v", ToplevelTarget(flakeRef, flakeAttr)}
	}

	cmd := r.nixCmd(ctx, args...)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", 0, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", 0, err
	}
	if err := cmd.Start(); err != nil {
		return "", 0, fmt.Errorf("start nix build: %w", err)
	}

	var (
		outLines []string
		tracker  = NewLogTracker().WithBuildTimes(r.BuildTimes)
		mu       sync.Mutex
		wg       sync.WaitGroup
	)

	wg.Go(func() {
		scanLinesDrain(stdoutPipe, func(line string) {
			line = strings.TrimSpace(line)
			if line != "" {
				mu.Lock()
				outLines = append(outLines, line)
				mu.Unlock()
			}
		})
	})
	wg.Go(func() {
		scanLinesDrain(stderrPipe, func(line string) {
			if ev, ok := tracker.ParseEvent(line); ok && onEvent != nil {
				onEvent(ev)
			}
		})
	})

	wg.Wait()
	tracker.CommitTimes()
	_ = r.BuildTimes.Save()
	builtDrvs := tracker.BuiltCount()
	if err := cmd.Wait(); err != nil {
		return "", builtDrvs, fmt.Errorf("nix build failed: %w", err)
	}

	for _, line := range slices.Backward(outLines) {
		if ValidateStorePath(line) == nil {
			return line, builtDrvs, nil
		}
	}
	return "", builtDrvs, errors.New("nix build produced no valid store path")
}

// Realize ensures storePath exists in the local /nix/store.
func (r *CLIRunner) Realize(ctx context.Context, storePath string, onLine func(string)) error {
	if err := ValidateStorePath(storePath); err != nil {
		return err
	}
	if _, err := os.Stat(storePath); err == nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, ResolveBin(r.nixStoreBin()), "--realise", storePath)
	cmd.Env = CleanEnv()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start nix-store --realise: %w", err)
	}
	scanLinesDrain(stderr, onLine)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("nix-store --realise %s: %w", storePath, err)
	}
	return nil
}

// scanLinesDrain reads newline-delimited lines using bufio.Reader so arbitrarily
// long lines never fail or deadlock a child process pipe.
func scanLinesDrain(r io.Reader, onLine func(string)) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 && onLine != nil {
			onLine(strings.TrimRight(line, "\r\n"))
		}
		if err != nil {
			return
		}
	}
}

// PushCache runs the user-configured cache push command with storePath appended.
func (r *CLIRunner) PushCache(ctx context.Context, pushCmd []string, storePath string) error {
	if len(pushCmd) == 0 {
		return nil
	}
	if err := ValidateStorePath(storePath); err != nil {
		return err
	}
	args := append(append([]string(nil), pushCmd[1:]...), storePath)
	cmd := exec.CommandContext(ctx, pushCmd[0], args...)
	cmd.Env = CleanEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("cache push (%s): %w: %s", strings.Join(pushCmd, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ClosureDiff computes a package-level diff between two store paths in parallel.
func (r *CLIRunner) ClosureDiff(ctx context.Context, fromPath, toPath string) (*protocol.ClosureDiff, error) {
	if fromPath == "" || toPath == "" {
		return nil, nil
	}
	if err := ValidateStorePath(fromPath); err != nil {
		return nil, err
	}
	if err := ValidateStorePath(toPath); err != nil {
		return nil, err
	}
	if fromPath == toPath {
		return &protocol.ClosureDiff{Summary: "closure packages unchanged (identical store path)"}, nil
	}

	var fromInfo, toInfo []PathInfo
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		fromInfo, err = r.closureInfo(gctx, fromPath)
		return err
	})
	g.Go(func() error {
		var err error
		toInfo, err = r.closureInfo(gctx, toPath)
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return ComputeClosureDiffWithSizes(fromInfo, toInfo), nil
}

func (r *CLIRunner) closureInfo(ctx context.Context, storePath string) ([]PathInfo, error) {
	// Newer Nix deprecates bare --json for path-info and will make it an error;
	// format 1 is the layout we already parse.
	if !r.noJSONFormat.Load() {
		out, stderr, err := r.pathInfo(ctx, storePath, "--json-format", "1")
		if err == nil {
			return ParsePathInfoJSON(out)
		}
		if !strings.Contains(stderr, "--json-format") {
			return nil, fmt.Errorf("nix path-info -r -s --json %s: %w: %s", storePath, err, stderr)
		}
		r.noJSONFormat.Store(true)
	}
	out, stderr, err := r.pathInfo(ctx, storePath)
	if err != nil {
		return nil, fmt.Errorf("nix path-info -r -s --json %s: %w: %s", storePath, err, stderr)
	}
	return ParsePathInfoJSON(out)
}

func (r *CLIRunner) pathInfo(ctx context.Context, storePath string, extra ...string) ([]byte, string, error) {
	args := append([]string{"path-info", "-r", "-s", "--json"}, extra...)
	cmd := r.nixCmd(ctx, append(args, storePath)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), strings.TrimSpace(stderr.String()), err
}
