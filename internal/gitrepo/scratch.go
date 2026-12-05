package gitrepo

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ImportScratch indexes a pack whose tip is sha into a throwaway repository
// that borrows the mirror's objects. On success the caller must run cleanup.
// The mirror never sees the pack, so no Resolve can return it.
func (r *Repo) ImportScratch(ctx context.Context, sha string, pack io.Reader) (rev Rev, cleanup func(), err error) {
	if !fullSHAPattern.MatchString(sha) {
		return Rev{}, nil, fmt.Errorf("%w: rev must be a full lowercase commit sha, got %q", ErrBadUpload, sha)
	}
	r.mu.Lock()
	err = r.ensureCloned(ctx)
	r.mu.Unlock()
	if err != nil {
		return Rev{}, nil, err
	}

	root := r.workdir + "-scratch"
	// Leftovers from a crash are swept once per process.
	r.scratchOnce.Do(func() { _ = os.RemoveAll(root) })
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Rev{}, nil, err
	}
	dir, err := os.MkdirTemp(root, "diff-")
	if err != nil {
		return Rev{}, nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := r.fillScratch(ctx, dir, sha, pack); err != nil {
		cleanup()
		return Rev{}, nil, err
	}
	return newRev(dir, sha), cleanup, nil
}

func (r *Repo) fillScratch(ctx context.Context, dir, sha string, pack io.Reader) error {
	if _, err := git(ctx, dir, nil, nil, "init", "--quiet"); err != nil {
		return err
	}
	// Borrowed objects can vanish if origin force-pushes and the mirror gcs mid-diff; that diff just fails.
	alternates := filepath.Join(dir, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(filepath.Join(r.workdir, ".git", "objects")+"\n"), 0o644); err != nil {
		return err
	}
	// --strict refuses a pack that leaves sha's history incomplete.
	// LC_ALL=C keeps the diagnostics isPackRejection reads in English.
	if _, err := git(ctx, dir, pack, []string{"LC_ALL=C"}, "index-pack", "--stdin", "--strict"); err != nil {
		if isPackRejection(err) {
			return fmt.Errorf("%w: %w", ErrBadUpload, err)
		}
		return err
	}
	kind, err := git(ctx, dir, strings.NewReader(sha+"\n"), nil, "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return err
	}
	// A missing object prints "<sha> missing" whatever the format.
	if got := strings.TrimSpace(string(kind)); got != "commit" {
		return fmt.Errorf("%w: %s is %q in the pack, not a commit", ErrBadUpload, sha, got)
	}
	_, err = git(ctx, dir, nil, nil, "update-ref", "refs/heads/diff", sha)
	return err
}

// packRejections are index-pack's complaints about the pack itself. The
// upload is already on disk, so even early EOF means it arrived truncated.
var packRejections = []string{
	"early EOF",
	"did not receive expected object",
	"pack has bad object",
	"pack signature mismatch",
	"pack version",
	"pack is corrupted",
	"fsck error",
	"unknown object type",
	"inflate returned",
}

func isPackRejection(err error) bool {
	msg := err.Error()
	return slices.ContainsFunc(packRejections, func(s string) bool { return strings.Contains(msg, s) })
}
