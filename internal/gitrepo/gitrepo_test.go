package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"tangled.org/dunkirk.sh/stoker/internal/gittest"
)

func newMirror(t *testing.T, origin string) *Repo {
	t.Helper()
	return New(origin, filepath.Join(t.TempDir(), "repo"), "main")
}

func TestResolveUsesCallerBranches(t *testing.T) {
	ctx := context.Background()
	origin := gittest.Init(t, map[string]string{"flake.nix": "main"})
	gittest.Run(t, origin, "checkout", "-qb", "feature")
	feature := gittest.Commit(t, origin, "feature", map[string]string{"flake.nix": "feature"})
	gittest.Run(t, origin, "checkout", "-q", "main")
	repo := newMirror(t, origin)

	_, err := repo.Resolve(ctx, "feature", []string{"main"})
	if err == nil || !strings.Contains(err.Error(), `branch "feature" is not allowed`) {
		t.Fatalf("Resolve(feature, [main]) = %v, want not allowed", err)
	}
	if _, err := repo.Resolve(ctx, feature, []string{"main"}); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("Resolve(feature sha, [main]) = %v, want not reachable", err)
	}
	rev, err := repo.Resolve(ctx, "feature", AnyBranch())
	if err != nil || rev.SHA != feature {
		t.Fatalf("Resolve(feature, any) = %+v, %v", rev, err)
	}
	if b, err := rev.ReadFile(ctx, "flake.nix"); err != nil || string(b) != "feature" {
		t.Fatalf("ReadFile = %q, %v", b, err)
	}
}

// importWorktree snapshots dir and imports it the way the coordinator would.
func importWorktree(t *testing.T, repo *Repo, dir string) (Worktree, Rev) {
	t.Helper()
	ctx := context.Background()
	wt, err := SnapshotWorktree(ctx, dir)
	if err != nil {
		t.Fatalf("SnapshotWorktree: %v", err)
	}
	tips, err := repo.Basis(ctx)
	if err != nil {
		t.Fatalf("Basis: %v", err)
	}
	pack, err := wt.Pack(ctx, tips)
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	rev, cleanup, err := repo.ImportScratch(ctx, wt.SHA, bytes.NewReader(pack))
	if err != nil {
		t.Fatalf("ImportScratch: %v", err)
	}
	t.Cleanup(cleanup)
	return wt, rev
}

func wantFiles(t *testing.T, rev Rev, files map[string]string) {
	t.Helper()
	for name, want := range files {
		got, err := rev.ReadFile(context.Background(), name)
		switch {
		case want == "" && err == nil:
			t.Errorf("%s should be absent, got %q", name, got)
		case want != "" && (err != nil || string(got) != want):
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestSnapshotGitWorktreeMatchesNix(t *testing.T) {
	origin := gittest.Init(t, map[string]string{"flake.nix": "committed", "gone": "x", "sub/keep": "k"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	// origin moves on, so the coordinator advertises a tip the checkout lacks.
	gittest.Commit(t, origin, "later", map[string]string{"later": "l"})
	repo := newMirror(t, origin)

	gittest.Write(t, checkout, map[string]string{"flake.nix": "dirty", "added": "ita", "stray": "s"})
	gittest.Run(t, checkout, "add", "-N", "added")
	if err := os.Remove(filepath.Join(checkout, "gone")); err != nil {
		t.Fatal(err)
	}
	status := gittest.Run(t, checkout, "status", "--porcelain")
	refs := gittest.Run(t, checkout, "for-each-ref")

	wt, rev := importWorktree(t, repo, filepath.Join(checkout, "sub"))

	wantFiles(t, rev, map[string]string{"flake.nix": "dirty", "added": "ita", "sub/keep": "k", "gone": "", "stray": "", "later": ""})
	if !slices.Equal(wt.Untracked, []string{"stray"}) || wt.JJ {
		t.Errorf("Untracked = %q (jj=%v), want [stray] from git", wt.Untracked, wt.JJ)
	}
	if got, want := gittest.Run(t, checkout, "log", "-1", "--format=%cI", wt.SHA), gittest.Run(t, checkout, "log", "-1", "--format=%cI", "HEAD"); got != want {
		t.Errorf("snapshot dated %s, want HEAD's %s (Nix's lastModified for a dirty tree)", got, want)
	}
	if again, err := SnapshotWorktree(context.Background(), checkout); err != nil || again.SHA != wt.SHA {
		t.Errorf("re-snapshot = %s, %v; want the same commit %s", again.SHA, err, wt.SHA)
	}
	if got := gittest.Run(t, checkout, "status", "--porcelain"); got != status {
		t.Errorf("snapshot changed the index:\n%s\nwant\n%s", got, status)
	}
	if got := gittest.Run(t, checkout, "for-each-ref"); got != refs {
		t.Errorf("snapshot changed refs:\n%s", got)
	}
}

// jjEnv isolates jj from the user's config and returns a helper that runs it.
func jjEnv(t *testing.T, config string) func(dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj not installed")
	}
	cfg := filepath.Join(t.TempDir(), "jj.toml")
	if err := os.WriteFile(cfg, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JJ_CONFIG", cfg)
	t.Setenv("JJ_USER", "test")
	t.Setenv("JJ_EMAIL", "test@example.com")
	return func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("jj", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("jj %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
}

func TestSnapshotJJWorktree(t *testing.T) {
	jj := jjEnv(t, "")
	origin := gittest.Init(t, map[string]string{"flake.nix": "committed", "gone": "x"})
	repo := newMirror(t, origin)

	for _, mode := range []string{"--colocate", "--no-colocate"} {
		t.Run(mode, func(t *testing.T) {
			checkout := filepath.Join(t.TempDir(), "checkout")
			jj("", "git", "clone", mode, origin, checkout)
			// jj tracks new files on its own; colocated, they are intent-to-add in git.
			gittest.Write(t, checkout, map[string]string{"flake.nix": "dirty", "added": "new"})
			if err := os.Remove(filepath.Join(checkout, "gone")); err != nil {
				t.Fatal(err)
			}
			wt, rev := importWorktree(t, repo, checkout)
			wantFiles(t, rev, map[string]string{"flake.nix": "dirty", "added": "new", "gone": ""})
			gitDir := "--git-dir=" + wt.GitDir
			if got, want := gittest.Run(t, "", gitDir, "log", "-1", "--format=%cI", wt.SHA), gittest.Run(t, "", gitDir, "log", "-1", "--format=%cI", wt.SHA+"^"); got != want {
				t.Errorf("snapshot dated %s, want its parent's %s", got, want)
			}
			if again, err := SnapshotWorktree(context.Background(), checkout); err != nil || again.SHA != wt.SHA {
				t.Errorf("re-snapshot = %s, %v; want the same commit %s", again.SHA, err, wt.SHA)
			}
			if len(wt.Untracked) != 0 || !wt.JJ {
				t.Errorf("Untracked = %q (jj=%v), want none from jj", wt.Untracked, wt.JJ)
			}
		})
	}
}

func TestSnapshotJJEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("untracked when auto-track is off", func(t *testing.T) {
		jj := jjEnv(t, "[snapshot]\nauto-track = \"none()\"\n")
		dir := t.TempDir()
		jj(dir, "git", "init")
		gittest.Write(t, dir, map[string]string{"loose": "x"})
		wt, err := SnapshotWorktree(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(wt.Untracked, []string{"loose"}) {
			t.Errorf("Untracked = %q, want [loose]", wt.Untracked)
		}
	})

	t.Run("refuses a conflicted working copy", func(t *testing.T) {
		jj := jjEnv(t, "")
		dir := t.TempDir()
		jj(dir, "git", "init")
		gittest.Write(t, dir, map[string]string{"flake.nix": "base"})
		jj(dir, "commit", "-m", "base")
		jj(dir, "bookmark", "create", "-r", "@-", "base")
		gittest.Write(t, dir, map[string]string{"flake.nix": "a"})
		jj(dir, "commit", "-m", "a")
		jj(dir, "bookmark", "create", "-r", "@-", "a")
		jj(dir, "new", "base")
		gittest.Write(t, dir, map[string]string{"flake.nix": "b"})
		jj(dir, "commit", "-m", "b")
		jj(dir, "bookmark", "create", "-r", "@-", "b")
		jj(dir, "new", "a", "b")
		_, err := SnapshotWorktree(ctx, dir)
		if err == nil || !strings.Contains(err.Error(), "unresolved conflicts") {
			t.Fatalf("SnapshotWorktree = %v, want a conflict refusal", err)
		}
	})

	t.Run("a git repo inside a jj repo is the nearer one", func(t *testing.T) {
		jj := jjEnv(t, "")
		outer := t.TempDir()
		jj(outer, "git", "init")
		inner := filepath.Join(outer, "inner")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, inner, "init", "-q", "-b", "main")
		gittest.Commit(t, inner, "init", map[string]string{"flake.nix": "inner"})
		gittest.Write(t, inner, map[string]string{"flake.nix": "inner dirty"})
		wt, err := SnapshotWorktree(ctx, inner)
		if err != nil {
			t.Fatal(err)
		}
		if got := gittest.Run(t, inner, "show", wt.SHA+":flake.nix"); got != "inner dirty" {
			t.Errorf("snapshot flake.nix = %q, want the inner repo's", got)
		}
	})
}

// A checkout a few pushes behind origin must still send only its own changes.
func TestPackStaysSmallWhenBehindOrigin(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{"flake.nix": "committed"}
	for i := range 40 {
		files[fmt.Sprintf("history/%d", i)] = strings.Repeat(fmt.Sprintf("line %d\n", i), 200)
	}
	origin := gittest.Init(t, files)
	for i := range 20 {
		gittest.Commit(t, origin, "more", map[string]string{fmt.Sprintf("history/%d", i): fmt.Sprintf("rewrite %d", i)})
	}
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	repo := newMirror(t, origin)
	gittest.Write(t, checkout, map[string]string{"flake.nix": "dirty"})

	size := func() int {
		wt, err := SnapshotWorktree(ctx, checkout)
		if err != nil {
			t.Fatal(err)
		}
		basis, err := repo.Basis(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pack, err := wt.Pack(ctx, basis)
		if err != nil {
			t.Fatal(err)
		}
		return len(pack)
	}
	current := size()
	for i := range 3 {
		gittest.Commit(t, origin, "pushed elsewhere", map[string]string{fmt.Sprintf("elsewhere/%d", i): "x"})
	}
	if behind := size(); behind > 2*current {
		t.Fatalf("pack is %d bytes three commits behind origin, %d when current", behind, current)
	}
}

func TestSnapshotHeadStates(t *testing.T) {
	ctx := context.Background()

	unborn := t.TempDir()
	gittest.Run(t, unborn, "init", "-q", "-b", "main")
	gittest.Write(t, unborn, map[string]string{"flake.nix": "first"})
	gittest.Run(t, unborn, "add", "flake.nix")
	if _, err := SnapshotWorktree(ctx, unborn); err != nil {
		t.Errorf("unborn branch: %v", err)
	}

	broken := gittest.Init(t, map[string]string{"flake.nix": "x"})
	ref := filepath.Join(broken, ".git", "refs", "heads", "main")
	gittest.Run(t, broken, "pack-refs", "--all", "--prune")
	if err := os.WriteFile(ref, []byte(strings.Repeat("d", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotWorktree(ctx, broken); err == nil {
		t.Error("a branch pointing at a missing commit was treated as unborn")
	}
}

func TestImportScratchStaysOutOfTheMirror(t *testing.T) {
	ctx := context.Background()
	origin := gittest.Init(t, map[string]string{"flake.nix": "committed"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	gittest.Write(t, checkout, map[string]string{"flake.nix": "dirty"})
	repo := newMirror(t, origin)

	wt, rev := importWorktree(t, repo, checkout)
	if rev.SHA != wt.SHA || !strings.Contains(rev.FlakeRef, "-scratch/") {
		t.Fatalf("scratch rev = %+v", rev)
	}
	if _, err := repo.Resolve(ctx, wt.SHA, AnyBranch()); err == nil {
		t.Fatal("Resolve reached an uploaded working tree")
	}
	if err := exec.Command("git", "-C", repo.workdir, "cat-file", "-e", wt.SHA).Run(); err == nil {
		t.Fatal("upload leaked into the mirror")
	}
}

func TestImportScratchRejectsBadUploads(t *testing.T) {
	ctx := context.Background()
	origin := gittest.Init(t, map[string]string{"flake.nix": "committed"})
	checkout := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, "", "clone", "-q", origin, checkout)
	repo := newMirror(t, origin)

	if _, _, err := repo.ImportScratch(ctx, "main", strings.NewReader("")); err == nil {
		t.Fatal("accepted a non-sha rev")
	}

	// Pack as if the coordinator had an unpushed commit it has never seen.
	unpushed := gittest.Commit(t, checkout, "unpushed", map[string]string{"flake.nix": "unpushed"})
	gittest.Write(t, checkout, map[string]string{"flake.nix": "dirty"})
	wt, err := SnapshotWorktree(ctx, checkout)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := wt.Pack(ctx, []string{unpushed})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.ImportScratch(ctx, wt.SHA, bytes.NewReader(pack)); !errors.Is(err, ErrBadUpload) {
		t.Fatalf("ImportScratch = %v, want ErrBadUpload for missing history", err)
	}
	if left, _ := os.ReadDir(repo.workdir + "-scratch"); len(left) != 0 {
		t.Fatalf("rejected upload left %d scratch dir(s)", len(left))
	}
}
