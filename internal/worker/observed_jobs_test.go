package worker

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// jobsFixture is an observed claude session with its transcript folder, live.
type jobsFixture struct {
	o    *observedSessions
	s    observe.Session
	dir  string
	now  time.Time
	sent []protocol.ExternalSessionNodes
}

func newJobsFixture(t *testing.T) *jobsFixture {
	t.Helper()
	dir := t.TempDir()
	f := &jobsFixture{dir: dir, now: time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)}
	f.s = observe.Session{Agent: "claude", ID: "sess1", Path: filepath.Join(dir, "sess1.jsonl"), Status: protocol.ChatStatusWorking}
	f.o = &observedSessions{now: func() time.Time { return f.now }, st: map[string]*observedState{}}
	f.o.st[f.s.Key()] = &observedState{conv: "sess1", p: protocol.ExternalSessionPayload{ExternalID: "sess1"}, live: true}
	return f
}

func (f *jobsFixture) events(lines ...string) {
	evs := observe.ClaudeEvents(f.s.ID, []byte(strings.Join(lines, "\n")+"\n"))
	f.o.mu.Lock()
	f.o.applyJobEvents(f.s, evs)
	f.o.mu.Unlock()
}

func (f *jobsFixture) tick() []protocol.ActivityNode {
	f.sent = nil
	f.o.tickJobs(func(m protocol.ExternalSessionNodes) { f.sent = append(f.sent, m) })
	if len(f.sent) == 0 {
		return nil
	}
	return f.sent[len(f.sent)-1].Nodes
}

// sh is one shell process of a row's tree, as the tracker reports it.
type sh struct {
	PID       int
	Command   string
	StartedAt time.Time
	Busy      bool
}

func shellProcs(list []sh) activity.Procs {
	out := make(activity.Procs, 0, len(list))
	for _, s := range list {
		out = append(out, ownership.Proc{ProcNode: ownership.ProcNode{PID: s.PID, Kind: protocol.NodeShell},
			Command: s.Command, Start: s.StartedAt, Busy: s.Busy, Since: s.StartedAt})
	}
	return out
}

func jobLines(jobs []protocol.ActivityNode) string {
	var out []string
	for _, j := range jobs {
		s := j.ID + " " + string(j.Kind) + " " + string(j.State)
		if j.Label != "" {
			s += " (" + j.Label + ")"
		}
		if j.PID > 0 {
			s += " pid"
		}
		if j.ExitCode != nil {
			s += " exit"
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

const (
	bgBash   = `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"tb","name":"Bash","input":{"command":"go test ./...","run_in_background":true}}]},"timestamp":"2026-11-29T16:00:00Z"}`
	bgResult = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tb","content":"Command running in background with ID: b1. Output is being written to: OUT. You will be notified."}]},"toolUseResult":{"backgroundTaskId":"b1"},"timestamp":"2026-11-29T16:00:01Z"}`
	bgAgent  = `{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"ta","name":"Agent","input":{"description":"Survey code","prompt":"look around","run_in_background":true}}]},"timestamp":"2026-11-29T16:00:02Z"}`
	agentRes = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"ta","content":"Async agent launched successfully."}]},"toolUseResult":{"isAsync":true,"agentId":"a7"},"timestamp":"2026-11-29T16:00:03Z"}`
)

func notification(task, tool, status, summary string) string {
	return `{"type":"user","origin":{"kind":"task-notification"},"message":{"role":"user","content":"<task-notification>\n<task-id>` + task +
		`</task-id>\n<tool-use-id>` + tool + `</tool-use-id>\n<status>` + status + `</status>\n<summary>` + summary +
		`</summary>\n</task-notification>"},"timestamp":"2026-11-29T16:00:30Z"}`
}

func TestObservedJobsLifecycle(t *testing.T) {
	f := newJobsFixture(t)
	out := filepath.Join(f.dir, "claude-501", "proj", "sess1", "tasks", "b1.output")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("\x1b[32mok\x1b[0m  pkg/a\nFAIL pkg/b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The sub-agent's own transcript and meta, beside the session's.
	sub := filepath.Join(f.dir, "sess1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	subLines := strings.Join([]string{
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"look around"},"timestamp":"2026-11-29T16:00:02Z"}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"s1","content":[{"type":"tool_use","id":"g1","name":"Grep","input":{"pattern":"SetShells"}}]},"timestamp":"2026-11-29T16:00:04Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sub, "agent-a7.jsonl"), []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "agent-a7.meta.json"), []byte(`{"agentType":"Explore","toolUseId":"ta"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	f.events(bgBash, strings.Replace(bgResult, "OUT", jsonEscape(t, out), 1), bgAgent, agentRes)
	f.o.setProcs("sess1", shellProcs([]sh{
		{PID: 41, Command: "go test ./...", StartedAt: f.now.Add(200 * time.Millisecond), Busy: true},
		{PID: 42, Command: "npx ng serve", StartedAt: f.now.Add(-time.Hour)},
	}))
	f.now = f.now.Add(5 * time.Second)
	got := jobLines(f.tick())
	want := "tb shell running pid\nta subagent working (Search: SetShells)\npid:42:" +
		itoa64(f.now.Add(-5*time.Second-time.Hour).UnixMilli()) + " shell idle pid"
	if got != want {
		t.Fatalf("jobs:\n%s\nwant:\n%s", got, want)
	}
	if n, _ := (protocol.SessionActivity{Nodes: f.sent[0].Nodes}).ShellCount(); n != 2 {
		t.Fatalf("shells not reported: %+v", f.sent[0])
	}
	if f.tick() != nil {
		t.Fatal("nothing changed, but a report was sent again")
	}

	// Detail: the shell's output (escapes gone), the sub-agent's prompt and steps.
	d := f.o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: "sess1", NodeID: "tb"})
	if !d.Available || d.Output != "ok  pkg/a\nFAIL pkg/b\n" {
		t.Fatalf("shell detail: %+v", d)
	}
	d = f.o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: "sess1", NodeID: "ta"})
	if !d.Available || d.Prompt != "look around" || d.AgentType != "Explore" || len(d.Events) != 1 || d.Events[0].ToolCall.Name != "Grep" {
		t.Fatalf("agent detail: %+v", d)
	}

	// The shell fails and the agent finishes; both linger, then leave.
	f.events(notification("b1", "tb", "failed", `Background command \"go test\" failed with exit code 1`),
		notification("a7", "ta", "completed", `Agent \"Survey code\" finished`))
	f.o.setProcs("sess1", shellProcs([]sh{{PID: 42, Command: "npx ng serve", StartedAt: f.now.Add(-5*time.Second - time.Hour)}}))
	got = jobLines(f.tick())
	if !strings.HasPrefix(got, "tb shell failed exit\nta subagent done\n") {
		t.Fatalf("after the notifications:\n%s", got)
	}
	f.now = f.now.Add(jobLinger)
	if got := jobLines(f.tick()); strings.Contains(got, "tb ") || strings.Contains(got, "ta ") {
		t.Fatalf("finished jobs still reported after lingering:\n%s", got)
	}
}

func TestObservedJobsEndWithTheSession(t *testing.T) {
	f := newJobsFixture(t)
	f.events(bgAgent)
	if got := jobLines(f.tick()); got != "ta subagent running" {
		t.Fatalf("jobs: %s", got)
	}
	delete(f.o.st, f.s.Key()) // the session ended
	if got := jobLines(f.tick()); got != "ta subagent killed" {
		t.Fatalf("after the session ended: %q", got)
	}
}

func TestObservedJobDetailRefusesOtherFiles(t *testing.T) {
	f := newJobsFixture(t)
	secret := filepath.Join(f.dir, "secret.txt")
	if err := os.WriteFile(secret, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.events(bgBash, strings.Replace(bgResult, "OUT", jsonEscape(t, filepath.Join(f.dir, "tasks", "b1.output")), 1))
	f.o.mu.Lock()
	f.o.jobs["sess1"].jobs["tb"].outputFile = secret // what a forged record could name
	f.o.mu.Unlock()
	if d := f.o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: "sess1", NodeID: "tb"}); d.Available || d.Output != "" {
		t.Fatalf("read a file that isn't a claude output file: %+v", d)
	}
}

// A cursor-agent background shell ends in its terminal file only: the cursor poller
// reads it, and keeps the job while the file says it runs though no process matches
// (cursor-agent's shells read their command from a wrapper's stdin).
func TestObservedJobsPollGrokHostTerminals(t *testing.T) {
	f := newJobsFixture(t)
	f.s.Agent = "grok"
	term := filepath.Join(f.dir, ".grok", "agent-host", "projects", "work-demo", "terminals", "334754.txt")
	if err := os.MkdirAll(filepath.Dir(term), 0o755); err != nil {
		t.Fatal(err)
	}
	header := "---\npid: 1180\ncommand: \"sleep 90; exit 3\"\nstatus: running  \n---\n"
	if err := os.WriteFile(term, []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	f.o.mu.Lock()
	f.o.applyJobEvents(f.s, []protocol.AgentChatEvent{{Kind: protocol.EventJob, At: f.now, Job: &protocol.AgentJob{
		ToolCallID: "c1", TaskID: "334754", Kind: protocol.JobShell, Command: "sleep 90; exit 3", Background: true,
		Status: protocol.JobRunning, OutputFile: term}}})
	f.o.mu.Unlock()
	f.o.setProcs("sess1", shellProcs([]sh{
		{PID: 1180, Command: "/bin/zsh -c IFS= builtin read -r -d '' __cursor_command <&5", StartedAt: f.now, Busy: true}}))
	if got := jobLines(f.tick()); !strings.HasPrefix(got, "c1 shell running\n") {
		t.Fatalf("jobs: %s", got)
	}
	f.now = f.now.Add(jobOrphanAfter + time.Second)
	f.tick()
	f.o.mu.Lock()
	kept := f.o.jobs["sess1"].jobs["c1"] != nil
	f.o.mu.Unlock()
	if !kept {
		t.Fatal("a shell its terminal file says runs was dropped for want of a process")
	}
	ended := strings.Replace(header, "running  ", "failed   ", 1) + "partial\n\n---\nexit_code: 3\nelapsed_ms: 90000\n---\n"
	if err := os.WriteFile(term, []byte(ended), 0o644); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second) // polled at most every jobPollEvery
	if got := jobLines(f.tick()); strings.Contains(got, "c1 shell failed") {
		t.Fatalf("polled again within %v: %s", jobPollEvery, got)
	}
	f.now = f.now.Add(jobPollEvery)
	got := f.tick()
	if len(got) == 0 || got[0].ID != "c1" || got[0].State != protocol.NodeFailed || got[0].ExitCode == nil || *got[0].ExitCode != 3 {
		t.Fatalf("after the shell ended: %s", jobLines(got))
	}
	d := f.o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: "sess1", NodeID: "c1"})
	if !d.Available || !strings.Contains(d.Output, "exit_code: 3") {
		t.Fatalf("detail: %+v", d)
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// jsonEscape escapes s for embedding inside a JSON string literal (e.g. Windows paths).
func jsonEscape(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b[1 : len(b)-1])
}

// A running shell job no process matches is dropped after a minute only when the
// session's shells are visible at all: an agent that runs commands outside its process
// tree keeps its jobs until its records end them.
func TestObservedJobsOrphansNeedVisibleShells(t *testing.T) {
	f := newJobsFixture(t)
	f.events(bgBash)
	f.now = f.now.Add(2 * jobOrphanAfter)
	if got := jobLines(f.tick()); got != "tb shell running" {
		t.Fatalf("no shells seen: %q", got)
	}
	f.o.setProcs("sess1", shellProcs([]sh{{PID: 9, Command: "npm run dev", StartedAt: f.now}}))
	if got := jobLines(f.tick()); strings.Contains(got, "tb ") {
		t.Fatalf("an unmatched job stayed although the session's shells are visible: %q", got)
	}
}

// A grok sub-agent (subagent_spawned / subagent_finished, with no tool call id) is a job
// keyed by its own id, running and then done (SYR-F1E85). testdata is real grok 1.0.92.
func TestObservedJobsGrokSubagent(t *testing.T) {
	f := newJobsFixture(t)
	f.s.Agent = "grok"
	raw, err := os.ReadFile("observe/testdata/grok-subagents.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSpace(string(raw)), "\n")
	apply := func(line string) {
		f.o.mu.Lock()
		f.o.applyJobEvents(f.s, observe.GrokEvents(f.s.ID, []byte(line+"\n")))
		f.o.mu.Unlock()
	}
	const id = "01a1a399-0000-7000-8000-000000000002"
	apply(lines[0])
	if got := jobLines(f.tick()); got != id+" subagent running" {
		t.Fatalf("spawned: %q", got)
	}
	apply(lines[1])
	if got := jobLines(f.tick()); got != id+" subagent done" {
		t.Fatalf("finished: %q", got)
	}
}

// Reproduces syred restarting mid-run while a Claude background sub-agent is still active:
// observe.Registry resumes from its persisted byte offset (u.Carried == true) with no new
// events, and hydrate replays the session from offset 0 to recover the running
// sub-agent while dropping historical sub-agents that finished long ago.
func TestObservedJobsHydrateAfterRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 29, 16, 10, 0, 0, time.UTC)
	sessPath := filepath.Join(dir, "sess1.jsonl")
	oldDoneAgent := `{"type":"assistant","message":{"id":"m0","content":[{"type":"tool_use","id":"told","name":"Agent","input":{"description":"Old task","prompt":"done long ago","run_in_background":true}}]},"timestamp":"2026-11-29T16:00:00Z"}`
	oldDoneNotif := notification("a0", "told", "completed", `Agent \"Old task\" finished`)
	if err := os.WriteFile(sessPath, []byte(strings.Join([]string{oldDoneAgent, oldDoneNotif, bgAgent, agentRes}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sess1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	subLines := strings.Join([]string{
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"Implement F4a"},"timestamp":"2026-11-29T16:00:02Z"}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"s1","content":[{"type":"tool_use","id":"g1","name":"Grep","input":{"pattern":"checker"}}]},"timestamp":"2026-11-29T16:05:00Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sub, "agent-a7.jsonl"), []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "agent-a7.meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"ta"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	o := &observedSessions{
		now:     func() time.Time { return now },
		st:      map[string]*observedState{},
		sources: []observe.Source{&observe.ClaudeSource{}},
		emit:    func(protocol.ExternalSessionPayload) {},
	}
	s := observe.Session{Agent: "claude", ID: "sess1", Path: sessPath, Size: info.Size(), ModTime: now, Status: protocol.ChatStatusWorking}
	o.handle(observe.Update{Kind: observe.UpdateEvents, Session: s, Carried: true})

	var sent []protocol.ExternalSessionNodes
	o.tickJobs(func(m protocol.ExternalSessionNodes) { sent = append(sent, m) })
	if len(sent) != 1 || len(sent[0].Nodes) != 1 {
		t.Fatalf("expected 1 hydrated active sub-agent, got %+v", sent)
	}
	j := sent[0].Nodes[0]
	if j.ID != "ta" || j.Kind != protocol.NodeSubagent || j.State != protocol.NodeWorking || j.Label != "Search: checker" || j.AgentType != "general-purpose" {
		t.Fatalf("unexpected hydrated job: %+v", j)
	}
	detail := o.NodeDetail(context.Background(), protocol.NodeDetailRequest{ExternalID: "sess1", NodeID: "ta"})
	if !detail.Available || detail.Prompt != "Implement F4a" || len(detail.Events) != 1 {
		t.Fatalf("unexpected hydrated job detail: %+v", detail)
	}
}

// Claude Code can launch Agent calls asynchronously (toolUseResult isAsync/async_launched)
// even when run_in_background is omitted on the tool_use input. The tool_result must
// promote the job to background rather than marking it done immediately.
func TestObservedClaudeAsyncAgentWithoutRunInBackground(t *testing.T) {
	f := newJobsFixture(t)
	sub := filepath.Join(f.dir, "sess1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	subLines := strings.Join([]string{
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"Implement ownership tree"},"timestamp":"2026-11-29T16:00:02Z"}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"s1","content":[{"type":"tool_use","id":"g1","name":"Bash","input":{"command":"go test ./..."}}]},"timestamp":"2026-11-29T16:00:04Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sub, "agent-a8.jsonl"), []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "agent-a8.meta.json"), []byte(`{"agentType":"general-purpose","description":"Ownership tree","toolUseId":"ta_auto"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	autoAgent := `{"type":"assistant","message":{"id":"m3","content":[{"type":"tool_use","id":"ta_auto","name":"Agent","input":{"description":"Ownership tree","subagent_type":"general-purpose","prompt":"Implement ownership tree"}}]},"timestamp":"2026-11-29T16:00:02Z"}`
	autoRes := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"ta_auto","content":[{"type":"text","text":"Async agent launched successfully."}]}]},"toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"a8","description":"Ownership tree"},"timestamp":"2026-11-29T16:00:03Z"}`

	f.events(autoAgent, autoRes)
	f.now = f.now.Add(5 * time.Second)
	jobs := f.tick()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 active sub-agent, got %+v", jobs)
	}
	j := jobs[0]
	if j.ID != "ta_auto" || j.Kind != protocol.NodeSubagent || !j.Background || j.Title != "Ownership tree" ||
		j.State != protocol.NodeWorking || j.Label != "Run: go test ./..." || j.AgentTaskID != "a8" {
		t.Fatalf("unexpected async sub-agent job: %+v", j)
	}

	// Finishes only once Claude writes the task-notification.
	f.now = f.now.Add(25 * time.Second)
	f.events(notification("a8", "ta_auto", "completed", `Agent \"Ownership tree\" finished`))
	if got := jobLines(f.tick()); got != "ta_auto subagent done" {
		t.Fatalf("expected done after notification, got %q", got)
	}
}

// When a Claude process switches conversations within the same row (e.g. /clear or fork),
// a background sub-agent started in the earlier conversation reports its <task-notification>
// in the current conversation's transcript. The earlier conversation's job must finish too.
func TestObservedJobsFinishAcrossRowConversationSwitch(t *testing.T) {
	f := newJobsFixture(t)
	s2 := observe.Session{Agent: "claude", ID: "sess2", Path: filepath.Join(f.dir, "sess2.jsonl"), Status: protocol.ChatStatusWorking}
	f.o.out = map[string]*rowState{
		"row1": {current: "sess2", convs: []string{"sess1", "sess2"}},
	}
	f.o.convRow = map[string]string{"sess1": "row1", "sess2": "row1"}
	f.o.known = map[string]observe.Session{"sess1": f.s, "sess2": s2}

	f.events(bgAgent, agentRes)
	if got := jobLines(f.tick()); got != "ta subagent running" {
		t.Fatalf("expected running sub-agent, got %q", got)
	}

	// Notification arrives in sess2 (without tool-use-id, matching by task-id a7).
	f.now = f.now.Add(10 * time.Second)
	evs := observe.ClaudeEvents(s2.ID, []byte(notification("a7", "", "completed", `Agent \"Implement F4a\" finished`)+"\n"))
	f.o.mu.Lock()
	f.o.applyJobEvents(s2, evs)
	f.o.mu.Unlock()

	if got := jobLines(f.tick()); got != "ta subagent done" {
		t.Fatalf("expected sub-agent finished via sibling conversation notification, got %q", got)
	}
}

// When Claude writes "finished":true to the current conversation's subagents/*.meta.json
// after a conversation switch while leaving the earlier conversation's meta.json unchanged,
// tickJobs must still observe the finished state by polling the row's current conversation.
func TestObservedJobsPollFinishedMetaInCurrentConversation(t *testing.T) {
	f := newJobsFixture(t)
	s2 := observe.Session{Agent: "claude", ID: "sess2", Path: filepath.Join(f.dir, "sess2.jsonl"), Status: protocol.ChatStatusWorking}
	f.o.out = map[string]*rowState{
		"row1": {current: "sess2", convs: []string{"sess1", "sess2"}},
	}
	f.o.convRow = map[string]string{"sess1": "row1", "sess2": "row1"}
	f.o.known = map[string]observe.Session{"sess1": f.s, "sess2": s2}

	sub1 := filepath.Join(f.dir, "sess1", "subagents")
	sub2 := filepath.Join(f.dir, "sess2", "subagents")
	if err := os.MkdirAll(sub1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub2, 0o755); err != nil {
		t.Fatal(err)
	}
	finalMsg := `{"type":"assistant","isSidechain":true,"message":{"id":"s1","content":[{"type":"text","text":"All done."}],"stop_reason":"end_turn"},"timestamp":"2026-11-29T16:00:05Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(sub1, "agent-a7.jsonl"), []byte(finalMsg), 0o644); err != nil {
		t.Fatal(err)
	}
	// sess1's meta.json is stale (no "finished":true).
	if err := os.WriteFile(filepath.Join(sub1, "agent-a7.meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"ta","requestShape":"background"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// sess2's meta.json has "finished":true.
	if err := os.WriteFile(filepath.Join(sub2, "agent-a7.jsonl"), []byte(finalMsg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub2, "agent-a7.meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"ta","requestShape":"background","finished":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	f.events(bgAgent, agentRes)
	f.now = f.now.Add(5 * time.Second)
	if got := jobLines(f.tick()); got != "ta subagent done" {
		t.Fatalf("expected sub-agent finished via current conversation meta.json, got %q", got)
	}
}

// TestObservedJobsHandOffToContinuedSession: claude moved the conversation to a
// background session (a continued-in record ends the old transcript) while two
// background sub-agents ran. The new session's transcript copies their launches and
// gets their notifications; the old one never does, and its sub-agent folder's metas
// never say finished. The old conversation lets them go; the new one ends them.
func TestObservedJobsHandOffToContinuedSession(t *testing.T) {
	f := newJobsFixture(t)
	bgAgent2 := strings.NewReplacer(`"m2"`, `"m3"`, `"ta"`, `"tc"`, "Survey code", "Fix tests").Replace(bgAgent)
	agentRes2 := strings.NewReplacer(`"ta"`, `"tc"`, `"a7"`, `"a9"`).Replace(agentRes)
	launches := []string{bgAgent, agentRes, bgAgent2, agentRes2}
	// The old session's sub-agent folder: metas claude never finishes there.
	sub := filepath.Join(f.dir, "sess1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ id, tool string }{{"a7", "ta"}, {"a9", "tc"}} {
		if err := os.WriteFile(filepath.Join(sub, "agent-"+a.id+".jsonl"), []byte(`{"type":"user","isSidechain":true,"message":{"role":"user","content":"go"},"timestamp":"2026-11-29T16:00:02Z"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "agent-"+a.id+".meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"`+a.tool+`","requestShape":"background"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.events(launches...)
	if got := jobLines(f.tick()); got != "ta subagent thinking\ntc subagent thinking" && got != "ta subagent running\ntc subagent running" {
		t.Fatalf("before the hand-off: %q", got)
	}

	// The new session, a row of its own.
	s2 := observe.Session{Agent: "claude", ID: "sess2", Path: filepath.Join(f.dir, "sess2.jsonl"), Status: protocol.ChatStatusWorking}
	f.o.st[s2.Key()] = &observedState{conv: "sess2", p: protocol.ExternalSessionPayload{ExternalID: "sess2"}, live: true}
	apply := func(s observe.Session, lines ...string) {
		evs := observe.ClaudeEvents(s.ID, []byte(strings.Join(lines, "\n")+"\n"))
		f.o.mu.Lock()
		f.o.applyJobEvents(s, evs)
		f.o.mu.Unlock()
	}
	f.now = f.now.Add(10 * time.Second)
	f.events(`{"type":"continued-in","timestamp":"2026-11-29T16:00:10Z","sessionId":"sess1","continuedInSessionId":"sess2"}`)
	apply(s2, launches...)
	byRow := func() map[string]string {
		f.sent = nil
		f.o.tickJobs(func(m protocol.ExternalSessionNodes) { f.sent = append(f.sent, m) })
		out := map[string]string{}
		for _, m := range f.sent {
			out[m.ExternalID] = jobLines(m.Nodes)
		}
		return out
	}
	got := byRow()
	if got["sess1"] != "" || got["sess2"] == "" {
		t.Fatalf("after the hand-off: %q", got)
	}

	// Polls later, the old folder still says nothing (its metas never finish).
	f.now = f.now.Add(subagentLookEvery)
	if got := byRow(); got["sess1"] != "" {
		t.Fatalf("the old conversation polled its folder again: %q", got)
	}
	// The new session hears both end (notifications at 16:00:30).
	f.now = time.Date(2026, 11, 29, 16, 0, 35, 0, time.UTC)
	apply(s2, notification("a7", "ta", "completed", "done"), notification("a9", "tc", "completed", "done"))
	got = byRow()
	if got["sess2"] != "ta subagent done\ntc subagent done" {
		t.Fatalf("the new session's sub-agents: %q", got)
	}

	// syred started after the hand-off reads the old transcript whole: nothing runs.
	f2 := newJobsFixture(t)
	f2.events(append(launches, `{"type":"continued-in","timestamp":"2026-11-29T16:00:10Z","sessionId":"sess1","continuedInSessionId":"sess2"}`)...)
	if got := f2.tick(); len(got) != 0 {
		t.Fatalf("after a restart: %s", jobLines(got))
	}
}

// Reproduces syred restarting after Claude already continued a conversation in a
// background session: observe.Registry has the old transcript's offset at EOF
// (u.Carried == true, no new events), and hydrate replays the file from byte 0.
// The continued-in record at the end must still hand off the old sub-agents AND
// restore st.continuedIn so the old row doesn't resurrect zombie sub-agents.
func TestObservedJobsHydrateContinuedSessionAfterRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC)
	sessPath := filepath.Join(dir, "sess1.jsonl")
	bgAgent2 := strings.NewReplacer(`"m2"`, `"m3"`, `"ta"`, `"tc"`, "Survey code", "Fix tests").Replace(bgAgent)
	agentRes2 := strings.NewReplacer(`"ta"`, `"tc"`, `"a7"`, `"a9"`).Replace(agentRes)
	continued := `{"type":"continued-in","timestamp":"2026-12-08T16:36:06Z","sessionId":"sess1","continuedInSessionId":"sess2"}`
	raw := strings.Join([]string{bgAgent, agentRes, bgAgent2, agentRes2, continued}, "\n") + "\n"
	if err := os.WriteFile(sessPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stale subagent folder whose metas never got finished:true (Claude finished them in sess2).
	sub := filepath.Join(dir, "sess1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ id, tool string }{{"a7", "ta"}, {"a9", "tc"}} {
		if err := os.WriteFile(filepath.Join(sub, "agent-"+a.id+".jsonl"), []byte(`{"type":"assistant","isSidechain":true,"message":{"id":"m","content":[{"type":"text","text":"done"}]},"timestamp":"2026-12-08T16:40:00Z"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "agent-"+a.id+".meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"`+a.tool+`","requestShape":"background"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	o := newObservedSessions(observedConfig{
		ClaudeDirs: func() []observe.ClaudeDir { return []observe.ClaudeDir{{Dir: dir}} },
		Now:        func() time.Time { return now },
	}, func(protocol.ExternalSessionPayload) {})

	info, err := os.Stat(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	sess := observe.Session{
		Agent:   "claude",
		ID:      "sess1",
		Path:    sessPath,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Status:  protocol.ChatStatusIdle,
	}
	// Carried == true with empty Events simulates syred restarting with offset already at EOF.
	o.handle(observe.Update{Kind: observe.UpdateEvents, Session: sess, Carried: true})

	o.mu.Lock()
	st := o.st[sess.Key()]
	gotContinued := ""
	if st != nil {
		gotContinued = st.continuedIn
	}
	o.mu.Unlock()
	if gotContinued != "sess2" {
		t.Fatalf("st.continuedIn after restart hydration = %q, want sess2", gotContinued)
	}

	var sent []protocol.ExternalSessionNodes
	o.tickJobs(func(m protocol.ExternalSessionNodes) { sent = append(sent, m) })
	if len(sent) != 0 {
		t.Fatalf("expected 0 zombie sub-agents after restart hydration, got %+v", sent)
	}
	// Even after another sub-agent poll interval, the stale subagents/ folder is not resurrected.
	now = now.Add(subagentLookEvery)
	o.tickJobs(func(m protocol.ExternalSessionNodes) { sent = append(sent, m) })
	if len(sent) != 0 {
		t.Fatalf("stale subagents resurrected on later poll: %+v", sent)
	}
}

type chunkedSource struct {
	agent  string
	chunks [][]protocol.AgentChatEvent
}

func (c *chunkedSource) Agent() string { return c.agent }
func (c *chunkedSource) Discover(context.Context, time.Time) ([]observe.Session, error) {
	return nil, nil
}
func (c *chunkedSource) Read(_ context.Context, _ observe.Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	i := int(offset)
	if i < 0 || i >= len(c.chunks) {
		return nil, offset, nil
	}
	return c.chunks[i], offset + 1, nil
}

// hydrate must scan to EOF past 8 chunks so large transcripts (>32 MiB) never miss
// job completions or continued-in records near the end of the file.
func TestObservedJobsHydrateScansPastEightChunks(t *testing.T) {
	now := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC)
	chunks := make([][]protocol.AgentChatEvent, 12)
	chunks[0] = []protocol.AgentChatEvent{{
		Kind: protocol.EventJob,
		At:   now.Add(-time.Hour),
		Job:  &protocol.AgentJob{ToolCallID: "ta", TaskID: "a7", Kind: protocol.JobAgent, Status: protocol.JobRunning, Background: true, Title: "Early agent"},
	}}
	// Chunk 11 (past the old 8-chunk cap) finishes the agent and continues the session.
	chunks[11] = []protocol.AgentChatEvent{{
		Kind:        protocol.EventContinued,
		At:          now.Add(-30 * time.Minute),
		ContinuedIn: "sess2",
	}}
	src := &chunkedSource{agent: "claude", chunks: chunks}
	o := &observedSessions{
		sources: []observe.Source{src},
		now:     func() time.Time { return now },
		st:      map[string]*observedState{},
		jobs:    map[string]*sessionJobs{},
		rowJobs: map[string]*rowJobs{},
	}
	sess := observe.Session{Agent: "claude", ID: "sess1", Path: "/fake/sess1.jsonl", Size: int64(len(chunks)), Status: protocol.ChatStatusIdle}
	gotContinued := o.hydrate(context.Background(), sess).continuedIn
	if gotContinued != "sess2" {
		t.Fatalf("hydrate continuedIn = %q, want sess2", gotContinued)
	}
	if sj := o.jobs["sess1"]; sj != nil && len(sj.order) != 0 {
		t.Fatalf("expected 0 active jobs after scanning chunk 11, got %d", len(sj.order))
	}
}

// A session idle since before syred restarted writes nothing more: its title comes from
// the replay of its transcript, the agent's own title before its first prompt. Without
// it the hub lists the session as "New session N".
func TestObservedHydrateRecoversTitleAfterRestart(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"first prompt", "", "sort out the release notes"},
		{"agent's title", `{"type":"ai-title","sessionId":"sess1","aiTitle":"Release notes tidy-up"}` + "\n", "Release notes tidy-up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
			sessPath := filepath.Join(dir, "sess1.jsonl")
			raw := `{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"sort out the release notes"},"uuid":"u1","timestamp":"2026-11-23T16:50:00Z","cwd":"/work/demo","sessionId":"sess1"}` + "\n" + tc.extra
			if err := os.WriteFile(sessPath, []byte(raw), 0o644); err != nil {
				t.Fatal(err)
			}
			o := newObservedSessions(observedConfig{
				ClaudeDirs: func() []observe.ClaudeDir { return []observe.ClaudeDir{{Dir: dir}} },
				Now:        func() time.Time { return now },
			}, func(protocol.ExternalSessionPayload) {})
			info, err := os.Stat(sessPath)
			if err != nil {
				t.Fatal(err)
			}
			sess := observe.Session{Agent: "claude", ID: "sess1", Path: sessPath, Size: info.Size(), ModTime: info.ModTime(), Status: protocol.ChatStatusIdle}
			// Carried with no events: the earlier syred had read the file to its end.
			o.handle(observe.Update{Kind: observe.UpdateEvents, Session: sess, Carried: true})
			o.mu.Lock()
			defer o.mu.Unlock()
			st := o.st[sess.Key()]
			if st == nil {
				t.Fatal("no state for the carried session")
			}
			if st.p.Title != tc.want {
				t.Fatalf("title = %q, want %q", st.p.Title, tc.want)
			}
			if !st.lastWrite.Equal(info.ModTime()) {
				t.Fatalf("lastWrite = %v, want the file's %v", st.lastWrite, info.ModTime())
			}
		})
	}
}

// A session with no title and no prompt (nobody typed into it; another session wrote
// to it) is titled by the agent's own name for it, until a prompt or a title comes.
func TestObservedSessionNameTitlesUntilAPromptOrTitle(t *testing.T) {
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	st := &observedState{}
	st.applySession(observe.Session{Agent: "claude", ID: "s1", Name: "ka-7e"})
	if st.p.Title != "ka-7e" || !st.named || st.titled {
		t.Fatalf("after the name: title %q named %v titled %v", st.p.Title, st.named, st.titled)
	}
	st.applyEvent(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "fix the upload test"}, now)
	if st.p.Title != "fix the upload test" || st.named {
		t.Fatalf("after a prompt: title %q named %v", st.p.Title, st.named)
	}
	st.applySession(observe.Session{Agent: "claude", ID: "s1", Name: "ka-7e"})
	if st.p.Title != "fix the upload test" {
		t.Fatalf("the name replaced the prompt: %q", st.p.Title)
	}
	st.applyEvent(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: "Upload test fix"}, now)
	if st.p.Title != "Upload test fix" || !st.titled {
		t.Fatalf("after a title: %q titled %v", st.p.Title, st.titled)
	}
}
