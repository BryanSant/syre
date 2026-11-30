package chat

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// A cursor turn that runs one sub-agent, replayed from testdata/acp/cursor_subagent.jsonl
// (a sanitized capture of cursor-agent 2026.11.22 over ACP with the subagents client
// capability; the child's permission request, which that run's allowlist skipped, has
// the shape cursor sends under the child's sessionId).
func TestACPCursorSubagentRoutedBySession(t *testing.T) {
	s, rec, logPath := openFake(t, fakeOpts{agent: "cursor", fixture: "cursor", scenario: "replay:cursor_subagent"}, protocol.AgentChatOpen{})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "count"}); err != nil {
		t.Fatal(err)
	}
	const task = "call-task-1\nfc_task_0"
	elEv := rec.waitKind(t, protocol.EventElicitation)
	if elEv.ParentToolCallID != task || elEv.Elicitation.ToolCall == nil || elEv.Elicitation.ToolCall.Kind != "execute" {
		t.Fatalf("child permission = %+v", elEv)
	}
	if err := s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: elEv.Elicitation.ID, OptionID: "allow_once"}); err != nil {
		t.Fatal(err)
	}
	if end := turnEnd(t, rec); end.StopReason != "end_turn" {
		t.Fatalf("turn_end = %+v", end)
	}
	rec.wait(t, "status done", func(ev protocol.AgentChatEvent) bool { return ev.Status == protocol.ChatStatusDone })

	var parentMsgs, parentDeltas, childDeltas, childThoughts []string
	var subs []protocol.AgentSubagent
	for _, ev := range rec.all() {
		switch ev.Kind {
		case protocol.EventMessage:
			if ev.ParentToolCallID == "" {
				parentMsgs = append(parentMsgs, ev.Text)
			} else if ev.ParentToolCallID != task || ev.MessageID != "" {
				t.Errorf("child message end = %+v", ev)
			}
		case protocol.EventMessageDelta:
			if ev.ParentToolCallID == "" {
				parentDeltas = append(parentDeltas, ev.Text)
			} else {
				childDeltas = append(childDeltas, ev.ParentToolCallID+"="+ev.Text)
			}
		case protocol.EventThoughtDelta:
			if ev.ParentToolCallID == task {
				childThoughts = append(childThoughts, ev.Text)
			}
		case protocol.EventToolCall:
			child := strings.HasPrefix(ev.ToolCall.ID, "call-ls-1")
			if child != (ev.ParentToolCallID == task) || !child && ev.ParentToolCallID != "" {
				t.Errorf("tool call %q has parent %q", ev.ToolCall.ID, ev.ParentToolCallID)
			}
			if ev.ToolCall.ID == task && ev.ToolCall.Name != "task" {
				t.Errorf("parent tool call name = %q, want %q", ev.ToolCall.Name, "task")
			}
			if ev.ToolCall.Status == "completed" && strings.HasPrefix(ev.ToolCall.Output, "{") {
				t.Errorf("completed tool call %q leaked JSON rawOutput: %q", ev.ToolCall.ID, ev.ToolCall.Output)
			}
		case protocol.EventSubagent:
			subs = append(subs, *ev.Subagent)
		case protocol.EventStatus:
			if ev.Text == "File Count Agent" {
				t.Errorf("session_info_update leaked: %+v", ev)
			}
		}
	}
	if strings.Join(parentMsgs, "|") != "Spawning one sub-agent.\n|**0** entries." {
		t.Errorf("parent messages = %q (the child's reply merged in?)", parentMsgs)
	}
	if strings.Join(parentDeltas, "|") != "Spawning one| sub-agent.\n|**0**| entries." {
		t.Errorf("parent deltas = %q", parentDeltas)
	}
	if strings.Join(childDeltas, "|") != task+"=0" || strings.Join(childThoughts, "|") != "Run ls once.|Empty output." {
		t.Errorf("child deltas = %q thoughts = %q", childDeltas, childThoughts)
	}
	if len(subs) != 2 || subs[0].ID != task || subs[0].Status != protocol.SubagentRunning || subs[0].Title != "Count files with ls" ||
		subs[1].ID != task || subs[1].Status != protocol.SubagentDone {
		t.Errorf("sub-agent events = %+v", subs)
	}
	if !strings.Contains(readLog(t, logPath), `"clientCapabilities":{"_meta":{"subagents":true},`) {
		t.Errorf("subagents capability not advertised: %s", readLog(t, logPath))
	}
}

// Frames of unknown sessions are dropped; a child's mode, plan and text never become the
// parent's; a sub-agent still running when the process exits ends.
func TestACPSubagentEdges(t *testing.T) {
	s, rec, _ := openFake(t, fakeOpts{agent: "cursor", fixture: "cursor", scenario: "subagent_edges"}, protocol.AgentChatOpen{})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, "sub-agent done", func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventSubagent && ev.Subagent.ID == "call-task-2" && ev.Subagent.Status == protocol.SubagentDone
	})
	turnEnd(t, rec)
	var parent []string
	for _, ev := range rec.all() {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "stray") || strings.Contains(string(b), "nested") || strings.Contains(string(b), "call-x") {
			t.Errorf("unknown session's frame emitted: %s", b)
		}
		switch {
		case ev.Kind == protocol.EventPlan:
			t.Errorf("child plan emitted: %+v", ev)
		case ev.Kind == protocol.EventMessageDelta && ev.ParentToolCallID == "":
			parent = append(parent, ev.Text)
		case ev.Kind == protocol.EventMessageDelta && (ev.ParentToolCallID != "call-task-2" || ev.Text != "child"):
			t.Errorf("child delta = %+v", ev)
		}
	}
	if strings.Join(parent, "") != "parent text" {
		t.Errorf("parent deltas = %q", parent)
	}
	s.mu.Lock()
	approval, mode := s.approval, s.sess.Modes.CurrentModeID
	s.mu.Unlock()
	if approval != "agent" || mode != "agent" {
		t.Errorf("child's mode update changed the chat: approval=%q mode=%q", approval, mode)
	}
	if n := rec.count(protocol.EventSubagent); n != 2 {
		t.Errorf("sub-agent events = %d, want start + done", n)
	}
}

// The parent's Task call ending ends its sub-agent unless cursor says it runs on in the
// background; a re-run's new child session keeps the sub-agent going.
func TestACPSubagentParentToolCallEnds(t *testing.T) {
	rec := newRecorder()
	s := &acpSession{ad: cursorAdapter, emit: rec.emit, sessionID: "p", perms: map[string]*acpPerm{}, turn: &acpTurn{id: "t1"}}
	up := func(sid, raw string) {
		var u acpUpdate
		if err := unmarshal([]byte(raw), &u); err != nil {
			t.Fatal(err)
		}
		s.onUpdate(sid, &u)
	}
	spawn := func(child, call string) {
		up("p", `{"sessionUpdate":"subagent_spawned","subagentSessionId":"`+child+`","name":"generalPurpose","task":"line one\nline two","_meta":{"cursor":{"toolCallId":"`+call+`"}}}`)
	}
	last := func() protocol.AgentSubagent {
		evs := rec.all()
		for i := len(evs) - 1; i >= 0; i-- {
			if evs[i].Kind == protocol.EventSubagent {
				return *evs[i].Subagent
			}
		}
		return protocol.AgentSubagent{}
	}

	spawn("a", "call-a") // no Task call seen: titled by its task's first line
	if sa := last(); sa.ID != "call-a" || sa.Title != "line one" || sa.Status != protocol.SubagentRunning {
		t.Fatalf("spawn = %+v", sa)
	}
	up("p", `{"sessionUpdate":"tool_call_update","toolCallId":"call-a","status":"completed","rawOutput":{"isBackground":true}}`)
	if sa := last(); sa.Status != protocol.SubagentRunning || !sa.Background {
		t.Fatalf("background = %+v", sa)
	}
	// A re-run of the same call ("<agentId>.2") while the first session ends.
	spawn("a.2", "call-a")
	up("p", `{"sessionUpdate":"subagent_state_update","subagentSessionId":"a","state":"completed"}`)
	if sa := last(); sa.Status != protocol.SubagentRunning {
		t.Fatalf("re-run ended the sub-agent: %+v", sa)
	}
	up("p", `{"sessionUpdate":"subagent_state_update","subagentSessionId":"a.2","state":"failed"}`)
	if sa := last(); sa.Status != protocol.SubagentDone {
		t.Fatalf("failed = %+v", sa)
	}
	// Late frames of an ended child are dropped.
	n := len(rec.all())
	up("a.2", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"late"}}`)
	if len(rec.all()) != n {
		t.Errorf("late child frame emitted: %+v", rec.all()[n:])
	}

	spawn("b", "call-b")
	up("b", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}`)
	up("p", `{"sessionUpdate":"tool_call_update","toolCallId":"call-b","status":"completed","rawOutput":{"isBackground":false}}`)
	evs := rec.all()
	if len(evs) < 2 || evs[len(evs)-2].Kind != protocol.EventMessage || evs[len(evs)-2].ParentToolCallID != "call-b" {
		t.Errorf("child message not closed before done: %s", dumpEvents(evs))
	}
	if sa := last(); sa.ID != "call-b" || sa.Status != protocol.SubagentDone {
		t.Errorf("Task call end = %+v", sa)
	}
	if len(s.children) != 0 {
		t.Errorf("children left: %v", s.children)
	}
}
