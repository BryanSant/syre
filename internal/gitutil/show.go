package gitutil

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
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
	// The blob's bytes exactly as committed: no trailing newline trimmed, no textconv.
	out, err := RunWith(ctx, dir, RunOpts{}, "cat-file", "blob", rev+":"+path)
	if err != nil {
		return nil, false, err
	}
	return []byte(out), true, nil
}

// Tracked reports whether the work tree at dir's index has path (repo-relative,
// '/'-separated): the file, or anything under it when it is a directory.
func Tracked(ctx context.Context, dir, path string) (bool, error) {
	out, err := runGit(ctx, dir, "--literal-pathspecs", "ls-files", "--", path)
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// Ignored reports whether path (repo-relative, '/'-separated) is ignored in the work tree
// at dir (git check-ignore: a .gitignore, .git/info/exclude or core.excludesFile rule
// matches it, and it is not tracked).
func Ignored(ctx context.Context, dir, path string) (bool, error) {
	cmd := Command(ctx, dir, "check-ignore", "-q", "--", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("git check-ignore %s: %s", path, cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
}

// ChangedUnder reports whether the checkout at dir differs from commit base anywhere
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
	// .syre/pipeline.toml in the checkout would still be read.
	others, err := runGit(ctx, dir, "ls-files", "--others", "--", pathspec)
	if err != nil {
		return false, err
	}
	return others != "", nil
}

// ListFiles lists the files (blobs) under the directory path (repo-relative,
// '/'-separated) in commit rev of the repo at dir, recursively, in git's order; none when
// the commit has no such directory.
func ListFiles(ctx context.Context, dir, rev, path string) ([]string, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return nil, fmt.Errorf("no commit to list %s in", path)
	}
	out, err := runGit(ctx, dir, "ls-tree", "-r", "--name-only", "-z", rev, "--", strings.TrimSuffix(path, "/")+"/")
	if err != nil {
		return nil, err
	}
	var files []string
	for f := range strings.SplitSeq(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}
