package chat

import (
	"context"
	"encoding/json/jsontext"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
)

// TestClaudeTaskEvents: claude's own task events (sanitized from claude 2.1.331) become
// EventSubagent: started with the description and whether it runs in the background,
// progress after the turn, done on task_updated / task_notification, and done for every
// running sub-agent when the process exits. (Background shells' task events become jobs:
// TestClaudeShellTaskEvents.)
func TestClaudeTaskEvents(t *testing.T) {
	e, l := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		p.send(`{"type":"system","subtype":"task_started","task_id":"a5229","tool_use_id":"toolu_A","description":"Count files","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent"}`)
		p.send(`{"type":"system","subtype":"task_started","task_id":"b0001","tool_use_id":"toolu_S","description":"sleep 300","task_type":"local_bash"}`)
		p.send(`{"type":"system","subtype":"task_started","task_id":"c0002","tool_use_id":"toolu_C","description":"Docs","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent"}`)
		p.send(`{"type":"system","subtype":"task_updated","task_id":"c0002","patch":{"status":"completed","end_time":1795489544080}}`)
		p.send(`{"type":"result","subtype":"success","is_error":false,"result":"ok","stop_reason":"end_turn","session_id":"s"}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir()}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t", Text: "go"})
	_, seen := rec.wait(t, isKind(protocol.EventTurnEnd))
	var subs []protocol.AgentSubagent
	for _, ev := range seen {
		if ev.Kind == protocol.EventSubagent {
			subs = append(subs, *ev.Subagent)
		}
	}
	if len(subs) != 3 || subs[0] != (protocol.AgentSubagent{ID: "toolu_A", Title: "Count files", TaskID: "a5229", AgentType: "general-purpose", Status: protocol.SubagentRunning, Background: true}) ||
		subs[1].ID != "toolu_C" || subs[2] != (protocol.AgentSubagent{ID: "toolu_C", Status: protocol.SubagentDone}) {
		t.Fatalf("subagent events %+v", subs)
	}
	// After the turn, progress carries claude's description; the exit ends it.
	p := l.last()
	p.send(`{"type":"system","subtype":"task_progress","task_id":"a5229","tool_use_id":"toolu_A","description":"Running List files","last_tool_name":"Bash"}`)
	prog, _ := rec.wait(t, isKind(protocol.EventSubagent))
	if prog.Subagent.Label != "Running List files" || prog.Subagent.Status != protocol.SubagentRunning {
		t.Fatalf("progress %+v", prog.Subagent)
	}
	go p.exit(0, "")
	done, _ := rec.wait(t, isKind(protocol.EventSubagent))
	if *done.Subagent != (protocol.AgentSubagent{ID: "toolu_A", Status: protocol.SubagentDone}) {
		t.Fatalf("exit: %+v", done.Subagent)
	}
}

// TestClaudeShellTaskEvents: a background shell's task events (task_type local_bash)
// become EventJob (SYR-5N1G2): started with its command, ended with its status, exit
// code and output file; one still running when claude exits is killed with it.
func TestClaudeShellTaskEvents(t *testing.T) {
	e, l := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		p.send(`{"type":"system","subtype":"task_started","task_id":"b0001","tool_use_id":"toolu_S","description":"go test ./...","task_type":"local_bash"}`)
		p.send(`{"type":"system","subtype":"task_started","task_id":"b0002","tool_use_id":"toolu_T","description":"npm run dev","task_type":"local_bash"}`)
		p.send(`{"type":"system","subtype":"task_notification","task_id":"b0001","tool_use_id":"toolu_S","status":"failed","output_file":"/tmp/claude-1/x/tasks/b0001.output","summary":"Background command \"go test ./...\" failed with exit code 1"}`)
		p.send(`{"type":"result","subtype":"success","is_error":false,"result":"ok","stop_reason":"end_turn","session_id":"s"}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir()}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t", Text: "go"})
	_, seen := rec.wait(t, isKind(protocol.EventTurnEnd))
	var jobs []protocol.AgentJob
	for _, ev := range seen {
		if ev.Kind == protocol.EventJob {
			jobs = append(jobs, *ev.Job)
		}
		if ev.Kind == protocol.EventSubagent {
			t.Fatalf("a shell became a sub-agent: %+v", ev.Subagent)
		}
	}
	if len(jobs) != 3 || jobs[0].Kind != protocol.JobShell || jobs[0].Command != "go test ./..." || jobs[0].Status != protocol.JobRunning ||
		jobs[2].ToolCallID != "toolu_S" || jobs[2].Status != protocol.JobFailed || jobs[2].ExitCode == nil || *jobs[2].ExitCode != 1 ||
		jobs[2].OutputFile != "/tmp/claude-1/x/tasks/b0001.output" {
		t.Fatalf("job events %+v", jobs)
	}
	go l.last().exit(0, "")
	killed, _ := rec.wait(t, isKind(protocol.EventJob))
	if killed.Job.ToolCallID != "toolu_T" || killed.Job.Status != protocol.JobKilled {
		t.Fatalf("exit: %+v", killed.Job)
	}
}

// TestClaudeSubagentLines: lines with parent_tool_use_id belong to the sub-agent started
// by that Task call. Their stream deltas are reported (marked with the parent) instead of
// dropped, their tool calls and permission prompts carry the parent, and the activity
// deriver gives the sub-agent its own state until the Task's tool_result.
func TestClaudeSubagentLines(t *testing.T) {
	e, l := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		p.send(`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"task1","name":"Task","input":{"description":"Docs for cache flags","prompt":"…","subagent_type":"general-purpose"}}]},"parent_tool_use_id":null}`)
		p.send(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"s1"}},"parent_tool_use_id":"task1"}`)
		p.send(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"Which flags?"}},"parent_tool_use_id":"task1"}`)
		p.send(`{"type":"assistant","message":{"id":"s1","content":[{"type":"tool_use","id":"sb1","name":"Bash","input":{"command":"go test ./internal/cache/..."}}]},"parent_tool_use_id":"task1"}`)
		p.send(`{"type":"control_request","request_id":"perm1","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"sb1","input":{"command":"go test ./internal/cache/..."}}}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir()}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t", Text: "document the flags"})
	el, seen := rec.wait(t, isKind(protocol.EventElicitation))
	if el.ParentToolCallID != "task1" {
		t.Fatalf("permission prompt parent = %q", el.ParentToolCallID)
	}
	var thought protocol.AgentChatEvent
	var subTool *protocol.AgentChatEvent
	for i, ev := range seen {
		switch {
		case ev.Kind == protocol.EventThoughtDelta:
			thought = ev
		case ev.Kind == protocol.EventToolCall && ev.ToolCall.ID == "sb1":
			subTool = &seen[i]
		case ev.Kind == protocol.EventToolCall && ev.ToolCall.ID == "task1" && ev.ParentToolCallID != "":
			t.Fatalf("the Task call itself is the parent's: %+v", ev)
		}
	}
	if thought.ParentToolCallID != "task1" || thought.Text != "Which flags?" || thought.MessageID != "" {
		t.Fatalf("sub-agent thought = %+v", thought)
	}
	if subTool == nil || subTool.ParentToolCallID != "task1" || subTool.ToolCall.Status != "running" {
		t.Fatalf("sub-agent tool = %+v", subTool)
	}

	// The tool result and the Task result.
	if err := s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: "perm1", OptionID: "allow_once"}); err != nil {
		t.Fatal(err)
	}
	p := l.last()
	p.send(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"sb1","content":"ok"}]},"parent_tool_use_id":"task1"}`)
	p.send(`{"type":"assistant","message":{"id":"s2","content":[{"type":"text","text":"Flags documented."}]},"parent_tool_use_id":"task1"}`)
	p.send(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"task1","content":"Flags documented."}]},"parent_tool_use_id":null}`)
	done, seen2 := rec.wait(t, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventToolCall && ev.ToolCall.ID == "task1" && ev.ToolCall.Status == "completed"
	})
	if done.ParentToolCallID != "" {
		t.Fatalf("Task result parent = %q", done.ParentToolCallID)
	}
	var sawSubResult, sawSubMsg bool
	for _, ev := range seen2 {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.ID == "sb1" && ev.ToolCall.Status == "completed" && ev.ParentToolCallID == "task1" {
			sawSubResult = true
		}
		if ev.Kind == protocol.EventMessage && ev.ParentToolCallID == "task1" {
			sawSubMsg = true
		}
		if ev.Kind == protocol.EventMessage && ev.ParentToolCallID == "" {
			t.Fatalf("a sub-agent's text became the parent's message: %+v", ev)
		}
	}
	if !sawSubResult || !sawSubMsg {
		t.Fatalf("sub result %v, sub message %v", sawSubResult, sawSubMsg)
	}

	// Folded by the deriver: the sub-agent worked, asked, and is gone with the Task result.
	act := activity.NewChat("c")
	now := time.Now()
	act.Observe(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, now)
	var maxSubs int
	var asked bool
	for _, ev := range append(seen, seen2...) {
		act.Observe(ev, now)
		a := act.Activity(now)
		subs := a.ActiveAgents()
		maxSubs = max(maxSubs, len(subs))
		for _, sa := range subs {
			if sa.State == protocol.NodeAsking && sa.Title == "Docs for cache flags" && a.State == protocol.ActivityAsking {
				asked = true
			}
		}
	}
	if final := act.Activity(now); maxSubs != 1 || !asked || final.HasActiveAgents() {
		t.Fatalf("max %d sub-agents, asked %v, final %+v", maxSubs, asked, final.Nodes)
	}
}

// TestClaudeAutoBackgroundedSubagent verifies that an Agent call launched without
// run_in_background (and with is_backgrounded:false on task_started) stays alive in
// activity.Chat after tool_result and EventTurnEnd when promoted by tool_use_result
// (isAsync/async_launched) or task_updated (patch.is_backgrounded).
func TestClaudeAutoBackgroundedSubagent(t *testing.T) {
	e, l := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		p.send(`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"toolu_bg1","name":"Agent","input":{"description":"Ownership tree","subagent_type":"general-purpose","prompt":"do it"}}]},"parent_tool_use_id":null}`)
		p.send(`{"type":"system","subtype":"task_started","task_id":"a9","tool_use_id":"toolu_bg1","description":"Ownership tree","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent"}`)
		p.send(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_bg1","content":[{"type":"text","text":"Async agent launched successfully."}]}]},"tool_use_result":{"isAsync":true,"status":"async_launched","agentId":"a9","description":"Ownership tree"},"parent_tool_use_id":null}`)
		p.send(`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"toolu_bg2","name":"Agent","input":{"description":"Enum sweep","subagent_type":"general-purpose","prompt":"sweep"}}]},"parent_tool_use_id":null}`)
		p.send(`{"type":"system","subtype":"task_started","task_id":"a10","tool_use_id":"toolu_bg2","description":"Enum sweep","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent"}`)
		p.send(`{"type":"system","subtype":"task_updated","task_id":"a10","patch":{"is_backgrounded":true}}`)
		p.send(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_bg2","content":"ok"}]},"parent_tool_use_id":null}`)
		p.send(`{"type":"result","subtype":"success","is_error":false,"result":"launched","stop_reason":"end_turn","session_id":"s"}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir()}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	_, seen := rec.wait(t, isKind(protocol.EventTurnEnd))

	act := activity.NewChat("c")
	now := time.Now()
	act.Observe(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, now)
	for _, ev := range seen {
		act.Observe(ev, now)
	}
	subs := act.Activity(now).ActiveAgents()
	if len(subs) != 2 {
		t.Fatalf("expected 2 surviving background sub-agents after turn end, got %+v", subs)
	}
	if subs[0].ID != "toolu_bg1" || !subs[0].Background || subs[1].ID != "toolu_bg2" || !subs[1].Background {
		t.Fatalf("unexpected surviving sub-agents: %+v", subs)
	}

	// Both clear once task_notification reports completion.
	p := l.last()
	p.send(`{"type":"system","subtype":"task_notification","task_id":"a9","tool_use_id":"toolu_bg1","status":"completed"}`)
	done1, _ := rec.wait(t, isKind(protocol.EventSubagent))
	act.Observe(done1, now)
	p.send(`{"type":"system","subtype":"task_notification","task_id":"a10","tool_use_id":"toolu_bg2","status":"completed"}`)
	done2, _ := rec.wait(t, isKind(protocol.EventSubagent))
	act.Observe(done2, now)
	if got := act.Activity(now).ActiveAgents(); len(got) != 0 {
		t.Fatalf("expected 0 active sub-agents after notifications, got %+v", got)
	}
}

func TestClaudeAsyncSubagent(t *testing.T) {
	for in, want := range map[string]bool{
		`{"isAsync":true,"agentId":"a1","description":"Survey"}`:   true,
		`{"status":"async_launched","agentId":"a1"}`:               true,
		`{"status":"completed","agentId":"a1","totalTokens":1200}`: false,
		`"Error: the agent failed"`:                                false,
		``:                                                         false,
	} {
		sa := claudeAsyncSubagent("toolu_1", jsontext.Value(in))
		if got := sa != nil; got != want {
			t.Errorf("%s: async = %v, want %v", in, got, want)
			continue
		}
		if sa != nil && (sa.ID != "toolu_1" || sa.TaskID != "a1" || !sa.Background || sa.Status != protocol.SubagentRunning) {
			t.Errorf("%s: sub-agent = %+v", in, sa)
		}
	}
}

// TestClaudeRestartEndsBackgroundTasks: when Syre itself replaces the claude process (a
// restart for a new effort), its background sub-agents and shells die with it and are
// reported ended, not left running.
func TestClaudeRestartEndsBackgroundTasks(t *testing.T) {
	var prompts atomic.Int32
	e, _ := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		if prompts.Add(1) == 1 {
			p.send(`{"type":"system","subtype":"task_started","task_id":"a5229","tool_use_id":"toolu_A","description":"Count files","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent"}`)
			p.send(`{"type":"system","subtype":"task_started","task_id":"b0001","tool_use_id":"toolu_S","description":"sleep 300","task_type":"local_bash"}`)
		}
		p.send(`{"type":"result","subtype":"success","is_error":false,"result":"ok","stop_reason":"end_turn","session_id":"s"}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir(), Effort: "low"}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "go"})
	rec.wait(t, isKind(protocol.EventTurnEnd))
	if err := s.Control(context.Background(), protocol.AgentChatControl{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t2", Text: "again"})
	_, seen := rec.wait(t, isKind(protocol.EventTurnEnd))
	var agentDone, shellKilled bool
	for _, ev := range seen {
		agentDone = agentDone || ev.Kind == protocol.EventSubagent && *ev.Subagent == (protocol.AgentSubagent{ID: "toolu_A", Status: protocol.SubagentDone})
		shellKilled = shellKilled || ev.Kind == protocol.EventJob && ev.Job.ToolCallID == "toolu_S" && ev.Job.Status == protocol.JobKilled
	}
	if !agentDone || !shellKilled {
		t.Fatalf("after the restart: sub-agent ended %v, shell killed %v", agentDone, shellKilled)
	}
}
