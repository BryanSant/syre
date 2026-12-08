package worker

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// An idle spool reported every 2 s doesn't rewrite the link file (SYR-M23ZP); a change
// is written, at most every 2 s, and the last one is never lost.
func TestLinkTrackerWritesTheSpoolOnlyWhenItChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.link.json")
	tr := newLinkTracker(slog.New(slog.DiscardHandler), path, "w", "n", "outbound")
	clk := time.Unix(1_800_000_000, 0)
	tr.now = func() time.Time { return clk }
	writes := func() time.Time {
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}
		}
		return info.ModTime()
	}
	mark := func() { _ = os.Chtimes(path, time.Unix(1, 0), time.Unix(1, 0)) }

	tr.setSpool(&protocol.SpoolStatus{Records: 1})
	if writes().IsZero() {
		t.Fatal("first spool state not written")
	}
	for range 5 {
		mark()
		clk = clk.Add(2 * time.Second)
		tr.setSpool(&protocol.SpoolStatus{Records: 1})
		if !writes().Equal(time.Unix(1, 0)) {
			t.Fatal("an unchanged spool rewrote the link file")
		}
	}
	mark()
	clk = clk.Add(2 * time.Second)
	tr.setSpool(&protocol.SpoolStatus{Records: 2})
	if writes().Equal(time.Unix(1, 0)) {
		t.Fatal("a changed spool was not written")
	}
	// A change within 2 s waits, then goes out on the next report.
	mark()
	clk = clk.Add(time.Second)
	tr.setSpool(&protocol.SpoolStatus{Records: 3})
	if !writes().Equal(time.Unix(1, 0)) {
		t.Fatal("written twice within 2 s")
	}
	clk = clk.Add(2 * time.Second)
	tr.setSpool(&protocol.SpoolStatus{Records: 3})
	if writes().Equal(time.Unix(1, 0)) {
		t.Fatal("the throttled change was never written")
	}
	if st, _ := os.ReadFile(path); len(st) == 0 {
		t.Fatal("empty link file")
	}
}

// Once the daemon's exit is on file, a heartbeat or spool loop that outlives Run writes
// nothing more: "disconnected" stays, and the state directory can be removed.
func TestLinkTrackerWritesNothingAfterStopped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.link.json")
	tr := newLinkTracker(slog.New(slog.DiscardHandler), path, "w", "n", "outbound")
	clk := time.Unix(1_800_000_000, 0)
	tr.now = func() time.Time { return clk }
	tr.up("outbound", "hub")
	tr.stopped()
	stopped, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clk = clk.Add(time.Minute)
	tr.setSpool(&protocol.SpoolStatus{Records: 9})
	tr.setLoad(LinkLoad{Active: 3})
	tr.up("outbound", "hub")
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(stopped) {
		t.Fatalf("link file rewritten after stopped:\n%s", after)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tr.setSpool(&protocol.SpoolStatus{Records: 10})
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("link file recreated after stopped (stat err %v)", err)
	}
}
