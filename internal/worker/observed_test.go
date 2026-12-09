package worker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

type obsProcs struct {
	procs []shells.Proc
	argv  map[int][]string
}

func (f *obsProcs) Snapshot() ([]shells.Proc, error) { return f.procs, nil }
func (f *obsProcs) Details(*shells.Proc)             {}
func (f *obsProcs) Argv(pid int) []string            { return f.argv[pid] }

// obsHarness is a claude config dir, a fake process table and the payloads reported.
type obsHarness struct {
	t     *testing.T
	dir   string
	procs *obsProcs
	now   time.Time
	o     *observedSessions
	got   []protocol.ExternalSessionPayload
}

func newObsHarness(t *testing.T, managed func(int) bool) *obsHarness {
	h := &obsHarness{t: t, dir: t.TempDir(), procs: &obsProcs{}, now: time.Now()}
	h.o = newObservedSessions(observedConfig{
		ClaudeDirs: func() []observe.ClaudeDir { return []observe.ClaudeDir{{Account: "claude2", Dir: h.dir}} },
		Procs:      h.procs,
		Fresh:      true,
		IsManaged:  managed,
		Grace:      -1,
		Now:        func() time.Time { return h.now },
	}, func(p protocol.ExternalSessionPayload) { h.got = append(h.got, p) })
	return h
}

func (h *obsHarness) write(rel, content string, mod time.Time) {
	h.t.Helper()
	path := filepath.Join(h.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		h.t.Fatal(err)
	}
}

func (h *obsHarness) pidFile(pid int, sid, status, waiting string) {
	h.write(filepath.Join("sessions", strconv.Itoa(pid)+".json"),
		`{"pid":`+strconv.Itoa(pid)+`,"sessionId":"`+sid+`","cwd":"/work/demo","startedAt":`+
			strconv.FormatInt(h.now.Add(-time.Hour).UnixMilli(), 10)+`,"status":"`+status+`","waitingFor":"`+waiting+`"}`, h.now)
}

func (h *obsHarness) poll() []protocol.ExternalSessionPayload {
	h.got = nil
	h.o.Poll(context.Background())
	return h.got
}

func fixture(t *testing.T) string {
	raw, err := os.ReadFile(filepath.Join("observe", "testdata", "claude_session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestObservedClaudeLiveStatus(t *testing.T) {
	h := newObsHarness(t, nil)
	h.write("projects/-work-demo/s1.jsonl", fixture(t), h.now.Add(-2*time.Hour))
	h.pidFile(4242, "s1", "waiting", "approve Bash")
	h.procs.procs = []shells.Proc{{PID: 4242, PPID: 1, Start: h.now.Add(-time.Hour)}}

	got := h.poll()
	if len(got) != 1 {
		t.Fatalf("payloads = %+v", got)
	}
	p := got[0]
	if p.ExternalID != "s1" || p.Agent != "claude" || p.Account != "claude2" || p.Source != protocol.ObservedSourceTranscript ||
		p.Status != "awaiting_decision" || p.Waiting != "approve Bash" || p.Cwd != "/work/demo" ||
		p.Model != "claude-fable-5-2" || p.Title != "Run the demo unit tests" || p.Summary != "" {
		t.Fatalf("payload = %+v", p)
	}

	// The user approves: busy, with no new records yet.
	h.pidFile(4242, "s1", "busy", "")
	got = h.poll()
	if len(got) != 1 || got[0].Status != "working" || got[0].Waiting != "" {
		t.Fatalf("after approval: %+v", got)
	}
	// Nothing changed: nothing reported.
	if got = h.poll(); len(got) != 0 {
		t.Fatalf("idle poll: %+v", got)
	}
	// The process exits.
	h.procs.procs = nil
	got = h.poll()
	if len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("after exit: %+v", got)
	}
	// claude writes its transcript once more on the way out: still done, nothing new.
	h.write("projects/-work-demo/s1.jsonl", fixture(t)+`{"type":"last-prompt"}`+"\n", h.now)
	if got = h.poll(); len(got) != 0 {
		t.Fatalf("after the exit write: %+v", got)
	}
}

func TestObservedSkipsManagedSessions(t *testing.T) {
	const syred = 900
	h := newObsHarness(t, func(pid int) bool { return pid == syred })
	h.write("projects/-work-demo/chat.jsonl", fixture(t), h.now)
	h.pidFile(4242, "chat", "busy", "")
	h.procs.procs = []shells.Proc{
		{PID: 4242, PPID: 4000, Start: h.now.Add(-time.Hour)},
		{PID: 4000, PPID: syred},
		{PID: syred, PPID: 1},
	}
	if got := h.poll(); len(got) != 0 {
		t.Fatalf("a session under syred was reported: %+v", got)
	}

	// A hand-started session is reported, then withdrawn once known as managed (a chat's
	// session_ready that arrived late).
	h.write("projects/-work-demo/late.jsonl", fixture(t), h.now)
	h.pidFile(5000, "late", "busy", "")
	h.procs.procs = append(h.procs.procs, shells.Proc{PID: 5000, PPID: 1, Start: h.now.Add(-time.Hour)})
	if got := h.poll(); len(got) != 1 || got[0].ExternalID != "late" {
		t.Fatalf("late: %+v", got)
	}
	h.o.MarkManaged("", "late")
	if got := h.poll(); len(got) != 1 || got[0].ExternalID != "late" || got[0].Status != "done" {
		t.Fatalf("after mark: %+v", got)
	}
}

// TestObservedNoProcessNoRow: a transcript no live process holds (no pid file: an older
// claude, or one that died) is no row, however recent and whatever its records say.
func TestObservedNoProcessNoRow(t *testing.T) {
	h := newObsHarness(t, nil)
	lines := fixture(t)
	cut := strings.Index(lines, `"name":"Edit"`)
	cut = strings.IndexByte(lines[cut:], '\n') + cut + 1
	h.write("projects/-work-demo/s1.jsonl", lines[:cut], h.now)
	if got := h.poll(); len(got) != 0 {
		t.Fatalf("a conversation no process holds was reported: %+v", got)
	}
}

// TestObservedClearKeepsTheRow: /clear in a running claude opens a new conversation in
// the same process. It is the same row, keyed by the first conversation, showing the new
// one at once (a "New session": no title until its first prompt) with its status; the first
// one is the row's history at once, never a row of its own.
func TestObservedClearKeepsTheRow(t *testing.T) {
	h := newObsHarness(t, nil)
	h.write("projects/-work-demo/s1.jsonl", fixture(t), h.now.Add(-time.Minute))
	h.pidFile(4242, "s1", "idle", "")
	h.procs.procs = []shells.Proc{{PID: 4242, PPID: 1, Start: h.now.Add(-time.Hour)}}
	got := h.poll()
	if len(got) != 1 || got[0].ExternalID != "s1" || got[0].Title != "Run the demo unit tests" {
		t.Fatalf("first: %+v", got)
	}
	// /clear: the pid file names a new, empty conversation.
	placeholder := `{"type":"system","subtype":"local_command","timestamp":"2026-01-01T00:00:00Z"}` + "\n"
	h.write("projects/-work-demo/s2.jsonl", placeholder, h.now)
	h.pidFile(4242, "s2", "idle", "")
	got = h.poll()
	if len(got) != 1 || got[0].ExternalID != "s1" || got[0].Title != "" || got[0].Status != protocol.ChatStatusReady {
		t.Fatalf("after /clear: %+v", got)
	}
	if s, ok := h.o.conversation("s1"); !ok || s.ID != "s2" {
		t.Fatalf("the row shows %+v, want s2", s)
	}
	// A prompt in the new conversation titles the row.
	h.write("projects/-work-demo/s2.jsonl", placeholder+`{"type":"user","message":{"role":"user","content":"Fix the flaky test"},"uuid":"u9","timestamp":"2026-01-01T00:00:01Z"}`+"\n", h.now.Add(time.Second))
	h.pidFile(4242, "s2", "busy", "")
	got = h.poll()
	if len(got) != 1 || got[0].ExternalID != "s1" || got[0].Title != "Fix the flaky test" || got[0].Status != "working" || got[0].Activity != protocol.ActivityNew {
		t.Fatalf("after the prompt: %+v", got)
	}
	// The process exits: the row ends, once.
	h.procs.procs = nil
	got = h.poll()
	if len(got) != 1 || got[0].ExternalID != "s1" || got[0].Status != "done" {
		t.Fatalf("after exit: %+v", got)
	}
}

// TestObservedNestedAgentIsNoRow: a claude started by another agent (here a claude) is a
// node of its root's tree, never a row of its own.
func TestObservedNestedAgentIsNoRow(t *testing.T) {
	h := newObsHarness(t, nil)
	h.write("projects/-work-demo/root.jsonl", fixture(t), h.now)
	h.write("projects/-work-demo/kid.jsonl", fixture(t), h.now)
	h.pidFile(4242, "root", "busy", "")
	h.pidFile(5000, "kid", "busy", "")
	// (pidFile says each started an hour ago; their parents started before them.)
	h.procs.procs = []shells.Proc{
		{PID: 4242, PPID: 1, Start: h.now.Add(-3 * time.Hour), Name: "claude"},
		{PID: 4300, PPID: 4242, Start: h.now.Add(-2 * time.Hour), Name: "bash"},
		{PID: 5000, PPID: 4300, Start: h.now.Add(-time.Hour), Name: "claude"},
	}
	got := h.poll()
	if len(got) != 1 || got[0].ExternalID != "root" {
		t.Fatalf("rows: %+v", got)
	}
	info, ok := h.o.describe(ownership.Ref(5000, h.now.Add(-time.Hour)))
	if !ok || info.Conversation != "kid" || info.State != protocol.NodeWorking {
		t.Fatalf("nested agent: %+v %v", info, ok)
	}
}

// TestObservedContinuedInBackground: claude moved an interactive conversation to a
// background session. The background claude runs under claude's daemon and pty host,
// which run no conversation: it is a row of its own, not an agent nested in them. The
// old transcript ends with a continued-in record: once the new row is reported, the old
// row names it.
func TestObservedContinuedInBackground(t *testing.T) {
	h := newObsHarness(t, nil)
	h.write("projects/-work-demo/old.jsonl", fixture(t)+
		`{"type":"continued-in","timestamp":"2026-01-01T00:10:00Z","sessionId":"old","continuedInSessionId":"new"}`+"\n", h.now)
	h.write("projects/-work-demo/new.jsonl", fixture(t), h.now)
	h.pidFile(4242, "old", "idle", "")
	h.pidFile(5000, "new", "busy", "")
	h.procs.procs = []shells.Proc{
		{PID: 4242, PPID: 1, Start: h.now.Add(-3 * time.Hour), Name: "claude"},
		{PID: 4800, PPID: 1, Start: h.now.Add(-3 * time.Hour), Name: "claude"},
		{PID: 4900, PPID: 4800, Start: h.now.Add(-2 * time.Hour), Name: "claude"},
		{PID: 5000, PPID: 4900, Start: h.now.Add(-time.Hour), Name: "claude"},
	}
	h.procs.argv = map[int][]string{
		4242: {"claude"},
		4800: {"claude", "daemon", "run", "--json-path", "/home/u/.claude/daemon.json"},
		4900: {"claude", "--bg-pty-host", "/tmp/cc-daemon-pty-new", "243", "69", "--", "claude", "--session-id", "new"},
		5000: {"claude", "--session-id", "new", "--fork-session", "--resume", "/home/u/.claude/projects/-work-demo/old.jsonl"},
	}
	rows := map[string]protocol.ExternalSessionPayload{}
	for _, p := range h.poll() {
		rows[p.ExternalID] = p
	}
	if len(rows) != 2 || rows["old"].ExternalID == "" || rows["new"].ExternalID == "" {
		t.Fatalf("rows: %+v", rows)
	}
	if rows["old"].ContinuedIn != "" {
		t.Fatalf("the old row names %q before the hub has the new one", rows["old"].ContinuedIn)
	}
	h.now = h.now.Add(time.Second)
	got := h.poll()
	if len(got) != 1 || got[0].ExternalID != "old" || got[0].ContinuedIn != "new" {
		t.Fatalf("after the new row was reported: %+v", got)
	}
	if got := h.poll(); len(got) != 0 {
		t.Fatalf("reported again with nothing new: %+v", got)
	}
}

// Even before a transcript's continued-in record is read (e.g. partial backlog read of a
// multi-chunk file), Claude's parkedJobId in sessions/<pid>.json links the old row to the
// background session and hands off its running sub-agents immediately.
func TestObservedParkedJobIDHandsOffWithoutTranscriptRecord(t *testing.T) {
	h := newObsHarness(t, nil)
	// Transcript has a running background sub-agent launch and NO continued-in record yet.
	launch := `{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"ta","name":"Agent","input":{"description":"Survey code","prompt":"read it","run_in_background":true}}]},"timestamp":"2026-01-01T00:00:01Z"}` + "\n" +
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"ta","content":"async_launched"}]},"toolUseResult":{"status":"async_launched","agentId":"a7","description":"Survey code"},"timestamp":"2026-01-01T00:00:02Z"}` + "\n"
	h.write("projects/-work-demo/old.jsonl", fixture(t)+launch, h.now)
	h.write("projects/-work-demo/7b7493f1-new.jsonl", fixture(t), h.now)
	started := strconv.FormatInt(h.now.Add(-time.Hour).UnixMilli(), 10)
	h.write("sessions/4242.json",
		`{"pid":4242,"sessionId":"old","cwd":"/work/demo","startedAt":`+started+`,"status":"idle","parkedJobId":"7b7493f1"}`, h.now)
	h.write("sessions/5000.json",
		`{"pid":5000,"sessionId":"7b7493f1-new","cwd":"/work/demo","startedAt":`+started+`,"status":"busy","jobId":"7b7493f1"}`, h.now)
	h.procs.procs = []shells.Proc{
		{PID: 4242, PPID: 1, Start: h.now.Add(-3 * time.Hour), Name: "claude"},
		{PID: 5000, PPID: 1, Start: h.now.Add(-time.Hour), Name: "claude"},
	}
	h.procs.argv = map[int][]string{
		4242: {"claude"},
		5000: {"claude", "--session-id", "7b7493f1-new"},
	}
	_ = h.poll()
	var nodes []protocol.ExternalSessionNodes
	h.o.tickJobs(func(m protocol.ExternalSessionNodes) { nodes = append(nodes, m) })
	for _, m := range nodes {
		if m.ExternalID == "old" && len(m.Nodes) != 0 {
			t.Fatalf("parked session surfaced sub-agents: %+v", m.Nodes)
		}
	}
	h.now = h.now.Add(time.Second)
	got := h.poll()
	if len(got) != 1 || got[0].ExternalID != "old" || got[0].ContinuedIn != "7b7493f1-new" {
		t.Fatalf("after new row was reported: %+v", got)
	}
}

func TestObservedHistoryIsQuiet(t *testing.T) {
	h := newObsHarness(t, nil)
	// Written 40 minutes ago, no process: within the lookback but already done.
	h.write("projects/-work-demo/old.jsonl", fixture(t), h.now.Add(-40*time.Minute))
	if got := h.poll(); len(got) != 0 {
		t.Fatalf("history reported: %+v", got)
	}
}

func TestObservedChangedFiles(t *testing.T) {
	h := newObsHarness(t, nil)
	at := func(d time.Duration) string { return h.now.Add(d).UTC().Format(time.RFC3339Nano) }
	use := `{"type":"assistant","message":{"id":"m1","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"/work/demo/a.go"}}]},"uuid":"a1","timestamp":"` + at(-2*time.Second) + `"}` + "\n"
	h.write("projects/-work-demo/s1.jsonl", use, h.now)
	h.pidFile(4242, "s1", "busy", "")
	h.procs.procs = []shells.Proc{{PID: 4242, PPID: 1, Start: h.now.Add(-time.Hour)}}
	if got := h.poll(); len(got) != 1 || len(got[0].ChangedFiles) != 0 || got[0].Tool != "Edit" {
		t.Fatalf("edit started: %+v", got)
	}
	// The result arrives in a later pass.
	res := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]},"uuid":"u1","timestamp":"` + at(0) + `"}` + "\n"
	h.write("projects/-work-demo/s1.jsonl", use+res, h.now.Add(time.Second))
	got := h.poll()
	if len(got) != 1 || len(got[0].ChangedFiles) != 1 || got[0].ChangedFiles[0] != "/work/demo/a.go" || got[0].Tool != "" {
		t.Fatalf("edit finished: %+v", got)
	}
}

func TestPassiveScanSkipsTranscriptSessions(t *testing.T) {
	disc := NewSessionDiscovery(t.TempDir(), nil, nil)
	disc.resolveCwd = func(context.Context, int) string { return "/work/demo" }
	var got []protocol.ExternalSessionPayload
	disc.emit = func(p protocol.ExternalSessionPayload) { got = append(got, p) }
	disc.emitIfChanged(protocol.ExternalSessionPayload{ExternalID: "s1", Agent: "claude", Cwd: "/work/demo", Status: "idle", Source: protocol.ObservedSourceTranscript})
	got = nil
	disc.scanProcessList(context.Background(), []psEntry{{pid: 4242, ppid: 1, comm: "claude"}})
	if len(got) != 0 {
		t.Fatalf("passive scan duplicated a transcript session: %+v", got)
	}
}

func TestManagedHookSession(t *testing.T) {
	agent, sid := managedHookSession([]byte(`{"agent":"Claude","event":"Stop","session_id":"s1","task_id":"t1"}`))
	if agent != "claude" || sid != "s1" {
		t.Fatalf("got %q %q", agent, sid)
	}
	if _, sid := managedHookSession([]byte(`{"agent":"claude","event":"Stop","session_id":"s1"}`)); sid != "" {
		t.Fatalf("unmanaged hook marked: %q", sid)
	}
}

func TestClaudeConfigDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	for _, d := range []string{".claude2/projects", ".claude-backup/projects", ".claude3"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dirs := claudeConfigDirs()
	// ~/.claude3 holds no sessions and ~/.claude-backup is not an account.
	if len(dirs) != 2 || dirs[0].Dir != filepath.Join(home, ".claude") || dirs[0].Account != "" ||
		dirs[1].Dir != filepath.Join(home, ".claude2") || dirs[1].Account != "claude2" {
		t.Fatalf("dirs = %+v", dirs)
	}
}

// A watched row's /clear: the row's report says Reset once, and the watch sends one
// reset with the new conversation's events numbered from 1 (the hub and the open tab
// replace the transcript with them), then goes on numbering that conversation.
func TestObservedWatchResetsOnClear(t *testing.T) {
	h := newObsHarness(t, nil)
	h.write("projects/-work-demo/s1.jsonl", fixture(t), h.now.Add(-time.Minute))
	h.pidFile(4242, "s1", "idle", "")
	h.procs.procs = []shells.Proc{{PID: 4242, PPID: 1, Start: h.now.Add(-time.Hour)}}
	if got := h.poll(); len(got) != 1 || got[0].Reset {
		t.Fatalf("first: %+v", got)
	}
	if res := h.o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: "s1", Watch: true}); !res.Available || len(res.Events) < 2 {
		t.Fatalf("transcript: %+v", res)
	}

	prompt := `{"type":"user","message":{"role":"user","content":"Fix the flaky test"},"uuid":"u9","timestamp":"2026-01-01T00:00:01Z"}` + "\n"
	h.write("projects/-work-demo/s2.jsonl", prompt, h.now)
	h.pidFile(4242, "s2", "busy", "")
	got := h.poll()
	if len(got) != 1 || got[0].ExternalID != "s1" || !got[0].Reset || got[0].Title != "Fix the flaky test" {
		t.Fatalf("after /clear: %+v", got)
	}
	var sent []protocol.ObservedEvents
	h.o.pollWatches(context.Background(), func(e protocol.ObservedEvents) { sent = append(sent, e) })
	if len(sent) != 1 || !sent[0].Reset || len(sent[0].Events) == 0 || sent[0].Events[0].Seq != 1 ||
		sent[0].Events[0].Kind != protocol.EventUserMessage || sent[0].Events[0].Text != "Fix the flaky test" {
		t.Fatalf("the watch after /clear: %+v", sent)
	}
	last := sent[0].Events[len(sent[0].Events)-1].Seq

	reply := `{"type":"assistant","message":{"id":"m9","role":"assistant","content":[{"type":"text","text":"Looking."}]},"uuid":"a9","timestamp":"2026-01-01T00:00:02Z"}` + "\n"
	h.write("projects/-work-demo/s2.jsonl", prompt+reply, h.now.Add(time.Second))
	if got := h.poll(); len(got) > 0 && got[0].Reset {
		t.Fatalf("a later report resets again: %+v", got)
	}
	sent = nil
	h.o.pollWatches(context.Background(), func(e protocol.ObservedEvents) { sent = append(sent, e) })
	if len(sent) != 1 || sent[0].Reset || sent[0].Events[0].Seq != last+1 {
		t.Fatalf("the watch after the reply: %+v", sent)
	}
}

func TestObservedTranscriptAndWatch(t *testing.T) {
	h := newObsHarness(t, nil)
	lines := fixture(t)
	cut := strings.Index(lines, `"stop_reason":"end_turn"`)
	cut = strings.LastIndexByte(lines[:cut], '\n') + 1
	h.write("projects/-work-demo/s1.jsonl", lines[:cut], h.now)
	h.poll() // the registry learns the session

	if res := h.o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: "nope"}); res.Available || res.Reason == "" {
		t.Fatalf("unknown session: %+v", res)
	}
	res := h.o.Transcript(context.Background(), protocol.ObservedTranscriptRequest{ExternalID: "s1", Watch: true})
	if !res.Available || len(res.Events) == 0 || res.Events[0].Kind != protocol.EventUserMessage || res.Events[0].Seq != 1 {
		t.Fatalf("transcript: %+v", res)
	}
	turn := res.Events[0].TurnID
	for i, ev := range res.Events {
		if ev.Seq != int64(i+1) || ev.TurnID != turn {
			t.Fatalf("event %d: seq %d turn %q (want %d, %q)", i, ev.Seq, ev.TurnID, i+1, turn)
		}
	}
	last := res.Events[len(res.Events)-1].Seq

	// The session goes on: the watch sends only what's new, numbered on.
	h.write("projects/-work-demo/s1.jsonl", lines, h.now.Add(time.Second))
	var got []protocol.ObservedEvents
	h.o.pollWatches(context.Background(), func(e protocol.ObservedEvents) { got = append(got, e) })
	if len(got) != 1 || got[0].ExternalID != "s1" || got[0].Events[0].Seq != last+1 {
		t.Fatalf("watch: %+v", got)
	}
	if k := got[0].Events; k[len(k)-1].Kind == "" {
		t.Fatal("empty event")
	}
	// Nothing new: nothing sent. Past its TTL the watch lapses.
	got = nil
	h.o.pollWatches(context.Background(), func(e protocol.ObservedEvents) { got = append(got, e) })
	if len(got) != 0 {
		t.Fatalf("resent: %+v", got)
	}
	h.now = h.now.Add(protocol.ObservedWatchTTL + time.Minute)
	h.o.pollWatches(context.Background(), func(protocol.ObservedEvents) {})
	if len(h.o.watches) != 0 {
		t.Fatal("watch did not lapse")
	}
}

func TestObservedSessionStaysEndedAfterLateRecords(t *testing.T) {
	var got []protocol.ExternalSessionPayload
	o := newObservedSessions(observedConfig{}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
	s := observe.Session{Agent: "copilot", ID: "c1", Cwd: "/w", Client: "vscode-agent-host", Alive: true, ModTime: time.Now()}
	ev := func(kind protocol.ChatEventKind, status protocol.ChatStatus, text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: kind, Status: status, Text: text, At: time.Now()}
	}
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "do it"), ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{ev(protocol.EventStatus, protocol.ChatStatusDone, "")}})
	if len(got) != 2 || got[1].Status != protocol.ChatStatusDone || got[0].Client != "vscode-agent-host" {
		t.Fatalf("working then done: %+v", got)
	}
	// Shutdown hooks written after the end: nothing new to show.
	handleRow(o, observe.Update{Session: s})
	if len(got) != 2 {
		t.Fatalf("ended session came back: %+v", got[2:])
	}
	// Resumed with a new prompt: working again, as new activity (its title stays its first prompt).
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{ev(protocol.EventUserMessage, "", "again"), ev(protocol.EventStatus, protocol.ChatStatusWorking, "")}})
	if len(got) != 3 || got[2].Status != protocol.ChatStatusWorking || got[2].Title != "do it" || got[2].Summary != "" {
		t.Fatalf("resumed: %+v", got)
	}
}

func TestObservedSessionTitleAndRetitle(t *testing.T) {
	var got []protocol.ExternalSessionPayload
	disc := NewSessionDiscovery(t.TempDir(), nil, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
	o := newObservedSessions(observedConfig{}, disc.emitIfChanged)
	s := observe.Session{Agent: "claude", ID: "s-title", Cwd: "/w", Alive: true, ModTime: time.Now()}
	ev := func(kind protocol.ChatEventKind, status protocol.ChatStatus, text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: kind, Status: status, Text: text, At: time.Now()}
	}

	// First prompt sets Title (not Summary); a second prompt does not overwrite it.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "First prompt\nsecond line"),
		ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	if len(got) != 1 || got[0].Title != "First prompt" || got[0].Summary != "" {
		t.Fatalf("first prompt: %+v", got)
	}
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "Follow-up prompt"),
	}})
	if len(got) != 1 || got[0].Title != "First prompt" {
		t.Fatalf("follow-up prompt overwrote title: %+v", got)
	}

	// Agent ai-title replaces the prompt title and emits even with no status change.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventTitle, "", "Fix login redirect"),
	}})
	if len(got) != 2 || got[1].Title != "Fix login redirect" || got[1].Summary != "" {
		t.Fatalf("ai-title: %+v", got)
	}

	// A live retitle from the agent updates Title again.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventTitle, "", "Fix OAuth redirect"),
	}})
	if len(got) != 3 || got[2].Title != "Fix OAuth redirect" || got[2].Summary != "" {
		t.Fatalf("retitle: %+v", got)
	}

	// Placeholder titles ("New session", "New chat") never lock out the first prompt.
	s2 := observe.Session{Agent: "grok", ID: "s-placeholder", Cwd: "/w", Alive: true, ModTime: time.Now()}
	handleRow(o, observe.Update{Session: s2, Events: []protocol.AgentChatEvent{
		ev(protocol.EventTitle, "", "New session"),
		ev(protocol.EventStatus, protocol.ChatStatusIdle, ""),
	}})
	handleRow(o, observe.Update{Session: s2, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "Inspect router logs"),
		ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	if last := got[len(got)-1]; last.Title != "Inspect router logs" {
		t.Fatalf("placeholder title blocked prompt title: %+v", last)
	}

	// Sidecar Session.Title (agy conversation_summaries.db, copilot workspace.yaml)
	// replaces a prompt title on a later update even with no new transcript events.
	s3 := observe.Session{Agent: "agy", ID: "s-sidecar", Cwd: "/w", Alive: true, ModTime: time.Now()}
	handleRow(o, observe.Update{Session: s3, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "Go research delta.dev and understand it"),
		ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	if last := got[len(got)-1]; last.Title != "Go research delta.dev and understand it" {
		t.Fatalf("sidecar initial prompt: %+v", last)
	}
	s3.Title = "Delta.dev Product Research"
	handleRow(o, observe.Update{Session: s3})
	if last := got[len(got)-1]; last.Title != "Delta.dev Product Research" {
		t.Fatalf("sidecar title update: %+v", last)
	}
}

// A session whose records say it waits (copilot's permission prompt) shows awaiting_decision
// with what it waits for, and working again once answered (SYR-PDFFZ).
func TestObservedWaitingFromRecords(t *testing.T) {
	var got []protocol.ExternalSessionPayload
	o := newObservedSessions(observedConfig{}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
	s := observe.Session{Agent: "copilot", ID: "c1", Cwd: "/w", Alive: true, ModTime: time.Now()}
	status := func(st protocol.ChatStatus, text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: st, Text: text, At: time.Now()}
	}
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		status(protocol.ChatStatusWorking, ""), status(protocol.ChatStatusAwaitingDecision, "approve shell: make clean"),
	}})
	if len(got) != 1 || got[0].Status != protocol.ChatStatusAwaitingDecision || got[0].Waiting != "approve shell: make clean" {
		t.Fatalf("waiting: %+v", got)
	}
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{status(protocol.ChatStatusWorking, "")}})
	if len(got) != 2 || got[1].Status != protocol.ChatStatusWorking || got[1].Waiting != "" {
		t.Fatalf("approved: %+v", got)
	}
}

func TestObservedSettlementPopulatedOnIdleAndClearedOnNextTurn(t *testing.T) {
	var got []protocol.ExternalSessionPayload
	o := newObservedSessions(observedConfig{}, func(p protocol.ExternalSessionPayload) { got = append(got, p) })
	s := observe.Session{Agent: "claude", ID: "s-settle", Cwd: "/w", Alive: true, ModTime: time.Now()}
	ev := func(kind protocol.ChatEventKind, status protocol.ChatStatus, text string) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: kind, Status: status, Text: text, At: time.Now()}
	}

	// Working with a mid-turn assistant message: settlement stays empty while working.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "Fix tests"),
		ev(protocol.EventMessage, "", "Opening files.\n\nRunning the test suite now."),
		ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	if len(got) != 1 || got[0].Status != protocol.ChatStatusWorking || got[0].Settlement != "" {
		t.Fatalf("working = %+v", got)
	}

	// Turn completes to idle: last paragraph of the final assistant message becomes Settlement.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventMessage, "", "Updated the handler.\n\nAll tests pass with zero warnings."),
		ev(protocol.EventStatus, protocol.ChatStatusIdle, ""),
	}})
	if len(got) != 2 || got[1].Status != protocol.ChatStatusIdle || got[1].Settlement != "All tests pass with zero warnings." {
		t.Fatalf("idle = %+v", got)
	}

	// Next prompt resets Settlement.
	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		ev(protocol.EventUserMessage, "", "Now update docs"),
		ev(protocol.EventStatus, protocol.ChatStatusWorking, ""),
	}})
	if len(got) != 3 || got[2].Status != protocol.ChatStatusWorking || got[2].Settlement != "" {
		t.Fatalf("next turn = %+v", got)
	}
}

// A live session with nothing in it yet (just started, or a new conversation after
// /clear) reports ready until its first prompt; after a turn it is idle, not ready.
func TestObservedReadyUntilFirstPrompt(t *testing.T) {
	var got []protocol.ExternalSessionPayload
	now := time.Date(2026, 12, 6, 17, 13, 35, 0, time.UTC)
	o := newObservedSessions(observedConfig{Now: func() time.Time { return now }}, func(p protocol.ExternalSessionPayload) {
		got = append(got, p)
	})
	s := observe.Session{Agent: "agy", ID: "cleared-1", Path: "/w/cleared-1.db", Cwd: "/w", Alive: true, ModTime: now}

	handleRow(o, observe.Update{Session: s})
	if len(got) != 1 || got[0].Status != protocol.ChatStatusReady || got[0].Title != "" {
		t.Fatalf("new session report = %+v", got)
	}

	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		{Kind: protocol.EventUserMessage, Text: "Look at the latest screenshot", At: now},
		{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, At: now},
	}})
	if len(got) != 2 || got[1].Status != protocol.ChatStatusWorking || got[1].Title != "Look at the latest screenshot" {
		t.Fatalf("after prompt = %+v", got)
	}

	handleRow(o, observe.Update{Session: s, Events: []protocol.AgentChatEvent{
		{Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn, At: now},
		{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle, At: now},
	}})
	if len(got) != 3 || got[2].Status != protocol.ChatStatusIdle {
		t.Fatalf("after turn = %+v", got)
	}

	// A session an earlier run reported is not new, whatever this run has read of it.
	carried := observe.Session{Agent: "agy", ID: "carried-1", Path: "/w/carried-1.db", Cwd: "/w", Alive: true, ModTime: now}
	handleRow(o, observe.Update{Session: carried, Carried: true})
	if last := got[len(got)-1]; last.ExternalID != "carried-1" || last.Status != protocol.ChatStatusIdle {
		t.Fatalf("carried session = %+v, want idle", last)
	}
}
