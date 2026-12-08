package worker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// A restarted syred re-reports only sessions still alive: one of every agent that ended
// before the restart stays ended (SYR-78NFF), whatever is written to it, since no
// process holds it; one alive is reported again without new activity, and a prompt in
// it is new activity. (observe's TestRestartReportsFinishedSessionsAsCarried checks that
// every real source reports such a session this way.)
func TestObservedRestartKeepsEndedSessionsEnded(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "copilot", "cursor", "grok", "agy", "muse", "pi", "opencode", "kiro"} {
		t.Run(agent, func(t *testing.T) {
			var got []protocol.ExternalSessionPayload
			o := newObservedSessions(observedConfig{}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
			handle := func(u observe.Update) { handleRow(o, u) }
			s := observe.Session{Agent: agent, ID: "s1", Cwd: "/w", ModTime: time.Now().Add(-time.Minute)}
			at := time.Now()
			// What the registry reports of a finished session after a restart: carried, no
			// live process, nothing new read.
			handle(observe.Update{Session: s, Carried: true})
			// Records without new work (a shutdown hook), even a prompt: no process holds it.
			handle(observe.Update{Session: s, Events: []protocol.AgentChatEvent{{Kind: protocol.EventTurnEnd, At: at}}})
			handle(observe.Update{Session: s, Events: []protocol.AgentChatEvent{
				{Kind: protocol.EventUserMessage, Text: "again", At: at}, {Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, At: at},
			}})
			if len(got) != 0 {
				t.Fatalf("a session no process holds was reported: %+v", got)
			}

			// A session still alive at the restart is reported again.
			live := observe.Session{Agent: agent, ID: "s2", Cwd: "/w", Alive: true, ModTime: time.Now()}
			if agent == "claude" {
				live.Alive, live.Status = false, protocol.ChatStatusIdle
			}
			handle(observe.Update{Session: live, Carried: true})
			if len(got) != 1 || got[0].ExternalID != "s2" || got[0].Status != protocol.ChatStatusIdle || got[0].Activity != protocol.ActivityNone {
				t.Fatalf("live after restart: %+v", got)
			}
			// A prompt in it: new activity.
			if agent == "claude" {
				live.Status = protocol.ChatStatusWorking
			}
			handle(observe.Update{Session: live, Events: []protocol.AgentChatEvent{
				{Kind: protocol.EventUserMessage, Text: "again", At: at}, {Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, At: at},
			}})
			if len(got) != 2 || got[1].Status != protocol.ChatStatusWorking || got[1].Activity != protocol.ActivityNew {
				t.Fatalf("resumed: %+v", got[1:])
			}
		})
	}
}

// handleRow is one registry pass of a single update: the update, then the rows.
func handleRow(o *observedSessions, u observe.Update) {
	o.handle(u)
	o.resolveRows()
}

// End to end with claude's real store: a session read before the restart whose process
// is gone (no live status published) is not reported as idle again.
func TestObservedClaudeRestartStaysDone(t *testing.T) {
	dir := t.TempDir()
	offsets := filepath.Join(t.TempDir(), "observed-offsets.json")
	path := filepath.Join(dir, "projects", "-work-demo", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fixture(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	procs := &obsProcs{procs: []shells.Proc{{PID: 4242, PPID: 1, Start: time.Now().Add(-time.Hour)}}}
	pidFile := filepath.Join(dir, "sessions", "4242.json")
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidFile, []byte(`{"pid":4242,"sessionId":"s1","cwd":"/work/demo","startedAt":`+
		strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10)+`,"status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() []protocol.ExternalSessionPayload {
		var got []protocol.ExternalSessionPayload
		o := newObservedSessions(observedConfig{
			ClaudeDirs:  func() []observe.ClaudeDir { return []observe.ClaudeDir{{Dir: dir}} },
			Procs:       procs,
			Fresh:       true,
			Grace:       -1,
			OffsetsPath: offsets,
		}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
		o.Poll(context.Background())
		o.Poll(context.Background())
		return got
	}
	if got := run(); len(got) != 1 || got[0].Status != protocol.ChatStatusIdle {
		t.Fatalf("first run: %+v", got)
	}
	procs.procs = nil // its process exits while syred is down
	// syred restarts (the session ended meanwhile; the hub ended it on our hello).
	if got := run(); len(got) != 0 {
		t.Fatalf("after a restart: %+v", got)
	}
}
