package gitutil

import (
	"context"
	"fmt"
	"strings"
)

// ShowFile reads path (repo-relative, '/'-separated) as it is in commit rev of the repo
// at dir. found is false when the commit has no such file; a rev that is not a commit is
// an error.
func ShowFile(ctx context.Context, dir, rev, path string) (data []byte, found bool, err error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return nil, false, fmt.Errorf("no commit to read %s from", path)
	}
	if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
		return nil, false, fmt.Errorf("commit %s is not in %s", rev, dir)
	}
	if _, err := runGit(ctx, dir, "cat-file", "-e", rev+":"+path); err != nil {
		return nil, false, nil //nolint:nilerr // cat-file -e fails when the commit has no such file
	}
	out, err := runGitRaw(ctx, dir, "show", rev+":"+path)
	if err != nil {
		return nil, false, err
	}
	return []byte(out), true, nil
}

// ChangedUnder reports whether the worktree at dir differs from commit base anywhere
// under pathspec (a repo-relative directory): a commit since base, a staged or unstaged
// edit, or a new file, including an ignored one.
func ChangedUnder(ctx context.Context, dir, base, pathspec string) (bool, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return false, fmt.Errorf("no base commit to compare %s with", pathspec)
	}
	diff, err := runGit(ctx, dir, "diff", "--name-only", base, "--", pathspec)
	if err != nil {
		return false, err
	}
	if diff != "" {
		return true, nil
	}
	// --others without --exclude-standard lists ignored files too: an ignored
	// .syre/pipeline.toml in the worktree would still be read.
	others, err := runGit(ctx, dir, "ls-files", "--others", "--", pathspec)
	if err != nil {
		return false, err
	}
	return others != "", nil
}
