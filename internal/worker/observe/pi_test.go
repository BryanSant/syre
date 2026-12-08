package observe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// testdata/interrupt/pi-session.jsonl is a real pi 1.8.0 session (paths replaced, the
// system prompt and long outputs cut): an answered turn, Esc while thinking, Ctrl-C
// mid-reply (which pi ignores) and Esc mid-tool.

func TestPiEventsFromSession(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "interrupt", "pi-session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	evs := PiEvents("p1", raw)
	want := []string{
		"user_message:Reply with the single word ok.",
		"status:working",
		"message:ok",
		"usage",
		"turn_end:end_turn",
		"status:idle",
		// Esc while thinking: an empty assistant message stopped aborted.
		"user_message:Write the numbers one through two",
		"status:working",
		"turn_end:cancelled",
		"status:idle",
		// Ctrl-C mid-reply changed nothing: the turn ran its command and ended.
		"user_message:Write the numbers one through two",
		"status:working",
		"tool_call:running:execute:Run: python3 << 'EOF'",
		"usage",
		"tool_call:completed:execute:Run: python3 << 'EOF'",
		"message:Done! I've generated all 2000 numbers",
		"usage",
		"turn_end:end_turn",
		"status:idle",
		// Esc mid-tool: the command's result is an error, then the turn is aborted.
		"user_message:Use the bash tool to run",
		"status:working",
		"tool_call:running:execute:Run: sleep 30 &&",
		"usage",
		"tool_call:failed:execute:Run: sleep 30 &&",
		"turn_end:cancelled",
		"status:idle",
	}
	if got := grokSummary(evs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, ev := range evs {
		if ev.AgentSessionID != "p1" || ev.At.IsZero() || ev.Model != "claude-haiku-4-5" {
			t.Fatalf("event without session, time or model: %+v", ev)
		}
	}
}

// The session a pi process runs is the one last written in its cwd since it started; it
// is alive while that pi runs and done once it exited.
func TestPiSourceDiscover(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "interrupt", "pi-session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cwd := "/work/proj"
	sub := filepath.Join(dir, piCwdDirName(cwd))
	now := time.Now()
	old := filepath.Join(sub, "2026-12-01T10-00-00-000Z_01a2566d-0000-7000-8000-000000000001.jsonl")
	cur := filepath.Join(sub, "2026-12-08T16-12-23-322Z_01a2566d-7399-7068-95f3-af81088c1d1d.jsonl")
	writeFile(t, old, strings.Replace(string(raw), "01a2566d-7399-7068-95f3-af81088c1d1d", "01a2566d-0000-7000-8000-000000000001", 1), now.Add(-time.Minute))
	writeFile(t, cur, string(raw), now)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 7, PPID: 1, Name: "pi", Start: now.Add(-2 * time.Minute)}}}}
	src := &PiSource{Dirs: func() []PiDir { return []PiDir{{Dir: dir}} }, Procs: procs, Cwd: func(int) string { return cwd },
		ListEvery: -1, ProcTTL: -1}
	got, err := src.Discover(context.Background(), now.Add(-time.Hour))
	if err != nil || len(got) != 2 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	for _, s := range got {
		live := s.ID == "01a2566d-7399-7068-95f3-af81088c1d1d"
		if s.Alive != live || live && s.PID != 7 || s.Cwd != cwd || s.Model != "claude-haiku-4-5" {
			t.Fatalf("session: %+v", s)
		}
	}
	procs.procs = nil
	got, _ = src.Discover(context.Background(), now.Add(-time.Hour))
	for _, s := range got {
		if s.ID == "01a2566d-7399-7068-95f3-af81088c1d1d" && s.Status != protocol.ChatStatusDone {
			t.Fatalf("after its pi exited: %+v", s)
		}
	}
}

func TestPiCwdDirName(t *testing.T) {
	for cwd, want := range map[string]string{
		"/var/tmp/x/proj":  "--var-tmp-x-proj--",
		`C:\Users\me\repo`: "--C--Users-me-repo--",
	} {
		if got := piCwdDirName(cwd); got != want {
			t.Errorf("%q: %q, want %q", cwd, got, want)
		}
	}
}
