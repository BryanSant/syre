package worker

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// TestObservedAgyClearFollowsTheProcess is agy's real /clear (2026-12-06): agy 28348 ran
// conversation 223ecd46; /clear opened the empty b82bcda7 and moved the presence lock
// there. That is the same row, keyed by 223ecd46, showing b82bcda7 at once as a "New
// session" (no "Ad-hoc" row of its own, no idle old row). When the agy exits the row ends; the empty conversation an
// exited agy left is no row at all.
func TestObservedAgyClearFollowsTheProcess(t *testing.T) {
	const (
		look  = "223ecd46-c151-4a97-a09c-ca29453f15c2"
		clear = "b82bcda7-2b45-41ef-b0a6-10e275ebcf97"
		left  = "e3578f15-6fb3-4b82-b3b3-4649f6130741"
	)
	start := time.Date(2026, 12, 6, 14, 24, 16, 0, time.Local)
	procs := &obsProcs{procs: []shells.Proc{{PID: 28348, PPID: 28844, Start: start, Name: "agy.exe"}, {PID: 28844, Start: start.Add(-time.Hour), Name: "powershell.exe"}}}
	var got []protocol.ExternalSessionPayload
	o := newObservedSessions(observedConfig{Procs: procs, Fresh: true}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
	at := start.Add(time.Hour)
	conv := func(id string, alive bool) observe.Session {
		s := observe.Session{Agent: "agy", ID: id, Cwd: `C:\src\syre`, Alive: alive, ModTime: at}
		if alive {
			s.PID, s.Ancestors = 28348, []int{28844}
		}
		return s
	}
	o.handle(observe.Update{Session: conv(look, true), Events: []protocol.AgentChatEvent{
		{Kind: protocol.EventUserMessage, Text: "Look at the latest screenshot", At: at},
		{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle, At: at},
	}})
	o.handle(observe.Update{Session: conv(left, false)}) // left by an agy that exited: no process holds it
	o.resolveRows()
	if len(got) != 1 || got[0].ExternalID != look || got[0].Title != "Look at the latest screenshot" || got[0].Reset {
		t.Fatalf("before /clear: %+v", got)
	}

	// /clear: the lock (and the process) moved to the new, empty conversation; the old
	// one's lock is free.
	got = nil
	done := conv(look, false)
	done.Status = protocol.ChatStatusDone
	o.handle(observe.Update{Session: done})
	o.handle(observe.Update{Session: conv(clear, true)})
	o.resolveRows()
	if len(got) != 1 || got[0].ExternalID != look || got[0].Title != "" || got[0].Status != protocol.ChatStatusReady || !got[0].Reset {
		t.Fatalf("after /clear: %+v", got)
	}
	if s, ok := o.conversation(look); !ok || s.ID != clear {
		t.Fatalf("the row shows %q, want %s", s.ID, clear)
	}

	// The agy exits: the row ends.
	got = nil
	procs.procs = procs.procs[1:]
	gone := conv(clear, false)
	gone.Status = protocol.ChatStatusDone
	o.handle(observe.Update{Session: gone})
	o.resolveRows()
	if len(got) != 1 || got[0].ExternalID != look || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}
}
