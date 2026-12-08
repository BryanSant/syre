package observe

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// grokHostSession writes a grok 2.0 session the way its agent host does: meta.json with
// the root blob and the messages as blobs in session.sqlite's cursorDiskKV.
func grokHostSession(t *testing.T, home, id, title, cwd string, msgs ...any) string {
	t.Helper()
	dir := filepath.Join(home, "agent-host", "sessions", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	put := func(b []byte) []byte {
		sum := sha256.Sum256(b)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "agentKv:blob:"+hex.EncodeToString(sum[:]), b); err != nil {
			t.Fatal(err)
		}
		return sum[:]
	}
	var root []byte
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		id := put(b)
		root = append(root, 0x0a, byte(len(id)))
		root = append(root, id...)
	}
	rootID := hex.EncodeToString(put(root))
	meta, _ := json.Marshal(map[string]any{"schemaVersion": 1, "sessionId": id, "origin": "host-native", "title": title,
		"workspacePaths": []string{cwd}, "latestRootBlobIdHex": rootID})
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "grok-session-model"), []byte("grok-4.7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A grok 2.0 session is discovered from agent-host/sessions (cwd, model), alive while a
// grok holds its lease; its sub-agent's own session is not listed; its conversation reads
// like cursor-agent's (title, prompt, tool call, reply, turn end).
func TestGrokHostDiscoverAndRead(t *testing.T) {
	home := t.TempDir()
	const id, child = "71ddaba2-aba1-43fd-bdbc-0552fdc1768f", "27420103-c449-49ab-89dc-4647d0be3287"
	grokHostSession(t, home, id, "Sleep then cat", "/work/demo",
		map[string]any{"role": "system", "content": "you are grok"},
		cursorUser("run it", "Monday, Nov 30, 2026, 2:11 PM (UTC-7)"),
		cursorCall("call-1", "Shell", map[string]any{"command": "sleep 2; cat a.txt"}),
		cursorResult("call-1", "Shell", "exit: 0\nalpha\n"),
		cursorText("m3", "It printed alpha."))
	grokHostSession(t, home, child, "", "/work/demo", cursorUser("sub", ""))
	if err := os.MkdirAll(filepath.Join(home, "agent-host", "projects", "work-demo", "agent-transcripts", id, "subagents", child), 0o700); err != nil {
		t.Fatal(err)
	}
	lease := filepath.Join(home, "agent-host", "session-leases", id+".lock")
	if err := os.MkdirAll(filepath.Dir(lease), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lease, []byte("9\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	open := []string{lease}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "grok"}}}}
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: procs,
		OpenFiles: func(pid int) []string { return open }, ListEvery: time.Hour, ProcTTL: -1}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	s := got[0]
	if s.ID != id || s.Cwd != "/work/demo" || s.Model != "grok-4.7" || !s.Alive || s.PID != 9 || !isGrokHostSession(s) {
		t.Fatalf("session: %+v", s)
	}
	evs, next, err := src.Read(context.Background(), s, 0)
	if err != nil || next != 5 {
		t.Fatalf("read: next=%d err=%v", next, err)
	}
	var kinds []string
	for _, ev := range evs {
		k := string(ev.Kind)
		switch ev.Kind {
		case protocol.EventTitle, protocol.EventUserMessage, protocol.EventMessage:
			k += ":" + ev.Text
		case protocol.EventToolCall:
			k += ":" + ev.ToolCall.Name + ":" + string(ev.ToolCall.Status)
		case protocol.EventStatus:
			k += ":" + string(ev.Status)
		case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventThoughtDelta,
			protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob,
			protocol.EventError, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
		kinds = append(kinds, k)
	}
	joined := strings.Join(kinds, " | ")
	for _, want := range []string{"title:Sleep then cat", "user_message:run it", "tool_call:Shell:running", "tool_call:Shell:completed", "message:It printed alpha.", "turn_end"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("events lack %q:\n%s", want, joined)
		}
	}
	// Nothing new: no events, the same offset; the lease let go: done.
	if evs, n, _ := src.Read(context.Background(), s, next); len(evs) != 0 || n != next {
		t.Fatalf("reread: %d events, next %d", len(evs), n)
	}
	open = nil
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after the lease: %+v", got)
	}
}

// A running grok 2.0 sub-agent shows as a running job from its transcript (its Task call
// reaches the store only when it ends), keyed by the parent's tool call the agent host
// records, and ends at its turn_ended line.
func TestGrokHostSubagentJob(t *testing.T) {
	home := t.TempDir()
	const id, child, call = "71ddaba2-aba1-43fd-bdbc-0552fdc1768f", "41481d5a-fb14-41a8-bdc8-2b0bbd3a2218", "call-f8-2\nfc_41_0"
	grokHostSession(t, home, id, "Sub", "/work/demo", cursorUser("spawn one", ""))
	host := filepath.Join(home, "agent-host")
	db, err := sql.Open("sqlite", filepath.Join(host, "data.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ItemTable VALUES (?, ?)`, "agentHostDaemon:subagentChild:"+id+":"+call, []byte(`"`+child+`"`)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: &argvProcs{}, ListEvery: time.Hour, ProcTTL: -1}
	read := func() []protocol.AgentJob {
		got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
		if len(got) != 1 {
			t.Fatalf("discover: %+v", got)
		}
		evs, _, _ := src.Read(context.Background(), got[0], 1)
		var jobs []protocol.AgentJob
		for _, ev := range evs {
			if ev.Kind == protocol.EventJob {
				jobs = append(jobs, *ev.Job)
			}
		}
		return jobs
	}
	if jobs := read(); len(jobs) != 0 {
		t.Fatalf("before the sub-agent: %+v", jobs)
	}
	sub := filepath.Join(host, "projects", "work-demo", "agent-transcripts", id, "subagents", child)
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	tr := filepath.Join(sub, child+".jsonl")
	if err := os.WriteFile(tr, nil, 0o600); err != nil { // the dir and file come before the prompt line
		t.Fatal(err)
	}
	if jobs := read(); len(jobs) != 0 {
		t.Fatalf("before its prompt: %+v", jobs)
	}
	if err := os.WriteFile(tr, []byte(`{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nRead a.txt and report\n</user_query>"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := read()
	if len(jobs) != 1 || jobs[0].Kind != protocol.JobAgent || jobs[0].Status != protocol.JobRunning || jobs[0].TaskID != child || jobs[0].ToolCallID != call || jobs[0].Title != "Read a.txt and report" {
		t.Fatalf("running: %+v", jobs)
	}
	if jobs := read(); len(jobs) != 0 {
		t.Fatalf("unchanged, reported again: %+v", jobs)
	}
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"turn_ended","status":"success"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	jobs = read()
	if len(jobs) != 1 || jobs[0].Status != protocol.JobDone || jobs[0].ToolCallID != call {
		t.Fatalf("ended: %+v", jobs)
	}
}

// Where open files aren't listed (macOS) the lease's pid marks the session alive, while
// that pid is a running grok.
func TestGrokHostLeasePidWithoutOpenFiles(t *testing.T) {
	home := t.TempDir()
	const id = "71ddaba2-aba1-43fd-bdbc-0552fdc1768f"
	grokHostSession(t, home, id, "T", "/work/demo", cursorUser("hi", ""))
	lease := filepath.Join(home, "agent-host", "session-leases", id+".lock")
	if err := os.MkdirAll(filepath.Dir(lease), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lease, []byte("9\n/h/.grok/agent-host/daemon-9.sock\n10\n1796073061722938\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "grok"}}}}
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: procs, ListEvery: time.Hour, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 9 {
		t.Fatalf("alive: %+v", got)
	}
	procs.procs = nil // it exited; the lease stays
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}
}

// macOS names grok's process after the binary its symlink points to.
func TestIsGrokProc(t *testing.T) {
	for _, c := range []struct {
		name string
		argv []string
		want bool
	}{
		{"grok", nil, true},
		{"agent-host-2.0.5", []string{"grok", "-m", "grok-4.6"}, true},
		{"grok-macos-aarc", []string{"/Users/u/.local/bin/grok"}, true},
		{"agent-host-2.0.5", []string{"/opt/other/agent-host"}, false},
		{"node", []string{"grok"}, false},
	} {
		if got := isGrokProc(c.name, func() []string { return c.argv }); got != c.want {
			t.Errorf("isGrokProc(%q, %q) = %v", c.name, c.argv, got)
		}
	}
}
