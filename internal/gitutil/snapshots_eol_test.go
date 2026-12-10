package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// forceAutocrlf makes every git gitutil runs for the rest of the test read
// core.autocrlf=true, as Git for Windows' installer default puts it in the system
// config (and as it converts on checkout on every OS). gittest's git strips GIT_* and
// keeps converting nothing.
func forceAutocrlf(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.autocrlf")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
}

func readBytes(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func checkBytes(t *testing.T, where, dir string, want map[string]string) {
	t.Helper()
	for name, body := range want {
		if got := readBytes(t, dir, name); got != body {
			t.Errorf("%s: %s = %q, want %q", where, name, got, body)
		}
	}
}

// A snapshot and everything that writes it back (a revert, a checkout of it in another
// repository, a reused checkout moved onto it) give back the bytes the working tree had,
// whatever line endings the machine's git config converts to; a new checkout for work
// keeps honouring that config.
func TestSnapshotsKeepTheWorkingTreesBytesUnderAutocrlf(t *testing.T) {
	src := initCheckpointTestRepo(t)
	writeSnapFile(t, src, "keep.txt", "untouched\nlf\n")
	gittest.Run(t, src, "add", "keep.txt")
	gittest.Run(t, src, "commit", "-q", "-m", "keep")
	base := gittest.Run(t, src, "rev-parse", "HEAD")
	forceAutocrlf(t)
	ctx := context.Background()

	// The work: an LF edit, CRLF and mixed untracked files, an LF script.
	work := map[string]string{
		"base.txt":  "one\ntwo\n",
		"crlf.txt":  "x\r\ny\r\n",
		"mixed.txt": "m\r\nn\n",
		"run.sh":    "#!/bin/sh\necho hi\n",
	}
	for name, body := range work {
		writeSnapFile(t, src, name, body)
	}
	snap, err := CreateCheckoutSnapshot(ctx, src, turnRef(t, 1, SnapshotTurnAfter), SnapshotOptions{Kind: SnapshotTurnAfter})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Dirty() || snap.Head != base {
		t.Fatalf("snapshot %+v", snap)
	}
	// What the files were at the snapshot, the one it left as HEAD has it included.
	want := map[string]string{"keep.txt": "untouched\nlf\n"}
	for name, body := range work {
		want[name] = body
	}

	// A revert after every file changed.
	for name := range want {
		writeSnapFile(t, src, name, "later\r\n")
	}
	if err := RevertToSnapshot(ctx, src, snap.Ref); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, "after the revert", src, want)

	// A migration: the snapshot bundled into another clone and checked out there.
	other := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, filepath.Dir(other), "clone", "-q", src, other)
	file := filepath.Join(t.TempDir(), "move.bundle")
	if ok, err := WriteSnapshotBundle(ctx, src, file, []string{snap.Ref}, []string{base}); err != nil || !ok {
		t.Fatalf("bundle: %v %v", ok, err)
	}
	if err := FetchSnapshotBundle(ctx, other, file); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(t.TempDir(), "moved", "api")
	if err := CheckoutSnapshot(ctx, other, moved, "syre/move/1", snap.Commit); err != nil {
		t.Fatal(err)
	}
	checkBytes(t, "the snapshot's checkout", moved, want)

	// A checkout for new work honours the machine's config (CRLF here) ...
	reused := filepath.Join(t.TempDir(), "reused", "api")
	if _, err := CreateCheckout(ctx, CheckoutSpec{Source: other, Path: reused, Branch: "syre/move/2", Commit: base}); err != nil {
		t.Fatal(err)
	}
	if got := readBytes(t, reused, "keep.txt"); got != "untouched\r\nlf\r\n" {
		t.Fatalf("a new checkout's keep.txt = %q, not converted as the machine's config says", got)
	}
	// ... and moving that checkout onto the snapshot writes the snapshot's bytes.
	stashed, err := ReuseCheckoutForSnapshot(ctx, other, reused, "syre/move/2", snap.Commit, "syre: set aside")
	if err != nil || stashed != "" {
		t.Fatalf("reuse: %q %v", stashed, err)
	}
	checkBytes(t, "the reused checkout", reused, work)
}
