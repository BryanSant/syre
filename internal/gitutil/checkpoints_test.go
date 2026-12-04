package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initCheckpointTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	mustGit := func(args ...string) string {
		t.Helper()
		out, err := runGit(ctx, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	mustGit("init", "-b", "main")
	mustGit("config", "user.name", "Test User")
	mustGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "delete-me.txt"), []byte("keep-for-now\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit("add", "-A")
	mustGit("commit", "-m", "initial commit")
	return dir
}

func assertNoGitTags(t *testing.T, dir string) {
	t.Helper()
	tags, err := runGit(context.Background(), dir, "tag", "-l")
	if err != nil {
		t.Fatalf("git tag -l: %v", err)
	}
	if strings.TrimSpace(tags) != "" {
		t.Fatalf("expected zero git tags, got %q", tags)
	}
}

func TestCheckpointCleanWorktreeCreateAndRevert(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()

	headBefore, err := CurrentSHA(ctx, dir)
	if err != nil || headBefore == "" {
		t.Fatalf("CurrentSHA: %q err=%v", headBefore, err)
	}

	ref, sha, err := CreateDecisionCheckpoint(ctx, dir, "q-clean1")
	if err != nil {
		t.Fatalf("CreateDecisionCheckpoint: %v", err)
	}
	if ref != DecisionCheckpointRefPrefix+"q-clean1" {
		t.Fatalf("unexpected ref %q", ref)
	}
	if sha != headBefore {
		t.Fatalf("clean checkpoint sha=%q want HEAD=%q", sha, headBefore)
	}
	assertNoGitTags(t, dir)

	// Simulate post-decision work: a new commit + dirty edit + new untracked file.
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("v2-after-decision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "add", "base.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "commit", "-m", "post-decision commit"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra-untracked.txt"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RevertToDecisionCheckpoint(ctx, dir, ref); err != nil {
		t.Fatalf("RevertToDecisionCheckpoint: %v", err)
	}

	headAfter, _ := CurrentSHA(ctx, dir)
	if headAfter != headBefore {
		t.Fatalf("HEAD after revert = %q, want %q", headAfter, headBefore)
	}
	got, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	if err != nil || string(got) != "v1\n" {
		t.Fatalf("base.txt after revert = %q err=%v, want v1", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "extra-untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected extra-untracked.txt to be removed on revert, err=%v", err)
	}
	assertNoGitTags(t, dir)
}

func TestCheckpointDirtyWorktreeNoMutationAndExactRevert(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()

	headBefore, _ := CurrentSHA(ctx, dir)

	// Prepare dirty state:
	// 1. Staged modification to base.txt
	// 2. Unstaged modification to base.txt on top of staged
	// 3. Deleted tracked file delete-me.txt
	// 4. Untracked file draft.txt
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("staged-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "add", "base.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("staged-line\nunstaged-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "delete-me.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("pre-decision untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	statusBefore, err := runGitRaw(ctx, dir, "status", "--porcelain=v1", "-uall")
	if err != nil {
		t.Fatal(err)
	}
	cachedDiffBefore, err := runGitRaw(ctx, dir, "diff", "--cached")
	if err != nil {
		t.Fatal(err)
	}

	ref, sha, err := CreateDecisionCheckpoint(ctx, dir, "q-dirty1")
	if err != nil {
		t.Fatalf("CreateDecisionCheckpoint(dirty): %v", err)
	}
	if ref != DecisionCheckpointRefPrefix+"q-dirty1" {
		t.Fatalf("unexpected ref %q", ref)
	}
	if sha == "" || sha == headBefore {
		t.Fatalf("dirty checkpoint should create snapshot commit distinct from HEAD=%q, got %q", headBefore, sha)
	}
	assertNoGitTags(t, dir)

	// Verify working tree, real index, and HEAD were NOT mutated by checkpoint capture.
	headNow, _ := CurrentSHA(ctx, dir)
	if headNow != headBefore {
		t.Fatalf("HEAD mutated during checkpoint: got %q want %q", headNow, headBefore)
	}
	statusAfter, _ := runGitRaw(ctx, dir, "status", "--porcelain=v1", "-uall")
	if statusAfter != statusBefore {
		t.Fatalf("git status mutated during checkpoint:\nbefore: %q\nafter:  %q", statusBefore, statusAfter)
	}
	cachedDiffAfter, _ := runGitRaw(ctx, dir, "diff", "--cached")
	if cachedDiffAfter != cachedDiffBefore {
		t.Fatalf("staged index mutated during checkpoint:\nbefore: %q\nafter:  %q", cachedDiffBefore, cachedDiffAfter)
	}

	// Simulate post-decision changes: modify files, commit them, and add another untracked file.
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("wrong-direction\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "post-decision.txt"), []byte("bad work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "commit", "-m", "agent went down wrong path"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "post-untracked.txt"), []byte("temp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Revert to the dirty checkpoint.
	if err := RevertToDecisionCheckpoint(ctx, dir, ref); err != nil {
		t.Fatalf("RevertToDecisionCheckpoint(dirty): %v", err)
	}

	// HEAD must be back at the real pre-decision commit (NOT the synthetic snapshot commit).
	headReverted, _ := CurrentSHA(ctx, dir)
	if headReverted != headBefore {
		t.Fatalf("HEAD after dirty revert = %q, want original pre-decision HEAD %q", headReverted, headBefore)
	}
	gotBase, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	if err != nil || string(gotBase) != "staged-line\nunstaged-line\n" {
		t.Fatalf("base.txt after revert = %q err=%v", string(gotBase), err)
	}
	gotDraft, err := os.ReadFile(filepath.Join(dir, "draft.txt"))
	if err != nil || string(gotDraft) != "pre-decision untracked\n" {
		t.Fatalf("draft.txt after revert = %q err=%v", string(gotDraft), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "delete-me.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected delete-me.txt to remain deleted after revert, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "post-decision.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected post-decision.txt to be removed after revert, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "post-untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected post-untracked.txt to be removed after revert, err=%v", err)
	}
	assertNoGitTags(t, dir)
}

func TestCheckpointRevertErrorsAndReap(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()

	// Invalid ref namespace rejected.
	if err := RevertToDecisionCheckpoint(ctx, dir, "refs/heads/main"); err == nil {
		t.Fatalf("expected error for non-decision ref")
	}
	// Missing ref rejected.
	if err := RevertToDecisionCheckpoint(ctx, dir, DecisionCheckpointRefPrefix+"q-missing"); err == nil {
		t.Fatalf("expected error for missing ref")
	}

	// Already-merged feature branch refuses revert.
	if _, err := runGit(ctx, dir, "checkout", "-b", "syre/tk-merged"); err != nil {
		t.Fatal(err)
	}
	refMerged, _, err := CreateDecisionCheckpoint(ctx, dir, "q-merged")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("merged-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "add", "base.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "commit", "-m", "feature commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "merge", "--ff-only", "syre/tk-merged"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, dir, "checkout", "syre/tk-merged"); err != nil {
		t.Fatal(err)
	}
	if err := RevertToDecisionCheckpoint(ctx, dir, refMerged); err == nil || !strings.Contains(err.Error(), "already merged") {
		t.Fatalf("expected already-merged error, got %v", err)
	}

	// Create a second checkpoint and verify ReapDecisionCheckpoints removes all refs/syre/decisions/*.
	if _, _, err := CreateDecisionCheckpoint(ctx, dir, "q-second"); err != nil {
		t.Fatal(err)
	}
	if err := ReapDecisionCheckpoints(ctx, dir); err != nil {
		t.Fatalf("ReapDecisionCheckpoints: %v", err)
	}
	remaining, err := runGit(ctx, dir, "for-each-ref", "--format=%(refname)", DecisionCheckpointRefPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(remaining) != "" {
		t.Fatalf("expected all decision refs to be reaped, got %q", remaining)
	}
	// Branch refs still intact.
	if _, err := runGit(ctx, dir, "rev-parse", "--verify", "refs/heads/main"); err != nil {
		t.Fatalf("main branch ref unexpectedly affected: %v", err)
	}
}
