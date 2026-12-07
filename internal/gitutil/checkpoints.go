package gitutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// DecisionCheckpointRefPrefix is the private git ref namespace for lightweight decision
// checkpoints (SYR-7RDXB). Decision checkpoints are NEVER written as git tags so they
// never pollute release tags or CI triggers.
const DecisionCheckpointRefPrefix = "refs/syre/decisions/"

func validateCheckpointSID(sid string) error {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return fmt.Errorf("question SID is required for decision checkpoint")
	}
	if sid == "." || sid == ".." || strings.HasPrefix(sid, ".") || strings.HasSuffix(sid, ".") || strings.Contains(sid, "..") || strings.Contains(sid, "@{") {
		return fmt.Errorf("invalid question SID for decision checkpoint: %q", sid)
	}
	for _, r := range sid {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune(`/\:~^?*[`, r) {
			return fmt.Errorf("invalid question SID for decision checkpoint: %q", sid)
		}
	}
	return nil
}

func validateCheckpointRef(ref string) error {
	if !strings.HasPrefix(ref, DecisionCheckpointRefPrefix) {
		return fmt.Errorf("invalid decision checkpoint ref %q: must start with %s", ref, DecisionCheckpointRefPrefix)
	}
	return validateCheckpointSID(strings.TrimPrefix(ref, DecisionCheckpointRefPrefix))
}

// CreateDecisionCheckpoint records the current worktree state under the private ref
// refs/syre/decisions/<questionSID> (a SnapshotDecision snapshot: CreateWorktreeSnapshot)
// without changing the working tree, the real index or HEAD. Never creates a git tag.
func CreateDecisionCheckpoint(ctx context.Context, dir, questionSID string) (ref string, sha string, err error) {
	questionSID = strings.TrimSpace(questionSID)
	if err := validateCheckpointSID(questionSID); err != nil {
		return "", "", err
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return "", "", fmt.Errorf("directory is not a git repository: %s", dir)
	}
	ref = DecisionCheckpointRefPrefix + questionSID
	snap, err := CreateWorktreeSnapshot(ctx, dir, ref, SnapshotOptions{Kind: SnapshotDecision, Label: questionSID})
	if err != nil {
		return "", "", fmt.Errorf("cannot capture checkpoint: %w", err)
	}
	return ref, snap.Commit, nil
}

// RevertToDecisionCheckpoint resets dir to the state captured in ref
// (refs/syre/decisions/<questionSID>; RevertToSnapshot). It refuses a ref that is gone
// and a branch whose commits are already merged into the default branch.
func RevertToDecisionCheckpoint(ctx context.Context, dir, ref string) error {
	ref = strings.TrimSpace(ref)
	if err := validateCheckpointRef(ref); err != nil {
		return err
	}
	if err := RevertToSnapshot(ctx, dir, ref); err != nil {
		if errors.Is(err, ErrSnapshotMissing) {
			return fmt.Errorf("decision checkpoint %s not found or unreachable", ref)
		}
		return err
	}
	return nil
}

// checkCheckpointNotMerged refuses to revert if the current feature branch has post-decision
// commits that are already merged into the repository's default branch.
func checkCheckpointNotMerged(ctx context.Context, dir, baseHeadSHA string) error {
	// The check fails closed: a HEAD it cannot read is not a HEAD it may reset.
	curHead, err := runGit(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("cannot revert: read HEAD: %w", err)
	}
	if curHead == baseHeadSHA {
		return nil
	}
	curBranch, err := runGit(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("cannot revert: read the current branch: %w", err)
	}
	if curBranch == "HEAD" {
		return nil // detached: no branch to check
	}
	defBranch := detectDefaultBranchName(ctx, dir)
	if defBranch == "" || defBranch == curBranch {
		return nil
	}
	for _, candidate := range []string{"refs/heads/" + defBranch, "refs/remotes/origin/" + defBranch} {
		if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err != nil {
			continue
		}
		if _, ancErr := runGit(ctx, dir, "merge-base", "--is-ancestor", curHead, candidate); ancErr == nil {
			return fmt.Errorf("cannot revert: branch %s is already merged into %s", curBranch, defBranch)
		}
	}
	return nil
}

func detectDefaultBranchName(ctx context.Context, dir string) string {
	if out, err := runGit(ctx, dir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil && out != "" {
		if name := strings.TrimPrefix(out, "refs/remotes/origin/"); name != out && name != "" {
			return name
		}
	}
	for _, name := range []string{"main", "master"} {
		if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+name+"^{commit}"); err == nil {
			return name
		}
	}
	return ""
}

// ReapDecisionCheckpoints deletes all private refs under refs/syre/decisions/* in dir.
// Idempotent: returns nil if dir is not a git repo or has no decision checkpoints.
func ReapDecisionCheckpoints(ctx context.Context, dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return nil
	}
	out, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname)", DecisionCheckpointRefPrefix)
	if err != nil {
		return fmt.Errorf("list decision checkpoints: %w", err)
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	var firstErr error
	for _, line := range strings.Split(out, "\n") {
		ref := strings.TrimSpace(line)
		if !strings.HasPrefix(ref, DecisionCheckpointRefPrefix) {
			continue
		}
		if _, delErr := runGit(ctx, dir, "update-ref", "-d", ref); delErr != nil && firstErr == nil {
			firstErr = delErr
		}
	}
	return firstErr
}
