package observe

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
)

type countingProcs struct {
	fakeProcs
	snapshots int
}

func (c *countingProcs) Snapshot() ([]shells.Proc, error) {
	c.snapshots++
	return c.fakeProcs.Snapshot()
}

// The Windows idle-CPU growth (SYR-M23ZP): a claude killed without cleaning up leaves
// its sessions/<pid>.json (syred's own capability probes left one every 10 min). A pid
// file no process owns used to force a full process listing on every discovery, one per
// file; it is now remembered until the file changes, and the cached listing is used.
func TestClaudeLeftPidFilesDontForceListings(t *testing.T) {
	dir := t.TempDir()
	for _, pid := range []string{"9872", "9873", "9874"} {
		writeFile(t, filepath.Join(dir, "sessions", pid+".json"),
			`{"pid":`+pid+`,"sessionId":"left-`+pid+`","cwd":"C:\\tmp","startedAt":1795915833802,"status":"idle"}`, time.Time{})
	}
	procs := &countingProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 100, PPID: 1}}}}
	src := &ClaudeSource{Dirs: func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} }, Procs: procs}
	for range 20 {
		if _, err := src.Discover(context.Background(), time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if procs.snapshots > 2 {
		t.Fatalf("%d process listings for 20 discoveries with 3 left-behind pid files, want at most 2", procs.snapshots)
	}

	// A new claude reusing a PID writes its file again: it is read and found live.
	procs.procs = append(procs.procs, shells.Proc{PID: 9873, PPID: 100})
	writeFile(t, filepath.Join(dir, "projects", "-tmp", "new-9873.jsonl"), "{}\n", time.Time{})
	writeFile(t, filepath.Join(dir, "sessions", "9873.json"),
		`{"pid":9873,"sessionId":"new-9873","cwd":"/tmp","status":"busy"}`, time.Now().Add(time.Second))
	found, _ := src.Discover(context.Background(), time.Now().Add(-time.Minute))
	var live bool
	for _, s := range found {
		if s.ID == "new-9873" && s.Live() && s.PID == 9873 {
			live = true
		}
	}
	if !live {
		t.Fatalf("a rewritten pid file was not read again: %+v", found)
	}
}
