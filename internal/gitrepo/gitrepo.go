package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var (
	shaPattern     = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
	fullSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	revPattern     = regexp.MustCompile(`^[A-Za-z0-9._/@][A-Za-z0-9._/@+-]*$`)
)

// AnyBranch accepts every branch fetched from origin.
func AnyBranch() []string { return []string{"*"} }

// ErrBadUpload marks an upload that is malformed, as opposed to a local failure.
var ErrBadUpload = errors.New("invalid upload")

// Repo manages a warm no-checkout git mirror evaluated via git+file:// URLs.
// Callers choose which branches a resolve may use.
type Repo struct {
	mu            sync.RWMutex
	repoURL       string
	workdir       string
	defaultBranch string
	scratchOnce   sync.Once
}

// New returns a mirror kept at workdir.
func New(repoURL, workdir, defaultBranch string) *Repo {
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if abs, err := filepath.Abs(workdir); err == nil {
		workdir = abs
	}
	return &Repo{repoURL: repoURL, workdir: workdir, defaultBranch: defaultBranch}
}

// Rev is a resolved commit and the repository that holds it.
type Rev struct {
	SHA      string
	FlakeRef string
	dir      string
}

func newRev(dir, sha string) Rev {
	return Rev{SHA: sha, FlakeRef: fmt.Sprintf("git+file://%s?rev=%s", dir, sha), dir: dir}
}

// ReadFile reads a repo-relative file at the commit without a checkout.
func (v Rev) ReadFile(ctx context.Context, relPath string) ([]byte, error) {
	if v.dir == "" {
		return nil, errors.New("no local checkout")
	}
	clean := filepath.ToSlash(filepath.Clean(relPath))
	if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || clean == ".." {
		return nil, fmt.Errorf("invalid repo-relative path %q", relPath)
	}
	object := v.SHA + ":" + clean
	size, err := gitString(ctx, v.dir, "cat-file", "-s", object)
	if err != nil {
		return nil, err
	}
	if n, err := strconv.Atoi(size); err != nil || n > maxReadFile {
		return nil, fmt.Errorf("%s is larger than %d MiB", clean, maxReadFile>>20)
	}
	return git(ctx, v.dir, nil, nil, "cat-file", "blob", object)
}

// maxReadFile bounds files read out of a revision, which may be untrusted.
const maxReadFile = 4 << 20

// ValidateRev rejects git flag injection, whitespace, control characters, and traversal.
func ValidateRev(rev string) error {
	if rev == "" {
		return nil
	}
	if strings.HasPrefix(rev, "-") || strings.Contains(rev, "..") || strings.Contains(rev, "@{") || !revPattern.MatchString(rev) {
		return fmt.Errorf("invalid revision %q", rev)
	}
	return nil
}

// FetchURL points the mirror at repoURL and resolves rev from any of its branches.
func (r *Repo) FetchURL(ctx context.Context, repoURL, rev string) (Rev, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repoURL = repoURL
	return r.resolveLocked(ctx, rev, AnyBranch())
}

// Resolve fetches origin and resolves rev, which must be on one of branches.
func (r *Repo) Resolve(ctx context.Context, rev string, branches []string) (Rev, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resolveLocked(ctx, rev, branches)
}

func (r *Repo) resolveLocked(ctx context.Context, rev string, allowed []string) (Rev, error) {
	if r.repoURL == "" {
		return Rev{}, errors.New("repo_url is not configured")
	}
	target := strings.TrimSpace(rev)
	if err := ValidateRev(target); err != nil {
		return Rev{}, err
	}
	if target == "" || target == "HEAD" {
		target = r.defaultBranch
	}

	if err := r.ensureCloned(ctx); err != nil {
		return Rev{}, err
	}
	if _, err := git(ctx, r.workdir, nil, nil, "fetch", "--prune", "origin"); err != nil {
		return Rev{}, fmt.Errorf("git fetch: %w", err)
	}

	if !shaPattern.MatchString(target) && !branchAllowed(target, allowed) {
		return Rev{}, fmt.Errorf("branch %q is not allowed (%s)", target, strings.Join(allowed, ", "))
	}

	sha, err := r.resolveRef(ctx, target)
	if err != nil {
		_, _ = git(ctx, r.workdir, nil, nil, "fetch", "origin", "--", target)
		if sha, err = r.resolveRef(ctx, target); err != nil {
			return Rev{}, fmt.Errorf("resolve rev %q: %w", target, err)
		}
	}

	ok, err := r.reachableFrom(ctx, sha, allowed)
	if err != nil {
		return Rev{}, err
	}
	if !ok {
		return Rev{}, fmt.Errorf("commit %s is not reachable from allowed branches (%s)", sha, strings.Join(allowed, ", "))
	}
	return newRev(r.workdir, sha), nil
}

// ResolveDefault resolves origin's default branch as the mirror last fetched
// it, fetching only when there is no mirror yet. Nothing else may stand in for it.
func (r *Repo) ResolveDefault(ctx context.Context) (Rev, error) {
	r.mu.RLock()
	// --git-dir keeps git from finding some enclosing repo when the mirror is gone.
	sha, err := gitString(ctx, "", "--git-dir="+filepath.Join(r.workdir, ".git"), "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/remotes/origin/"+r.defaultBranch+"^{commit}")
	r.mu.RUnlock()
	if err == nil {
		return newRev(r.workdir, sha), nil
	}
	if _, statErr := os.Stat(filepath.Join(r.workdir, ".git")); statErr == nil {
		return Rev{}, fmt.Errorf("origin/%s is missing from the mirror", r.defaultBranch)
	}
	return r.Resolve(ctx, "", []string{r.defaultBranch})
}

// basisDepth is how far behind origin a client can be and still send only its changes.
const basisDepth = 256

// Basis lists origin's recent commits as the mirror last fetched them, so a
// client can leave out of an upload everything it shares with the coordinator.
// It never fetches: a stale basis only makes the upload a little larger.
func (r *Repo) Basis(ctx context.Context) ([]string, error) {
	r.mu.Lock()
	if err := r.ensureCloned(ctx); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	r.mu.Unlock()
	r.mu.RLock()
	defer r.mu.RUnlock()
	out, err := git(ctx, r.workdir, nil, nil, "rev-list", fmt.Sprintf("--max-count=%d", basisDepth), "--remotes=origin")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func (r *Repo) ensureCloned(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(r.workdir, ".git")); err == nil {
		_, _ = git(ctx, r.workdir, nil, nil, "remote", "set-url", "origin", r.repoURL)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.workdir), 0o755); err != nil {
		return fmt.Errorf("mkdir repo parent: %w", err)
	}
	if _, err := git(ctx, "", nil, nil, "clone", "--no-checkout", r.repoURL, r.workdir); err != nil {
		return fmt.Errorf("git clone %s: %w", r.repoURL, err)
	}
	return nil
}

func (r *Repo) resolveRef(ctx context.Context, ref string) (string, error) {
	candidates := []string{"refs/remotes/origin/" + ref, ref}
	if shaPattern.MatchString(ref) {
		candidates = []string{ref}
	}
	for _, c := range candidates {
		out, err := git(ctx, r.workdir, nil, nil, "rev-parse", "--verify", "--end-of-options", c+"^{commit}")
		if sha := strings.TrimSpace(string(out)); err == nil && shaPattern.MatchString(sha) {
			return sha, nil
		}
	}
	return "", fmt.Errorf("ref %q not found", ref)
}

func branchAllowed(branch string, allowed []string) bool {
	branch = strings.TrimPrefix(branch, "origin/")
	for _, b := range allowed {
		if b == branch || b == "*" {
			return true
		}
	}
	return false
}

// reachableFrom checks sha against the allowed origin branches. "*" accepts
// anything in the mirror, which only ever holds objects fetched from origin.
func (r *Repo) reachableFrom(ctx context.Context, sha string, allowed []string) (bool, error) {
	for _, b := range allowed {
		if b == "*" {
			return true, nil
		}
		_, err := git(ctx, r.workdir, nil, nil, "merge-base", "--is-ancestor", sha, "refs/remotes/origin/"+b)
		if err == nil {
			return true, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && (exitErr.ExitCode() == 1 || exitErr.ExitCode() == 128) {
			continue
		}
		return false, fmt.Errorf("branch %q: %w", b, err)
	}
	return false, nil
}

// git runs git in dir, feeding stdin and adding env, and returns stdout.
func git(ctx context.Context, dir string, stdin io.Reader, env []string, args ...string) ([]byte, error) {
	return run(ctx, dir, stdin, env, "git", args...)
}

// jj runs jj in dir with output meant for parsing.
func jj(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return run(ctx, dir, nil, nil, "jj", append([]string{"--color=never", "--no-pager"}, args...)...)
}

func run(ctx context.Context, dir string, stdin io.Reader, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func gitString(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := git(ctx, dir, nil, nil, args...)
	return strings.TrimSpace(string(out)), err
}
