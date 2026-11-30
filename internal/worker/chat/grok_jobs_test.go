package chat

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func grokJobSession(sid string) (*acpSession, *[]protocol.AgentChatEvent) {
	var got []protocol.AgentChatEvent
	s := &acpSession{ad: grokAdapter, sessionID: sid, emit: func(ev protocol.AgentChatEvent) { got = append(got, ev) }}
	return s, &got
}

const grokStart = `{"sessionId":"s1","update":{"sessionUpdate":"task_backgrounded","tool_call_id":"call-1","task_id":"t-1","command":"sleep 9","output_file":"/h/.grok/sessions/g/s1/terminal/call-1.log","description":"Nap"}}`

// _x.ai/session/update's task_backgrounded and task_completed become job events, between
// turns too.
func TestGrokACPJobs(t *testing.T) {
	s, got := grokJobSession("s1")
	s.handle("_x.ai/session/update", nil, []byte(grokStart))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"task_completed","task_snapshot":{"task_id":"t-1","exit_code":2,"explicitly_killed":false}}}`))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"task_completed","task_snapshot":{"task_id":"t-2","exit_code":null,"explicitly_killed":true}}}`))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"task_completed","task_snapshot":{"task_id":"t-3","exit_code":0}}}`))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"turn_completed"}}`))
	if len(*got) != 4 {
		t.Fatalf("events: %+v", *got)
	}
	g := *got
	if j := g[0].Job; j.ToolCallID != "call-1" || j.TaskID != "t-1" || j.Kind != protocol.JobShell || j.Status != protocol.JobRunning ||
		!j.Background || j.Command != "sleep 9" || j.Title != "Nap" || j.OutputFile == "" {
		t.Fatalf("start: %+v", j)
	}
	if j := g[1].Job; j.Status != protocol.JobFailed || j.ExitCode == nil || *j.ExitCode != 2 {
		t.Fatalf("failed: %+v", j)
	}
	if j := g[2].Job; j.Status != protocol.JobKilled || j.TaskID != "t-2" {
		t.Fatalf("killed: %+v", j)
	}
	if j := g[3].Job; j.Status != protocol.JobDone {
		t.Fatalf("done: %+v", j)
	}
}

// A session/load replay, another session's (a sub-agent's) and a request (with an id) are
// not followed.
func TestGrokACPJobsIgnored(t *testing.T) {
	s, got := grokJobSession("s1")
	s.loading = true
	s.handle("_x.ai/session/update", nil, []byte(grokStart))
	s.loading = false
	s.children = map[string]*acpChild{"s1-sub": {}}
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1-sub","update":{"sessionUpdate":"task_backgrounded","task_id":"t-9"}}`))
	s.handle("_x.ai/session/update", []byte(`1`), []byte(grokStart))
	if len(*got) != 0 {
		t.Fatalf("events: %+v", *got)
	}
}

// subagent_spawned / subagent_finished become a sub-agent job and its end.
func TestGrokACPSubagents(t *testing.T) {
	s, got := grokJobSession("s1")
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"subagent_spawned","subagent_id":"a1","subagent_type":"explore","description":"Look around"}}`))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"subagent_finished","subagent_id":"a1","output":"ok"}}`))
	s.handle("_x.ai/session/update", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"subagent_spawned","description":"no id"}}`))
	g := *got
	if len(g) != 2 {
		t.Fatalf("events: %+v", g)
	}
	if j := g[0].Job; j.TaskID != "a1" || j.Kind != protocol.JobAgent || j.Status != protocol.JobRunning || j.Title != "Look around" || j.AgentType != "explore" {
		t.Fatalf("start: %+v", j)
	}
	if j := g[1].Job; j.TaskID != "a1" || j.Status != protocol.JobDone {
		t.Fatalf("end: %+v", j)
	}
}

// grok 2.0 renamed _x.ai/session/update to _x.ai/session_notification. These are its real
// frames for one sub-agent (grok 2.0.5, ids changed).
func TestGrokACPSessionNotification(t *testing.T) {
	s, got := grokJobSession("s1")
	s.handle("_x.ai/session_notification", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"subagent_spawned","subagent_id":"c1","parent_session_id":"s1","parent_prompt_id":"p1","child_session_id":"c1","subagent_type":"general-purpose","description":"Read a.txt and b.txt","effective_context_source":"new","model":"grok-4.7-high","agentAddress":"c1"},"_meta":{"x.ai/subagentModelName":"Grok 4.7 High","x.ai/childQueueActions":true}}`))
	s.handle("_x.ai/session_notification", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"subagent_finished","subagent_id":"c1","child_session_id":"c1","status":"completed","tool_calls":2,"turns":1,"duration_ms":4701,"tokens_used":0,"output":"alpha\nbeta","will_wake":false}}`))
	s.handle("_x.ai/session_notification", nil, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"turn_completed"}}`))
	g := *got
	if len(g) != 2 {
		t.Fatalf("events: %+v", g)
	}
	if j := g[0].Job; j.TaskID != "c1" || j.Kind != protocol.JobAgent || j.Status != protocol.JobRunning || j.Title != "Read a.txt and b.txt" || j.AgentType != "general-purpose" {
		t.Fatalf("start: %+v", j)
	}
	if j := g[1].Job; j.TaskID != "c1" || j.Status != protocol.JobDone {
		t.Fatalf("end: %+v", j)
	}
}
