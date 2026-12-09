package gitutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Hub-side git for integration branches (docs/design/epic-consolidator.md): merges made
// in the hub's shadow repo of a repo, a bare repository, in a temporary worktree of it
// that is always removed. Nothing here touches a machine or a remote.

// ErrMergeConflict: the merge has conflicts (MergeResult.Conflicts names the files).
var ErrMergeConflict = errors.New("the merge has conflicts")

// MergeResult is a merge into an integration branch: Commit is the new tip (the merged
// commit itself on a fast-forward), Conflicts the conflicting files of a merge that could
// not be made.
type MergeResult struct {
	Commit      string
	FastForward bool
	Conflicts   []string
}

// CommitSnapshotTree makes a real commit of a snapshot commit's tree on top of parent
// (its HEAD) with message, as Syre: the work a turn left uncommitted, committed on the
// hub without touching the machine it was done on.
func CommitSnapshotTree(ctx context.Context, repo, snapshot, parent, message string) (string, error) {
	if !ValidObjectName(snapshot) || !ValidObjectName(parent) {
		return "", fmt.Errorf("invalid commits %q %q", snapshot, parent)
	}
	return gitIn(ctx, repo, snapshotIdentity, nil, "commit-tree", snapshot+"^{tree}", "-p", parent, "-m", message)
}

// MergeIntoTip merges commit into tip in the repository repo (bare or not): a
// fast-forward when tip is an ancestor of commit, else a merge commit with message made
// in a temporary detached worktree of repo, as Syre. A merge with conflicts is aborted:
// the error is ErrMergeConflict and the result names the files. tip "" takes commit as
// it is.
func MergeIntoTip(ctx context.Context, repo, tip, commit, message string) (MergeResult, error) {
	if !ValidObjectName(commit) || (tip != "" && !ValidObjectName(tip)) {
		return MergeResult{}, fmt.Errorf("invalid commits %q %q", tip, commit)
	}
	if tip == "" || tip == commit {
		return MergeResult{Commit: commit, FastForward: true}, nil
	}
	if _, err := runGit(ctx, repo, "merge-base", "--is-ancestor", commit, tip); err == nil {
		return MergeResult{Commit: tip}, nil // in already
	}
	if _, err := runGit(ctx, repo, "merge-base", "--is-ancestor", tip, commit); err == nil {
		return MergeResult{Commit: commit, FastForward: true}, nil
	}
	tmp, err := os.MkdirTemp(TempDir(), "syre-integrate-")
	if err != nil {
		return MergeResult{}, err
	}
	_ = os.Remove(tmp) // git worktree add makes it
	if _, err := runGit(ctx, repo, "worktree", "add", "--detach", "-q", tmp, tip); err != nil {
		return MergeResult{}, fmt.Errorf("make a worktree for the merge: %w", err)
	}
	defer func() {
		cctx := context.WithoutCancel(ctx)
		if _, err := runGit(cctx, repo, "worktree", "remove", "--force", tmp); err != nil {
			_ = os.RemoveAll(tmp) // the worktree's files go whatever git thinks of them
		}
		_, _ = runGit(cctx, repo, "worktree", "prune") //nolint:errcheck // a stale entry is pruned by the next merge
	}()
	if _, err := gitIn(ctx, tmp, snapshotIdentity, nil, "merge", "--no-ff", "--no-edit", "-q", "-m", message, commit); err != nil {
		out, derr := runGitRaw(ctx, tmp, "diff", "--name-only", "--diff-filter=U", "-z")
		var files []string
		for f := range strings.SplitSeq(out, "\x00") {
			if f != "" {
				files = append(files, f)
			}
		}
		_, _ = runGit(ctx, tmp, "merge", "--abort") //nolint:errcheck // the worktree goes anyway
		if derr != nil || len(files) == 0 {
			return MergeResult{}, fmt.Errorf("merge %s into %s: %w", commit, tip, err)
		}
		return MergeResult{Conflicts: files}, fmt.Errorf("%w: %s", ErrMergeConflict, strings.Join(files, ", "))
	}
	head, err := runGit(ctx, tmp, "rev-parse", "HEAD")
	if err != nil {
		return MergeResult{}, err
	}
	return MergeResult{Commit: head}, nil
}

// SetBranch points refs/heads/<branch> of repo at commit, only if it is at old ("": it
// must not exist yet).
func SetBranch(ctx context.Context, repo, branch, commit, old string) error {
	if !ValidRef("heads/"+branch) || !ValidObjectName(commit) {
		return fmt.Errorf("invalid branch %q at %q", branch, commit)
	}
	args := []string{"update-ref", "refs/heads/" + branch, commit}
	if old != "" {
		args = append(args, old)
	} else {
		args = append(args, strings.Repeat("0", len(commit)))
	}
	_, err := runGit(ctx, repo, args...)
	return err
}

// FetchPrimaryRemote fetches the repository dir's primary remote (not syre-local).
func FetchPrimaryRemote(ctx context.Context, dir string) error {
	name, _ := primaryRemote(ctx, dir)
	if name == "" {
		return errors.New("the repository has no remote")
	}
	_, err := runGit(ctx, dir, "fetch", "-q", "--no-tags", name)
	return err
}

// StartMerge merges commit into the checkout dir without committing, as the checkout's
// user would: a clean merge is left staged, a conflicting one with its conflict markers
// and MERGE_HEAD, for an agent to finish with a commit.
func StartMerge(ctx context.Context, dir, commit string) error {
	if !ValidObjectName(commit) {
		return fmt.Errorf("invalid commit %q", commit)
	}
	if _, err := gitIn(ctx, dir, snapshotIdentity, nil, "merge", "--no-ff", "--no-commit", "-q", commit); err != nil {
		if _, herr := runGit(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD"); herr != nil {
			return err // not a conflict: the merge did not start
		}
	}
	return nil
}

// BranchTip is refs/heads/<branch> of repo ("" none).
func BranchTip(ctx context.Context, repo, branch string) string {
	sha, err := runGit(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}
