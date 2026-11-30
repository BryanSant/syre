package observe

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func plansOf(evs []protocol.AgentChatEvent) [][]protocol.AgentPlanItem {
	var out [][]protocol.AgentPlanItem
	for _, e := range evs {
		if e.Kind == protocol.EventPlan {
			out = append(out, e.Plan)
		}
	}
	return out
}

func planText(p []protocol.AgentPlanItem) string {
	var s []string
	for _, i := range p {
		s = append(s, i.Status+":"+i.Text)
	}
	return strings.Join(s, "|")
}

func TestAgyUpdateStepsIsAPlan(t *testing.T) {
	args := `{"steps":[{"status":"done","title":"Read the code"},{"status":"in_progress","title":"Fix it"},{"status":"pending","title":"Test"}],"toolSummary":"Plan"}`
	call := agyCall("c1", "update_steps", args)
	steps := []agyStep{
		{Idx: 1, Type: 132, Status: agyDone, Payload: agyToolStep(10, call, "OK")},
	}
	evs, _ := AgyEvents("s1", steps, 1)
	plans := plansOf(evs)
	if len(plans) != 1 || planText(plans[0]) != "completed:Read the code|in_progress:Fix it|pending:Test" {
		t.Fatalf("plans = %v", plans)
	}
	if tc := lastToolCall(evs, "c1"); tc == nil || tc.Status != "completed" {
		t.Fatalf("tool card = %+v", tc)
	}
}

func TestCodexUpdatePlanIsAPlan(t *testing.T) {
	lines := `{"timestamp":"2026-11-30T00:00:00Z","type":"response_item","payload":{"type":"function_call","name":"update_plan","call_id":"c1","arguments":"{\"explanation\":\"go\",\"plan\":[{\"step\":\"Inspect\",\"status\":\"completed\"},{\"step\":\"Edit\",\"status\":\"in_progress\"},{\"step\":\"Verify\",\"status\":\"pending\"}]}"}}` + "\n" +
		`{"timestamp":"2026-11-30T00:00:01Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Plan updated"}}` + "\n"
	evs := CodexEvents("s1", []byte(lines))
	plans := plansOf(evs)
	if len(plans) != 1 || planText(plans[0]) != "completed:Inspect|in_progress:Edit|pending:Verify" {
		t.Fatalf("plans = %v", plans)
	}
}

func copilotSQL(id, query string, ok bool) string {
	args, _ := json.Marshal(map[string]string{"query": query})
	return fmt.Sprintf(`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:00Z","data":{"toolCallId":%q,"toolName":"sql","arguments":%s}}`+"\n"+
		`{"type":"tool.execution_complete","timestamp":"2026-11-30T00:00:01Z","data":{"toolCallId":%q,"success":%t,"result":{"content":"ok"}}}`+"\n", id, args, id, ok)
}

func TestCopilotTodosArePlans(t *testing.T) {
	first := copilotSQL("c1", "INSERT INTO todos (id, title, description, status) VALUES ('a', 'Create file', 'it''s long', 'pending'), ('b', 'Check it', 'x', 'pending');", true) +
		copilotSQL("c2", "SELECT * FROM todos", true) +
		copilotSQL("c3", "UPDATE todos SET status = 'done' WHERE id = 'zzz'", false)
	second := copilotSQL("c4", "UPDATE todos SET status = 'in_progress' WHERE id = 'a'; UPDATE todos SET status = 'done' WHERE id IN ('a')", true) +
		copilotSQL("c5", "UPDATE todos SET status = 'done' WHERE status = 'pending'", true) +
		copilotSQL("c6", "DELETE FROM todos WHERE id = 'b'", true)

	// The list survives from one chunk of the file to the next.
	td := &copilotTodos{}
	plans := plansOf(copilotEvents("s1", []byte(first), td))
	if len(plans) != 1 || planText(plans[0]) != "pending:Create file|pending:Check it" {
		t.Fatalf("first plans = %v", plans)
	}
	plans = plansOf(copilotEvents("s1", []byte(second), td))
	var got []string
	for _, p := range plans {
		got = append(got, planText(p))
	}
	want := []string{
		"completed:Create file|pending:Check it",
		"completed:Create file|completed:Check it",
		"completed:Create file",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("second plans = %q", got)
	}
}

func TestCopilotTodosIgnoreOtherSQL(t *testing.T) {
	evs := CopilotEvents("s1", []byte(copilotSQL("c1", "SELECT 1", true)+copilotSQL("c2", "INSERT INTO notes (a) VALUES ('x')", true)))
	if plans := plansOf(evs); len(plans) != 0 {
		t.Fatalf("plans = %v", plans)
	}
}
