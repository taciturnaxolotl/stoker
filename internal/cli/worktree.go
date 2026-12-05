package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// snapshotHere records the git or jj checkout in the current directory.
func snapshotHere(ctx context.Context, stderr io.Writer) (gitrepo.Worktree, error) {
	dir, err := os.Getwd()
	if err != nil {
		return gitrepo.Worktree{}, err
	}
	wt, err := gitrepo.SnapshotWorktree(ctx, dir)
	if n := len(wt.Untracked); err == nil && n > 0 {
		shown := strings.Join(wt.Untracked[:min(n, 5)], ", ")
		if n > 5 {
			shown += fmt.Sprintf(" and %d more", n-5)
		}
		hint := "git add -N"
		if wt.JJ {
			hint = "jj file track"
		}
		_, _ = fmt.Fprintf(stderr, "left out, untracked: %s (%s to include)\n", shown, hint)
	}
	return wt, err
}

// diffWorktree uploads wt without what the coordinator already has and diffs it.
func diffWorktree(ctx context.Context, client *CoordinatorClient, wt gitrepo.Worktree, nodes []string) (*protocol.DiffResponse, error) {
	basis, err := client.WorktreeBasis(ctx)
	if err != nil {
		if se := (*protocol.StatusError)(nil); errors.As(err, &se) && se.Code == http.StatusNotFound {
			return nil, errors.New("this coordinator does not accept uncommitted diffs (set allow_uncommitted_diff and update stoker)")
		}
		return nil, err
	}
	pack, err := wt.Pack(ctx, basis)
	if err != nil {
		return nil, err
	}
	return client.DiffWorktree(ctx, wt.SHA, nodes, pack)
}
