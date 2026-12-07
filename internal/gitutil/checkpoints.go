package gitutil

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// DecisionCheckpointRefPrefix is the private git ref namespace for lightweight decision
// checkpoints (SYR-7RDXB). Decision checkpoints are NEVER written as git tags so they
// never pollute release tags or CI triggers.
const DecisionCheckpointRefPrefix = "refs/syre/decisions/"

const decisionSnapshotCommitPrefix = "syre-decision-checkpoint:"

func validateCheckpointSID(sid string) error {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return fmt.Errorf("question SID is required for decision checkpoint")
	}
	if sid == "." || sid == ".." || strings.HasPrefix(sid, ".") || strings.HasSuffix(sid, ".") || strings.Contains(sid, "..") || strings.Contains(sid, "@{") {
		return fmt.Errorf("invalid question SID for decision checkpoint: %q", sid)
	}
	for _, r := range sid {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune(`/\\:~^?*[`, r) {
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

func runGitEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// CreateDecisionCheckpoint records the current worktree state under a private ref
// refs/syre/decisions/<questionSID> without mutating the working tree or real git index.
// When the worktree is clean, the ref points directly to HEAD. When uncommitted or
// untracked changes exist, it snapshots them via a temporary GIT_INDEX_FILE using
// git write-tree + git commit-tree. Never creates a git tag.
func CreateDecisionCheckpoint(ctx context.Context, dir, questionSID string) (ref string, sha string, err error) {
	questionSID = strings.TrimSpace(questionSID)
	if err := validateCheckpointSID(questionSID); err != nil {
		return "", "", err
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return "", "", fmt.Errorf("directory is not a git repository: %s", dir)
	}
	headSHA, err := runGit(ctx, dir, "rev-parse", "--verify", "HEAD")
	if err != nil || headSHA == "" {
		return "", "", fmt.Errorf("cannot capture checkpoint: repository has no HEAD commit")
	}

	ref = DecisionCheckpointRefPrefix + questionSID
	statusOut, err := runGitRaw(ctx, dir, "status", "--porcelain=v1", "-uall")
	if err != nil {
		return "", "", fmt.Errorf("check worktree status: %w", err)
	}

	if strings.TrimSpace(statusOut) == "" {
		if _, err := runGit(ctx, dir, "update-ref", ref, headSHA); err != nil {
			return "", "", fmt.Errorf("write checkpoint ref: %w", err)
		}
		return ref, headSHA, nil
	}

	// Dirty worktree: snapshot tracked modifications, deletions, and untracked files
	// using a temporary index file so the real .git/index and working tree are untouched.
	tmpFile, err := os.CreateTemp("", "syre-checkpoint-idx-*")
	if err != nil {
		return "", "", fmt.Errorf("create temp index: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()    // only its name is used: git creates the index there
	_ = os.Remove(tmpPath) // git cannot use an empty file as an index; one left here fails read-tree below
	defer os.Remove(tmpPath)

	env := []string{"GIT_INDEX_FILE=" + tmpPath}
	if _, err := runGitEnv(ctx, dir, env, "read-tree", "HEAD"); err != nil {
		return "", "", fmt.Errorf("populate temp index: %w", err)
	}
	if _, err := runGitEnv(ctx, dir, env, "add", "-A"); err != nil {
		return "", "", fmt.Errorf("stage snapshot in temp index: %w", err)
	}
	treeSHA, err := runGitEnv(ctx, dir, env, "write-tree")
	if err != nil || treeSHA == "" {
		return "", "", fmt.Errorf("write snapshot tree: %w", err)
	}

	var commitArgs []string
	if v, err := runGit(ctx, dir, "config", "--get", "user.name"); err != nil || v == "" {
		commitArgs = append(commitArgs, "-c", "user.name="+fallbackGitName)
	}
	if v, err := runGit(ctx, dir, "config", "--get", "user.email"); err != nil || v == "" {
		commitArgs = append(commitArgs, "-c", "user.email="+fallbackGitEmail)
	}
	commitArgs = append(commitArgs, "commit-tree", treeSHA, "-p", headSHA, "-m", decisionSnapshotCommitPrefix+" "+questionSID)
	commitSHA, err := runGitEnv(ctx, dir, env, commitArgs...)
	if err != nil || commitSHA == "" {
		return "", "", fmt.Errorf("create snapshot commit: %w", err)
	}
	if _, err := runGit(ctx, dir, "update-ref", ref, commitSHA); err != nil {
		return "", "", fmt.Errorf("write checkpoint ref: %w", err)
	}
	return ref, commitSHA, nil
}

// RevertToDecisionCheckpoint resets dir cleanly to the state captured in ref
// (refs/syre/decisions/<questionSID>). Returns an error if ref is gone/unreachable or
// if post-decision commits on the current branch have already been merged into the
// repository's default branch.
func RevertToDecisionCheckpoint(ctx context.Context, dir, ref string) error {
	ref = strings.TrimSpace(ref)
	if err := validateCheckpointRef(ref); err != nil {
		return err
	}
	if _, ok := IsGitRepo(ctx, dir); !ok {
		return fmt.Errorf("directory is not a git repository: %s", dir)
	}
	targetSHA, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil || targetSHA == "" {
		return fmt.Errorf("decision checkpoint %s not found or unreachable", ref)
	}

	msg, err := runGit(ctx, dir, "log", "-1", "--format=%B", targetSHA)
	if err != nil {
		// Without the message a snapshot reads as a plain commit, and HEAD would be reset
		// onto the synthetic snapshot commit.
		return fmt.Errorf("read decision checkpoint %s: %w", ref, err)
	}
	isSnapshot := strings.HasPrefix(strings.TrimSpace(msg), decisionSnapshotCommitPrefix)
	baseHeadSHA := targetSHA
	if isSnapshot {
		if parentSHA, pErr := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", targetSHA+"^"); pErr == nil && parentSHA != "" {
			baseHeadSHA = parentSHA
		}
	}

	if err := checkCheckpointNotMerged(ctx, dir, baseHeadSHA); err != nil {
		return err
	}

	if isSnapshot && baseHeadSHA != targetSHA {
		// Restore HEAD to the real pre-decision commit, clean post-decision files,
		// apply the exact snapshot tree to the working tree, and keep HEAD/index clean.
		if _, err := runGit(ctx, dir, "reset", "--hard", baseHeadSHA); err != nil {
			return fmt.Errorf("reset to pre-decision HEAD: %w", err)
		}
		if _, err := runGit(ctx, dir, "clean", "-fd"); err != nil {
			return fmt.Errorf("clean post-decision untracked files: %w", err)
		}
		if _, err := runGit(ctx, dir, "read-tree", "--reset", "-u", targetSHA); err != nil {
			return fmt.Errorf("restore checkpoint tree: %w", err)
		}
		if _, err := runGit(ctx, dir, "reset", "--mixed", baseHeadSHA); err != nil {
			return fmt.Errorf("restore index to pre-decision HEAD: %w", err)
		}
		return nil
	}

	if _, err := runGit(ctx, dir, "reset", "--hard", targetSHA); err != nil {
		return fmt.Errorf("reset to checkpoint: %w", err)
	}
	if _, err := runGit(ctx, dir, "clean", "-fd"); err != nil {
		return fmt.Errorf("clean post-decision untracked files: %w", err)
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
