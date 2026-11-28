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
	"sort"
	"strings"
	"sync"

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
	out := make([]string, 0, len(env)+1)
	foundPath := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			out = append(out, "PATH="+strings.Join(pathParts, ":"))
			foundPath = true
		} else {
			out = append(out, kv)
		}
	}
	if !foundPath {
		out = append(out, "PATH="+strings.Join(pathParts, ":"))
	}
	return out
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
	Build(ctx context.Context, flakeRef, flakeAttr, drvPath string, onLine func(string)) (outPath string, builtDrvs int, err error)
	Realize(ctx context.Context, storePath string, onLine func(string)) error
	ClosureDiff(ctx context.Context, fromPath, toPath string) (*protocol.ClosureDiff, error)
	PushCache(ctx context.Context, cmd []string, storePath string) error
}

// CLIRunner shells out to the local `nix` and `nix-store` binaries.
type CLIRunner struct {
	NixBin      string
	NixStoreBin string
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
	cmd := exec.CommandContext(ctx, bin, full...)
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
	cmd := r.nixCmd(ctx, "eval", "--json", "--apply", "x: { inherit (x) outPath drvPath; }", target)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return EvalResult{}, fmt.Errorf("eval %s: %w: %s", flakeAttr, err, strings.TrimSpace(stderr.String()))
	}
	var res EvalResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		return EvalResult{}, fmt.Errorf("decode eval json for %s: %w", flakeAttr, err)
	}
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
// log lines via onLine.
func (r *CLIRunner) Build(ctx context.Context, flakeRef, flakeAttr, drvPath string, onLine func(string)) (string, int, error) {
	var args []string
	if drvPath != "" {
		if err := ValidateDrvPath(drvPath); err != nil {
			return "", 0, err
		}
		args = []string{"build", "--no-link", "--print-out-paths", drvPath + "^out"}
	} else {
		args = []string{"build", "--no-link", "--print-out-paths", ToplevelTarget(flakeRef, flakeAttr)}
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
		outLines  []string
		builtDrvs int
		mu        sync.Mutex
		wg        sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		scanLinesDrain(stdoutPipe, func(line string) {
			line = strings.TrimSpace(line)
			if line != "" {
				mu.Lock()
				outLines = append(outLines, line)
				mu.Unlock()
			}
		})
	}()
	go func() {
		defer wg.Done()
		scanLinesDrain(stderrPipe, func(line string) {
			if strings.HasPrefix(strings.TrimSpace(line), "building '/nix/store/") {
				mu.Lock()
				builtDrvs++
				mu.Unlock()
			}
			if onLine != nil {
				onLine(line)
			}
		})
	}()

	wg.Wait()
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
	cmd := exec.CommandContext(ctx, r.nixStoreBin(), "--realise", storePath)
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

	var fromClosure, toClosure []string
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		fromClosure, err = r.closurePaths(gctx, fromPath)
		return err
	})
	g.Go(func() error {
		var err error
		toClosure, err = r.closurePaths(gctx, toPath)
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return ComputeClosureDiff(fromClosure, toClosure), nil
}

func (r *CLIRunner) closurePaths(ctx context.Context, storePath string) ([]string, error) {
	cmd := r.nixCmd(ctx, "path-info", "-r", storePath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nix path-info -r %s: %w: %s", storePath, err, strings.TrimSpace(stderr.String()))
	}
	var paths []string
	sc := bufio.NewScanner(&stdout)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			paths = append(paths, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan path-info output: %w", err)
	}
	return paths, nil
}

// ComputeClosureDiff compares two lists of /nix/store/... paths and groups
// added, removed, and version-updated packages.
func ComputeClosureDiff(fromPaths, toPaths []string) *protocol.ClosureDiff {
	fromPkgs := indexPackages(fromPaths)
	toPkgs := indexPackages(toPaths)

	diff := &protocol.ClosureDiff{}

	for name, toVersions := range toPkgs {
		fromVersions, existed := fromPkgs[name]
		if !existed {
			diff.Added = append(diff.Added, protocol.PackageChange{
				Name:       name,
				NewVersion: strings.Join(toVersions, ", "),
			})
			continue
		}
		oldStr := strings.Join(fromVersions, ", ")
		newStr := strings.Join(toVersions, ", ")
		if oldStr != newStr {
			diff.Updated = append(diff.Updated, protocol.PackageChange{
				Name:       name,
				OldVersion: oldStr,
				NewVersion: newStr,
			})
		}
	}
	for name, fromVersions := range fromPkgs {
		if _, exists := toPkgs[name]; !exists {
			diff.Removed = append(diff.Removed, protocol.PackageChange{
				Name:       name,
				OldVersion: strings.Join(fromVersions, ", "),
			})
		}
	}

	sort.Slice(diff.Added, func(i, j int) bool { return diff.Added[i].Name < diff.Added[j].Name })
	sort.Slice(diff.Removed, func(i, j int) bool { return diff.Removed[i].Name < diff.Removed[j].Name })
	sort.Slice(diff.Updated, func(i, j int) bool { return diff.Updated[i].Name < diff.Updated[j].Name })

	diff.Summary = formatDiffSummary(diff)
	return diff
}

func indexPackages(paths []string) map[string][]string {
	sets := make(map[string]map[string]struct{})
	for _, p := range paths {
		name, ver := SplitStoreName(p)
		if name == "" {
			continue
		}
		if sets[name] == nil {
			sets[name] = make(map[string]struct{})
		}
		sets[name][ver] = struct{}{}
	}
	out := make(map[string][]string, len(sets))
	for name, vset := range sets {
		vers := make([]string, 0, len(vset))
		for v := range vset {
			vers = append(vers, v)
		}
		sort.Strings(vers)
		out[name] = vers
	}
	return out
}

// SplitStoreName splits "/nix/store/<32hash>-foo-bar-1.2.3" into ("foo-bar", "1.2.3").
func SplitStoreName(storePath string) (string, string) {
	base := filepath.Base(storePath)
	if len(base) <= 33 || base[32] != '-' {
		return "", ""
	}
	rest := base[33:]
	for i := 0; i < len(rest)-1; i++ {
		if rest[i] == '-' && rest[i+1] >= '0' && rest[i+1] <= '9' {
			return rest[:i], rest[i+1:]
		}
	}
	return rest, ""
}

func formatDiffSummary(d *protocol.ClosureDiff) string {
	var parts []string
	for i, u := range d.Updated {
		if i >= 5 {
			parts = append(parts, fmt.Sprintf("... +%d more updated", len(d.Updated)-i))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %s -> %s", u.Name, u.OldVersion, u.NewVersion))
	}
	if len(parts) == 0 && len(d.Added) == 0 && len(d.Removed) == 0 {
		return "closure packages unchanged (config/wrapper diff only)"
	}
	if len(parts) == 0 {
		return fmt.Sprintf("+%d added, -%d removed", len(d.Added), len(d.Removed))
	}
	return fmt.Sprintf("+%d -%d ~%d (%s)", len(d.Added), len(d.Removed), len(d.Updated), strings.Join(parts, ", "))
}
