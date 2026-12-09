package worker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/transfer/payload"
)

// An outbox payload never sent nor discarded is pruned from disk and from the outbox
// map; a recent one stays.
func TestPruneOutboxForgetsAbandonedPayloads(t *testing.T) {
	dir := t.TempDir()
	d := &Daemon{}
	d.xfer.init()
	for id, age := range map[string]time.Duration{"old": outboxKeep + time.Hour, "fresh": time.Minute} {
		f := filepath.Join(dir, id)
		if err := os.WriteFile(f, []byte("tar"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(f, at, at); err != nil {
			t.Fatal(err)
		}
		d.xfer.outbox[id] = payload.Prepared{File: f}
	}
	d.pruneOutbox(dir)
	if _, ok := d.outboxEntry("old"); ok {
		t.Error("the abandoned payload's entry was kept")
	}
	if _, ok := d.outboxEntry("fresh"); !ok {
		t.Error("the recent payload's entry was dropped")
	}
}
