package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Worktree is a checkout recorded as a commit: the tracked files for git,
// the working-copy commit @ for jj.
type Worktree struct {
	SHA    string
	GitDir string
	// Untracked lists paths on disk that the snapshot leaves out.
	Untracked []string
	JJ        bool
}

// SnapshotWorktree records the checkout containing dir without moving any
// ref. When jj and git both claim dir, the nearer repository wins.
func SnapshotWorktree(ctx context.Context, dir string) (Worktree, error) {
	top, gitErr := gitString(ctx, dir, "rev-parse", "--show-toplevel")
	jjRoot, jjErr := jj(ctx, dir, "root", "--ignore-working-copy")
	var (
		src source
		err error
	)
	switch {
	case jjErr == nil && (gitErr != nil || within(top, string(jjRoot))):
		src, err = jjSource(ctx, dir)
	case gitErr != nil:
		return Worktree{}, gitErr
	default:
		src, err = gitSource(ctx, top)
	}
	if err != nil {
		return Worktree{}, err
	}
	return src.commit(ctx)
}

// within reports whether path is root or below it.
func within(root, path string) bool {
	root, path = filepath.Clean(root), filepath.Clean(strings.TrimSpace(path))
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// source is a checkout's tree and the commit it sits on ("" when unborn).
type source struct {
	gitDir, tree, parent string
	untracked            []string
	jj                   bool
}

// commit records src with a fixed identity, dated like its parent as Nix
// dates a dirty tree, so an unchanged checkout always yields the same commit.
func (src source) commit(ctx context.Context) (Worktree, error) {
	gitDir := "--git-dir=" + src.gitDir
	date := "1970-01-01T00:00:00Z"
	args := []string{gitDir, "commit-tree", src.tree, "-m", "stoker worktree"}
	if src.parent != "" {
		var err error
		if date, err = gitString(ctx, "", gitDir, "log", "-1", "--format=%cI", src.parent); err != nil {
			return Worktree{}, err
		}
		args = append(args, "-p", src.parent)
	}
	env := []string{
		"GIT_AUTHOR_NAME=stoker", "GIT_AUTHOR_EMAIL=stoker@localhost", "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=stoker", "GIT_COMMITTER_EMAIL=stoker@localhost", "GIT_COMMITTER_DATE=" + date,
	}
	sha, err := git(ctx, "", nil, env, args...)
	if err != nil {
		return Worktree{}, err
	}
	return Worktree{
		SHA:       strings.TrimSpace(string(sha)),
		GitDir:    src.gitDir,
		Untracked: src.untracked,
		JJ:        src.jj,
	}, nil
}

// jjSource reads the working-copy commit @.
func jjSource(ctx context.Context, dir string) (source, error) {
	// status snapshots the working copy into @ and is the only command that
	// reports untracked paths; later commands reuse that snapshot.
	status, err := jj(ctx, dir, "status")
	if err != nil {
		return source{}, err
	}
	out, err := jj(ctx, dir, "log", "--ignore-working-copy", "--no-graph", "-r", "@", "-T", `commit_id ++ " " ++ conflict`)
	if err != nil {
		return source{}, err
	}
	at, conflicted, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if conflicted == "true" {
		return source{}, errors.New("the jj working copy has unresolved conflicts; resolve them first")
	}
	gitDirOut, err := jj(ctx, dir, "git", "root", "--ignore-working-copy")
	if err != nil {
		return source{}, err
	}
	gitDir := strings.TrimSpace(string(gitDirOut))
	// %T and the first of %P: Nix sees a colocated @ as a dirty tree on @-.
	info, err := gitString(ctx, "", "--git-dir="+gitDir, "log", "-1", "--format=%T %P", at)
	if err != nil {
		return source{}, err
	}
	fields := strings.Fields(info)
	src := source{gitDir: gitDir, tree: fields[0], jj: true}
	if len(fields) > 1 {
		src.parent = fields[1]
	}
	for line := range strings.Lines(string(status)) {
		if path, ok := strings.CutPrefix(line, "? "); ok {
			src.untracked = append(src.untracked, strings.TrimSpace(path))
		}
	}
	return src, nil
}

// gitSource builds a tree from the tracked files as they are on disk.
func gitSource(ctx context.Context, top string) (source, error) {
	gitDir, err := gitString(ctx, top, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return source{}, err
	}
	if sparse, _ := gitString(ctx, top, "config", "--bool", "core.sparseCheckout"); sparse == "true" {
		return source{}, errors.New("sparse checkouts are not supported: files outside the cone would be left out")
	}
	parent, err := headCommit(ctx, top)
	if err != nil {
		return source{}, err
	}

	// Nix reads the tracked file list (intent-to-add included) from the
	// worktree, so build the tree from that list in a scratch index.
	tmp, err := os.MkdirTemp("", "stoker-index-")
	if err != nil {
		return source{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	files, err := git(ctx, top, nil, nil, "ls-files", "-z")
	if err != nil {
		return source{}, err
	}
	if _, err := git(ctx, top, bytes.NewReader(files), index, "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return source{}, err
	}
	tree, err := git(ctx, top, nil, index, "write-tree")
	if err != nil {
		return source{}, err
	}

	others, err := git(ctx, top, nil, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return source{}, err
	}
	src := source{gitDir: gitDir, tree: strings.TrimSpace(string(tree)), parent: parent}
	for path := range strings.SplitSeq(string(others), "\x00") {
		if path != "" {
			src.untracked = append(src.untracked, path)
		}
	}
	return src, nil
}

// headCommit returns HEAD, or "" when HEAD names a branch with no commits yet.
func headCommit(ctx context.Context, top string) (string, error) {
	sha, err := gitString(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err == nil {
		return sha, nil
	}
	branch, symErr := gitString(ctx, top, "symbolic-ref", "--quiet", "HEAD")
	if symErr != nil {
		return "", err
	}
	// show-ref exits 1 when the branch does not exist and 128 when it is broken.
	_, refErr := git(ctx, top, nil, nil, "show-ref", "--verify", "--quiet", branch)
	if exitErr := (*exec.ExitError)(nil); errors.As(refErr, &exitErr) && exitErr.ExitCode() == 1 {
		return "", nil
	}
	return "", err
}

// Pack returns a pack of the snapshot without objects reachable from
// exclude; commits the local repo lacks are skipped.
func (w Worktree) Pack(ctx context.Context, exclude []string) ([]byte, error) {
	var revs strings.Builder
	revs.WriteString(w.SHA + "\n")
	for _, c := range exclude {
		revs.WriteString("^" + c + "\n")
	}
	gitDir := "--git-dir=" + w.GitDir
	objects, err := git(ctx, "", strings.NewReader(revs.String()), nil, gitDir, "rev-list", "--objects", "--ignore-missing", "--stdin")
	if err != nil {
		return nil, err
	}
	return git(ctx, "", bytes.NewReader(objects), nil, gitDir, "pack-objects", "--stdout", "-q")
}
