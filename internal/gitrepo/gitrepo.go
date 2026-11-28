package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var (
	shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
	revPattern = regexp.MustCompile(`^[A-Za-z0-9._/@][A-Za-z0-9._/@+-]*$`)
)

// Repo manages a persistent warm git mirror without touching a mutable worktree.
// Nix evaluates commits directly via `git+file://<dir>?rev=<sha>` and files at
// a specific commit are read via `git show <sha>:<path>`.
type Repo struct {
	mu              sync.Mutex
	repoURL         string
	workdir         string
	defaultBranch   string
	allowedBranches []string
}

func New(repoURL, workdir, defaultBranch string, allowedBranches []string) *Repo {
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	return &Repo{
		repoURL:         repoURL,
		workdir:         workdir,
		defaultBranch:   defaultBranch,
		allowedBranches: allowedBranches,
	}
}

// ValidateRev rejects git flag injection, whitespace, control characters, and traversal.
func ValidateRev(rev string) error {
	if rev == "" {
		return nil
	}
	if strings.HasPrefix(rev, "-") || strings.Contains(rev, "..") || strings.Contains(rev, "@{") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	if !revPattern.MatchString(rev) {
		return fmt.Errorf("invalid revision %q", rev)
	}
	return nil
}

// FetchAndResolve fetches origin, enforces branch/reachability policy, and returns
// the full 40-char commit SHA plus a concurrency-safe git+file flake reference.
func (r *Repo) FetchAndResolve(ctx context.Context, rev string) (sha string, flakeRef string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.repoURL == "" {
		return "", "", errors.New("repo_url is not configured")
	}
	target := strings.TrimSpace(rev)
	if err := ValidateRev(target); err != nil {
		return "", "", err
	}
	if target == "" || target == "HEAD" {
		target = r.defaultBranch
	}

	if err := r.ensureCloned(ctx); err != nil {
		return "", "", err
	}
	if err := r.runGit(ctx, r.workdir, "fetch", "--prune", "origin"); err != nil {
		return "", "", fmt.Errorf("git fetch: %w", err)
	}

	allowed := r.effectiveAllowedBranches()
	if !shaPattern.MatchString(target) && !branchAllowed(target, allowed) {
		return "", "", fmt.Errorf("branch %q is not in allowed_branches (%s)", target, strings.Join(allowed, ", "))
	}

	sha, err = r.resolveRef(ctx, target)
	if err != nil {
		_ = r.runGit(ctx, r.workdir, "fetch", "origin", "--", target)
		sha, err = r.resolveRef(ctx, target)
		if err != nil {
			return "", "", fmt.Errorf("resolve rev %q: %w", target, err)
		}
	}

	ok, err := r.reachableFromAllowed(ctx, sha, allowed)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("commit %s is not reachable from allowed branches (%s)", sha, strings.Join(allowed, ", "))
	}

	absDir, err := filepath.Abs(r.workdir)
	if err != nil {
		return "", "", err
	}
	return sha, fmt.Sprintf("git+file://%s?rev=%s", absDir, sha), nil
}

// ReadFileAt reads a repository-relative file at an exact commit without mutating the worktree.
func (r *Repo) ReadFileAt(ctx context.Context, sha, relPath string) ([]byte, error) {
	if !shaPattern.MatchString(sha) {
		return nil, fmt.Errorf("invalid commit sha %q", sha)
	}
	clean := filepath.ToSlash(filepath.Clean(relPath))
	if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || clean == ".." {
		return nil, fmt.Errorf("invalid repo-relative path %q", relPath)
	}
	cmd := exec.CommandContext(ctx, "git", "show", sha+":"+clean)
	cmd.Dir = r.workdir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git show %s:%s: %w: %s", sha, clean, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (r *Repo) Workdir() string {
	return r.workdir
}

func (r *Repo) effectiveAllowedBranches() []string {
	if len(r.allowedBranches) > 0 {
		return r.allowedBranches
	}
	return []string{r.defaultBranch}
}

func (r *Repo) ensureCloned(ctx context.Context) error {
	gitDir := filepath.Join(r.workdir, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		_ = r.runGit(ctx, r.workdir, "remote", "set-url", "origin", r.repoURL)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.workdir), 0o755); err != nil {
		return fmt.Errorf("mkdir repo parent: %w", err)
	}
	if err := r.runGit(ctx, "", "clone", "--no-checkout", r.repoURL, r.workdir); err != nil {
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
		out, err := r.outputGit(ctx, r.workdir, "rev-parse", "--verify", "--end-of-options", c+"^{commit}")
		if err == nil && shaPattern.MatchString(out) {
			return out, nil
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

func (r *Repo) reachableFromAllowed(ctx context.Context, sha string, allowed []string) (bool, error) {
	for _, b := range allowed {
		if b == "*" {
			return true, nil
		}
		cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", sha, "refs/remotes/origin/"+b)
		cmd.Dir = r.workdir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			return true, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			continue
		}
		// Missing remote branch (exit 128) shouldn't stop checking other allowed branches,
		// unless context was cancelled.
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			continue
		}
		return false, fmt.Errorf("git merge-base for branch %q: %w: %s", b, err, strings.TrimSpace(stderr.String()))
	}
	return false, nil
}

func (r *Repo) runGit(ctx context.Context, dir string, args ...string) error {
	_, err := r.outputGit(ctx, dir, args...)
	return err
}

func (r *Repo) outputGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
