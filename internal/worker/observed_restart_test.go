package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// A restarted syred re-reports only sessions still alive: one of every agent that ended
// before the restart, with nothing new written, stays ended (SYR-78NFF); a new prompt in
// it brings it back, marked as new activity. (observe's TestRestartReportsFinishedSessionsAsCarried
// checks that every real source reports such a session this way.)
func TestObservedRestartKeepsEndedSessionsEnded(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "copilot", "cursor", "grok", "agy", "muse"} {
		t.Run(agent, func(t *testing.T) {
			var got []protocol.ExternalSessionPayload
			o := newObservedSessions(observedConfig{}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
			s := observe.Session{Agent: agent, ID: "s1", Cwd: "/w", ModTime: time.Now().Add(-time.Minute)}
			at := time.Now()
			// What the registry reports of a finished session after a restart: carried, no
			// live process, nothing new read.
			o.handle(observe.Update{Session: s, Carried: true})
			if len(got) != 0 {
				t.Fatalf("an ended session was reported again after a restart: %+v", got)
			}
			// Records without new work (a shutdown hook): still ended.
			o.handle(observe.Update{Session: s, Events: []protocol.AgentChatEvent{{Kind: protocol.EventTurnEnd, At: at}}})
			if len(got) != 0 {
				t.Fatalf("late records reopened it: %+v", got)
			}
			// A new prompt: back, marked as new activity.
			o.handle(observe.Update{Session: s, Events: []protocol.AgentChatEvent{
				{Kind: protocol.EventUserMessage, Text: "again", At: at}, {Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, At: at},
			}})
			if len(got) != 1 || got[0].Status != protocol.ChatStatusWorking || got[0].Activity != protocol.ActivityNew {
				t.Fatalf("resumed: %+v", got)
			}

			// A session still alive at the restart is reported again.
			live := observe.Session{Agent: agent, ID: "s2", Cwd: "/w", Alive: true, ModTime: time.Now()}
			if agent == "claude" {
				live.Alive, live.Status = false, protocol.ChatStatusIdle
			}
			o.handle(observe.Update{Session: live, Carried: true})
			if len(got) != 2 || got[1].ExternalID != "s2" || got[1].Status != protocol.ChatStatusIdle || got[1].Activity != protocol.ActivityNone {
				t.Fatalf("live after restart: %+v", got[1:])
			}
		})
	}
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
	run := func() []protocol.ExternalSessionPayload {
		var got []protocol.ExternalSessionPayload
		o := newObservedSessions(observedConfig{
			ClaudeDirs:  func() []observe.ClaudeDir { return []observe.ClaudeDir{{Dir: dir}} },
			Procs:       &obsProcs{},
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
	// syred restarts (the session ended meanwhile; the hub ended it on our hello).
	if got := run(); len(got) != 0 {
		t.Fatalf("after a restart: %+v", got)
	}
}
