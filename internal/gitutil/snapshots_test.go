package gitutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeSnapFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func turnRef(t *testing.T, seq int, kind SnapshotKind) string {
	t.Helper()
	ref, err := TurnRef("c1abc", seq, "api", kind)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// A clean tree's snapshot is HEAD; nothing of the user's changes.
func TestSnapshotCleanTreeIsHead(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	head := mustRunGit(t, dir, "rev-parse", "HEAD")
	snap, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 1, SnapshotTurnBefore), SnapshotOptions{Kind: SnapshotTurnBefore})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Commit != head || snap.Head != head || snap.Dirty() || snap.Tree != mustRunGit(t, dir, "rev-parse", "HEAD^{tree}") {
		t.Fatalf("clean snapshot %+v, HEAD %s", snap, head)
	}
	if got := mustRunGit(t, dir, "rev-parse", snap.Ref); got != head {
		t.Fatalf("ref points at %s", got)
	}
	assertNoGitTags(t, dir)
}

// A dirty tree: modified, staged, deleted and untracked files are in the snapshot; the
// user's index, working tree and HEAD stay as they were; an unchanged tree reuses the
// commit; renames show in the diff.
func TestSnapshotDirtyTreeAndDiff(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	head := mustRunGit(t, dir, "rev-parse", "HEAD")
	writeSnapFile(t, dir, "base.txt", "v2\n")
	writeSnapFile(t, dir, "staged.txt", "staged\n")
	mustRunGit(t, dir, "add", "staged.txt")
	writeSnapFile(t, dir, "new dir/untracked file.txt", "new\n")
	if err := os.Remove(filepath.Join(dir, "delete-me.txt")); err != nil {
		t.Fatal(err)
	}
	writeSnapFile(t, dir, ".gitignore", "*.log\n")
	writeSnapFile(t, dir, "ignored.log", "noise\n")
	statusBefore := mustRunGit(t, dir, "status", "--porcelain")

	snap, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter, Label: "c1abc/1"})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Dirty() || snap.Head != head || mustRunGit(t, dir, "rev-parse", snap.Commit+"^") != head {
		t.Fatalf("dirty snapshot %+v", snap)
	}
	if ok, err := IsSnapshotCommit(ctx, dir, snap.Commit); err != nil || !ok {
		t.Fatalf("snapshot commit not marked: %v %v", ok, err)
	}
	if got := mustRunGit(t, dir, "status", "--porcelain"); got != statusBefore || mustRunGit(t, dir, "rev-parse", "HEAD") != head {
		t.Fatalf("the snapshot changed the checkout:\n%s\nwas\n%s", got, statusBefore)
	}
	files := mustRunGit(t, dir, "ls-tree", "-r", "--name-only", snap.Commit)
	for _, want := range []string{"base.txt", "staged.txt", "new dir/untracked file.txt", ".gitignore"} {
		if !strings.Contains(files, want) {
			t.Fatalf("%s missing from the snapshot:\n%s", want, files)
		}
	}
	if strings.Contains(files, "delete-me.txt") || strings.Contains(files, "ignored.log") {
		t.Fatalf("deleted or ignored file in the snapshot:\n%s", files)
	}

	// Nothing changed since: the same commit, no new object.
	again, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 2, SnapshotTurnBefore), SnapshotOptions{Kind: SnapshotTurnBefore, Prev: &snap})
	if err != nil {
		t.Fatal(err)
	}
	if again.Commit != snap.Commit || !again.Reused {
		t.Fatalf("unchanged tree made a new snapshot: %+v vs %+v", again, snap)
	}

	// A rename and an edit after it.
	if err := os.Rename(filepath.Join(dir, "base.txt"), filepath.Join(dir, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	writeSnapFile(t, dir, "staged.txt", "staged\nmore\n")
	next, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 2, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter, Prev: &again})
	if err != nil {
		t.Fatal(err)
	}
	diff, err := DiffSnapshots(ctx, dir, again.Commit, next.Commit)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]FileChange{}
	for _, f := range diff.Files {
		byPath[f.Path] = f
	}
	if r := byPath["renamed.txt"]; r.Status != FileRenamed || r.OldPath != "base.txt" || r.NewBlob == "" {
		t.Fatalf("rename: %+v (all %+v)", r, diff.Files)
	}
	if m := byPath["staged.txt"]; m.Status != FileModified || m.Insertions != 1 || m.Deletions != 0 {
		t.Fatalf("edit: %+v", m)
	}
	if diff.Stats.FilesChanged != 2 || diff.Stats.Insertions != 1 {
		t.Fatalf("stats %+v", diff.Stats)
	}

	// From HEAD: the deletion, the additions.
	whole, err := DiffSnapshots(ctx, dir, head, snap.Commit)
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]FileStatus{}
	for _, f := range whole.Files {
		statuses[f.Path] = f.Status
	}
	if statuses["delete-me.txt"] != FileDeleted || statuses["new dir/untracked file.txt"] != FileAdded || statuses["base.txt"] != FileModified {
		t.Fatalf("diff from HEAD: %+v", whole.Files)
	}

	// Files at a commit: the content, a missing one, a refused path.
	f, err := ReadFileAtCommit(ctx, dir, snap.Commit, "new dir/untracked file.txt", 0)
	if err != nil || !f.Exists || string(f.Data) != "new\n" || f.Binary || f.Truncated {
		t.Fatalf("read file: %+v %v", f, err)
	}
	if f, err := ReadFileAtCommit(ctx, dir, head, "new dir/untracked file.txt", 0); err != nil || f.Exists {
		t.Fatalf("missing file: %+v %v", f, err)
	}
	if f, err := ReadFileAtCommit(ctx, dir, snap.Commit, "base.txt", 2); err != nil || string(f.Data) != "v2" || !f.Truncated || f.Size != 3 {
		t.Fatalf("truncated file: %+v %v", f, err)
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "a//b", "a/./b", `a\b`, ""} {
		if _, err := ReadFileAtCommit(ctx, dir, snap.Commit, bad, 0); err == nil {
			t.Fatalf("path %q was read", bad)
		}
	}
	if _, err := DiffSnapshots(ctx, dir, "--output=/tmp/x", snap.Commit); err == nil {
		t.Fatal("an option as a commit was accepted")
	}
}

// Files over the per-file cap and past the total cap are left out and recorded.
func TestSnapshotCaps(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	writeSnapFile(t, dir, "big.bin", strings.Repeat("x", 2000))
	writeSnapFile(t, dir, "a.txt", strings.Repeat("a", 600))
	writeSnapFile(t, dir, "b.txt", strings.Repeat("b", 600))
	writeSnapFile(t, dir, "base.txt", strings.Repeat("c", 2000)) // tracked and over the cap: HEAD's version stays
	snap, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter,
		Limits: SnapshotLimits{MaxFileBytes: 1000, MaxTotalBytes: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]SkipReason{}
	for _, s := range snap.Skipped {
		reasons[s.Path] = s.Reason
	}
	if reasons["big.bin"] != SkipFileTooLarge || reasons["base.txt"] != SkipFileTooLarge || len(snap.Skipped) != 3 || snap.Bytes != 600 {
		t.Fatalf("skipped %+v, bytes %d", snap.Skipped, snap.Bytes)
	}
	files := mustRunGit(t, dir, "ls-tree", "-r", "--name-only", snap.Commit)
	if strings.Contains(files, "big.bin") || (strings.Contains(files, "a.txt") == strings.Contains(files, "b.txt")) {
		t.Fatalf("files in the snapshot:\n%s", files)
	}
	if got := mustRunGit(t, dir, "show", snap.Commit+":base.txt"); got != "v1" {
		t.Fatalf("a skipped tracked file kept %q", got)
	}

	// Only skipped files changed: a commit of HEAD's tree that names them.
	dir2 := initCheckpointTestRepo(t)
	writeSnapFile(t, dir2, "big.bin", strings.Repeat("x", 2000))
	only, err := CreateCheckoutSnapshot(ctx, dir2, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter, Limits: SnapshotLimits{MaxFileBytes: 1000}})
	if err != nil || !only.Dirty() || only.Tree != mustRunGit(t, dir2, "rev-parse", "HEAD^{tree}") || len(only.Skipped) != 1 {
		t.Fatalf("only skipped: %+v %v", only, err)
	}
}

// Reverting leaves the files a snapshot skipped as they are: it has no copy of them.
func TestRevertKeepsSkippedFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, onlySkipped := range []bool{false, true} {
		dir := initCheckpointTestRepo(t)
		writeSnapFile(t, dir, "data/big.bin", strings.Repeat("x", 2000))
		writeSnapFile(t, dir, "base.txt", strings.Repeat("c", 2000)) // tracked, changed, skipped
		if !onlySkipped {
			writeSnapFile(t, dir, "small.txt", "small\n")
		}
		snap, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter,
			Limits: SnapshotLimits{MaxFileBytes: 1000}})
		if err != nil || len(snap.Skipped) != 2 {
			t.Fatalf("snapshot %+v %v", snap, err)
		}
		writeSnapFile(t, dir, "later.txt", "later\n")
		if err := RevertToSnapshot(ctx, dir, snap.Ref); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "later.txt")); !os.IsNotExist(err) {
			t.Fatalf("later.txt survived: %v", err)
		}
		big, _ := os.ReadFile(filepath.Join(dir, "data", "big.bin"))
		base, _ := os.ReadFile(filepath.Join(dir, "base.txt"))
		if len(big) != 2000 || len(base) != 2000 {
			t.Fatalf("only skipped %v: big.bin %d bytes, base.txt %d bytes", onlySkipped, len(big), len(base))
		}
		if gitDir := mustRunGit(t, dir, "rev-parse", "--absolute-git-dir"); func() bool {
			m, _ := filepath.Glob(filepath.Join(gitDir, "syre-revert-keep-*"))
			return len(m) > 0
		}() {
			t.Fatal("the set-aside directory was left behind")
		}
	}
}

func TestSnapshotSkippedIgnoresPathsOutsideTheCheckout(t *testing.T) {
	t.Parallel()
	msg := "syre-snapshot:turn_after\n\n" + skippedTrailer + `"a/b.bin"` + "\n" + skippedTrailer + `"../../etc/passwd"` +
		"\n" + skippedTrailer + `"/etc/passwd"` + "\n" + skippedTrailer + "unquoted"
	if got := snapshotSkipped(msg); !slices.Equal(got, []string{"a/b.bin"}) {
		t.Fatalf("skipped = %q", got)
	}
}

// A snapshot past its budget fails with ErrSnapshotBudget and writes no ref.
func TestSnapshotBudget(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	writeSnapFile(t, dir, "base.txt", "v2\n")
	ref := turnRef(t, 1, SnapshotTurnAfter)
	_, err := CreateCheckoutSnapshot(context.Background(), dir, ref, SnapshotOptions{Kind: SnapshotTurnAfter, Budget: time.Nanosecond})
	if !errors.Is(err, ErrSnapshotBudget) {
		t.Fatalf("err %v", err)
	}
	if _, err := runGit(context.Background(), dir, "rev-parse", "--verify", "--quiet", ref); err == nil {
		t.Fatal("a ref was written past the budget")
	}
}

// Reverting to a turn's snapshot restores commits and uncommitted work exactly; a
// merged branch is refused.
func TestRevertToSnapshot(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	mustRunGit(t, dir, "checkout", "-q", "-b", "syre/issue-1")
	writeSnapFile(t, dir, "base.txt", "turn1\n")
	writeSnapFile(t, dir, "wip.txt", "wip\n")
	turn1, err := CreateCheckoutSnapshot(ctx, dir, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter})
	if err != nil {
		t.Fatal(err)
	}
	// Turn 2 commits, edits and adds more.
	mustRunGit(t, dir, "add", "-A")
	mustRunGit(t, dir, "commit", "-q", "-m", "turn 2")
	writeSnapFile(t, dir, "later.txt", "later\n")
	writeSnapFile(t, dir, "base.txt", "turn2\n")

	if err := RevertToSnapshot(ctx, dir, turn1.Ref); err != nil {
		t.Fatal(err)
	}
	if head := mustRunGit(t, dir, "rev-parse", "HEAD"); head != turn1.Head {
		t.Fatalf("HEAD %s, want %s", head, turn1.Head)
	}
	if _, err := os.Stat(filepath.Join(dir, "later.txt")); !os.IsNotExist(err) {
		t.Fatalf("later.txt survived: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "base.txt"))
	w, _ := os.ReadFile(filepath.Join(dir, "wip.txt"))
	if string(b) != "turn1\n" || string(w) != "wip\n" {
		t.Fatalf("restored %q %q", b, w)
	}
	status := mustRunGit(t, dir, "status", "--porcelain")
	if !strings.Contains(status, "M base.txt") || !strings.Contains(status, "?? wip.txt") {
		t.Fatalf("the changes are not uncommitted again:\n%s", status)
	}

	// A branch merged into main is not rewritten.
	writeSnapFile(t, dir, "wip.txt", "x\n")
	mustRunGit(t, dir, "add", "-A")
	mustRunGit(t, dir, "commit", "-q", "-m", "done")
	mustRunGit(t, dir, "checkout", "-q", "main")
	mustRunGit(t, dir, "merge", "-q", "--ff-only", "syre/issue-1")
	mustRunGit(t, dir, "checkout", "-q", "syre/issue-1")
	if err := RevertToSnapshot(ctx, dir, turn1.Ref); err == nil || !strings.Contains(err.Error(), "already merged") {
		t.Fatalf("revert of a merged branch: %v", err)
	}
	if err := RevertToSnapshot(ctx, dir, "refs/heads/main"); err == nil {
		t.Fatal("a branch was accepted as a snapshot")
	}
	if err := RevertToSnapshot(ctx, dir, strings.Repeat("a", 40)); !errors.Is(err, ErrSnapshotMissing) {
		t.Fatalf("missing snapshot: %v", err)
	}
}

// Bundles carry snapshots between repositories incrementally; a checkout of a
// snapshot elsewhere equals the original; reaping deletes a chat's refs.
func TestSnapshotBundleCheckoutAndReap(t *testing.T) {
	t.Parallel()
	src := initCheckpointTestRepo(t)
	ctx := context.Background()
	base := mustRunGit(t, src, "rev-parse", "HEAD")
	writeSnapFile(t, src, "base.txt", "changed\n")
	writeSnapFile(t, src, "new.txt", "new\n")
	mustRunGit(t, src, "add", "new.txt")
	before, err := CreateCheckoutSnapshot(ctx, src, turnRef(t, 1, SnapshotTurnBefore), SnapshotOptions{Kind: SnapshotTurnBefore})
	if err != nil {
		t.Fatal(err)
	}
	writeSnapFile(t, src, "more.txt", "more\n")
	after, err := CreateCheckoutSnapshot(ctx, src, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter})
	if err != nil {
		t.Fatal(err)
	}

	// A bare shadow that has the base: an incremental bundle.
	shadow := filepath.Join(t.TempDir(), "shadow.git")
	mustRunGit(t, filepath.Dir(shadow), "init", "-q", "--bare", shadow)
	mustRunGit(t, src, "push", "-q", shadow, "main")
	file := filepath.Join(t.TempDir(), "turn.bundle")
	ok, err := WriteSnapshotBundle(ctx, src, file, []string{before.Ref, after.Ref}, []string{base, strings.Repeat("b", 40)})
	if err != nil || !ok {
		t.Fatalf("bundle: %v %v", ok, err)
	}
	if err := FetchSnapshotBundle(ctx, shadow, file); err != nil {
		t.Fatal(err)
	}
	if got := mustRunGit(t, shadow, "rev-parse", after.Ref); got != after.Commit {
		t.Fatalf("shadow has %s", got)
	}
	// Everything there: no bundle.
	if ok, err := WriteSnapshotBundle(ctx, src, file+"2", []string{before.Ref, after.Ref}, []string{after.Commit, before.Commit}); err != nil || ok {
		t.Fatalf("nothing new bundled: %v %v", ok, err)
	}
	// A repository without the base cannot take the incremental bundle.
	empty := filepath.Join(t.TempDir(), "empty.git")
	mustRunGit(t, filepath.Dir(empty), "init", "-q", "--bare", empty)
	if err := FetchSnapshotBundle(ctx, empty, file); !errors.Is(err, ErrBundlePrerequisite) {
		t.Fatalf("missing prerequisite: %v", err)
	}

	// The diff the hub reads from its shadow equals the one in the checkout.
	d1, err := DiffSnapshots(ctx, shadow, before.Commit, after.Commit)
	if err != nil || len(d1.Files) != 1 || d1.Files[0].Path != "more.txt" {
		t.Fatalf("shadow diff %+v %v", d1, err)
	}

	// Another clone checks the snapshot out: the files equal the source's.
	other := filepath.Join(t.TempDir(), "other")
	mustRunGit(t, filepath.Dir(other), "clone", "-q", src, other)
	full := filepath.Join(t.TempDir(), "full.bundle")
	if ok, err := WriteSnapshotBundle(ctx, shadow, full, []string{after.Ref}, []string{base}); err != nil || !ok {
		t.Fatalf("bundle from the shadow: %v %v", ok, err)
	}
	if err := FetchSnapshotBundle(ctx, other, full); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "fork", "api")
	if err := CheckoutSnapshot(ctx, other, wt, "syre/fork/c2", after.Commit); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"base.txt", "new.txt", "more.txt"} {
		a, _ := os.ReadFile(filepath.Join(src, name))
		b, err := os.ReadFile(filepath.Join(wt, name))
		if err != nil || string(a) != string(b) {
			t.Fatalf("%s: %q vs %q (%v)", name, b, a, err)
		}
	}
	if _, err := os.Stat(filepath.Join(wt, "delete-me.txt")); err != nil {
		t.Fatalf("delete-me.txt: %v", err)
	}
	if head := mustRunGit(t, wt, "rev-parse", "HEAD"); head != base {
		t.Fatalf("fork HEAD %s, want %s", head, base)
	}
	if branch := mustRunGit(t, wt, "rev-parse", "--abbrev-ref", "HEAD"); branch != "syre/fork/c2" {
		t.Fatalf("fork branch %s", branch)
	}

	// Reaping: one turn's refs of one repo, then the chat's.
	if err := DeleteTurnSnapshots(ctx, src, "c1abc", 1, "other"); err != nil {
		t.Fatal(err)
	}
	refs := mustRunGit(t, src, "for-each-ref", "--format=%(refname)", TurnSnapshotRefPrefix)
	if !slices.Contains(strings.Split(refs, "\n"), after.Ref) {
		t.Fatalf("another repo's delete removed %s", refs)
	}
	if err := ReapTurnSnapshots(ctx, src, "c1abc"); err != nil {
		t.Fatal(err)
	}
	if refs := mustRunGit(t, src, "for-each-ref", "--format=%(refname)", TurnSnapshotRefPrefix); refs != "" {
		t.Fatalf("left after reaping: %s", refs)
	}
	if err := ReapTurnSnapshots(ctx, filepath.Join(t.TempDir(), "gone"), "c1abc"); err != nil {
		t.Fatalf("reaping a missing directory: %v", err)
	}
}

func TestTurnRefRefusesBadSegments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		chat, repo string
		seq        int
	}{{"../x", "api", 1}, {"c1", "a/b", 1}, {"c1", ".hidden", 1}, {"c1", "x.lock", 1}, {"c1", "api", 0}} {
		if _, err := TurnRef(tc.chat, tc.seq, tc.repo, SnapshotTurnAfter); err == nil {
			t.Fatalf("%+v accepted", tc)
		}
	}
	if _, err := TurnRef("c1", 1, "api", SnapshotDecision); err == nil {
		t.Fatal("a decision kind made a turn ref")
	}
}
