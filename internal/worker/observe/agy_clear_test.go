package observe

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// TestAgyClearMovesTheProcess: after /clear agy holds the presence lock of a new, empty
// conversation (on Windows the lock's holder names the process). Discover gives the new
// conversation the process, and reports the old one done, so its row (ownership.Rows)
// follows the process instead of showing a second row.
func TestAgyClearMovesTheProcess(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	old := newAgyFixture(t, dir, "c-old", "")
	created := time.Now().Add(-time.Minute).Truncate(time.Second)
	old.step(0, 14, agyDone, agyUserStep(int(created.Unix()), "Look at the latest screenshot"), nil)
	agyHistoryLine(t, dir, "", work, created.Add(400*time.Millisecond))
	touchLock(t, dir, "c-old")
	locks := &agyLocks{}
	locks.set("c-old", true)
	holder := map[string]int{"c-old.lock": 28348}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 28844, PPID: 1, Name: "powershell.exe"}, {PID: 28348, PPID: 28844, Name: "agy.exe"}}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1,
		Cwd: func(int) string { return work }, LockProbe: locks.probe,
		FileHolders: func(path string) []int {
			if pid := holder[filepath.Base(path)]; pid > 0 {
				return []int{pid}
			}
			return nil
		}}
	ctx := context.Background()
	since := time.Now().Add(-time.Hour)
	got := byID(mustDiscover(t, src, ctx, since))
	if s := got["c-old"]; !s.Alive || s.PID != 28348 {
		t.Fatalf("before /clear: %+v", got)
	}
	// /clear: a new conversation, its lock held by the same agy; the old lock is free.
	newAgyFixture(t, dir, "c-new", "")
	touchLock(t, dir, "c-new")
	locks.set("c-old", false)
	locks.set("c-new", true)
	holder = map[string]int{"c-new.lock": 28348}
	got = byID(mustDiscover(t, src, ctx, since))
	if s := got["c-new"]; !s.Alive || s.PID != 28348 {
		t.Fatalf("the new conversation: %+v", got)
	}
	if s := got["c-old"]; s.Alive || s.Status != protocol.ChatStatusDone {
		t.Fatalf("the cleared conversation: %+v", s)
	}
}

func mustDiscover(t *testing.T, src *AgySource, ctx context.Context, since time.Time) []Session {
	t.Helper()
	got, err := src.Discover(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		var ids []string
		for _, s := range got {
			ids = append(ids, s.ID)
		}
		t.Log(strings.Join(ids, " "))
	}
	return got
}
