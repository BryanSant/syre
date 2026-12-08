package observe

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const (
	agyTestConv  = "5e55a1d0-0000-4000-8000-000000000001"
	agyTestChild = "c41d0000-0000-4000-8000-000000000002"
)

// pbJSON encodes testdata's protobuf-as-JSON: object keys are field numbers, arrays
// repeat a field, strings and numbers are leaves.
func pbJSON(v map[string]any) []byte {
	keys := make([]int, 0, len(v))
	for k := range v {
		n, _ := strconv.Atoi(k)
		keys = append(keys, n)
	}
	slices.Sort(keys)
	var kv []any
	var leaf func(n int, x any)
	leaf = func(n int, x any) {
		switch x := x.(type) {
		case float64:
			kv = append(kv, n, int(x))
		case string:
			kv = append(kv, n, x)
		case map[string]any:
			kv = append(kv, n, pbJSON(x))
		case []any:
			for _, e := range x {
				leaf(n, e)
			}
		}
	}
	for _, n := range keys {
		leaf(n, v[strconv.Itoa(n)])
	}
	return pb(kv...)
}

// loadAgyJobSteps writes testdata/agy-jobs.json into f, with brain as the brain dir.
func loadAgyJobSteps(t *testing.T, f *agyFixture, brain string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "agy-jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	uri := filepath.ToSlash(brain)
	if runtime.GOOS == "windows" {
		uri = "/" + uri
	}
	r := strings.NewReplacer("$CONV", agyTestConv, "$CHILD", agyTestChild, "$BRAIN", uri)
	var fx struct {
		Steps []struct {
			Idx     int            `json:"idx"`
			Type    int            `json:"type"`
			Status  int            `json:"status"`
			Payload map[string]any `json:"payload"`
		} `json:"steps"`
	}
	if err := json.Unmarshal([]byte(r.Replace(string(b))), &fx); err != nil {
		t.Fatal(err)
	}
	for _, s := range fx.Steps {
		f.step(s.Idx, s.Type, s.Status, pbJSON(s.Payload), nil)
	}
}

func agyJobLine(j *protocol.AgentJob) string {
	s := fmt.Sprintf("%s %s %s %s", j.ToolCallID, j.TaskID, j.Kind, j.Status)
	if j.ExitCode != nil {
		s += fmt.Sprintf(" exit=%d", *j.ExitCode)
	}
	return strings.Join(strings.Fields(s), " ")
}

func TestAgyEventsJobs(t *testing.T) {
	dir := t.TempDir()
	brain := filepath.Join(dir, "brain")
	f := newAgyFixture(t, dir, agyTestConv, "")
	loadAgyJobSteps(t, f, brain)
	src := &AgySource{}
	s := Session{Agent: "agy", ID: agyTestConv, Path: f.path}
	evs, next, err := src.Read(context.Background(), s, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The async commands still run, but don't hold back the steps after them.
	if next != 19 {
		t.Fatalf("next %d: the steps after an async command must be read", next)
	}
	var jobs []string
	calls := map[string]*protocol.AgentToolCall{}
	var start *protocol.AgentJob
	var agent *protocol.AgentJob
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventJob:
			jobs = append(jobs, agyJobLine(ev.Job))
			if ev.Job.TaskID == "task-2" && ev.Job.Kind != "" {
				start = ev.Job
			}
			if ev.Job.Kind == protocol.JobAgent {
				agent = ev.Job
			}
		case protocol.EventToolCall:
			calls[ev.ToolCall.ID] = ev.ToolCall
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
			protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	want := []string{
		"call_1 task-2 shell running",
		"call_1 task-2 done exit=0",
		"call_7 task-7 shell running",
		"call_8 task-8 shell running",
		"task-7 killed", // manage_task kill
		"call_7 task-7 killed",
		"call_8 task-8 failed exit=2",
		"call_15 " + agyTestChild + " agent running",
		agyTestChild + " done",
	}
	if strings.Join(jobs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("jobs:\n%s\nwant:\n%s", strings.Join(jobs, "\n"), strings.Join(want, "\n"))
	}
	log := filepath.Join(brain, agyTestConv, ".system_generated", "tasks", "task-2.log")
	if start.Command != "sleep 12; echo ok" || start.Title != "Sleep and echo" || !start.Background || start.OutputFile != log {
		t.Fatalf("shell start: %+v (want output %s)", start, log)
	}
	if !JobOutputOK("agy", start.OutputFile, start.TaskID) || JobOutputOK("agy", start.OutputFile, "task-7") ||
		JobOutputOK("agy", filepath.Join(brain, "x", "task-2.log"), "task-2") || JobOutputOK("claude", start.OutputFile, "task-2") {
		t.Fatal("agy's output rule")
	}
	if agent.AgentType != "research" || agent.Title != "Code Reviewer" || !agent.Background {
		t.Fatalf("agent start: %+v", agent)
	}
	// An async command's card ends with its task.
	if c := calls["call_1"]; c.Status != "completed" || c.ExitCode == nil || *c.ExitCode != 0 || !strings.HasPrefix(c.Output, "Command exited with code 0.") || c.Title != "Run: sleep 12; echo ok" {
		t.Fatalf("call_1: %+v", c)
	}
	if c := calls["call_7"]; c.Status != "failed" || c.ExitCode != nil {
		t.Fatalf("call_7: %+v", c)
	}
	if c := calls["call_8"]; c.Status != "failed" || c.ExitCode == nil || *c.ExitCode != 2 || !strings.Contains(c.Output, "build failed") {
		t.Fatalf("call_8: %+v", c)
	}
	if !slices.ContainsFunc(evs, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventMessage && ev.Text == "Waiting for the command to finish..."
	}) {
		t.Fatal("the message after the async command is missing")
	}
}

func TestAgyTaskID(t *testing.T) {
	for in, want := range map[string]string{
		"conv/task-3":       "task-3",
		"other/task-3":      "",
		"conv/task-3/x":     "",
		"conv/agent-1":      "",
		"conv":              "",
		"conv/conv/task-3":  "",
		"conv/task-1234567": "task-1234567",
	} {
		if got := agyTaskID("conv", in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestAgyDiscoverLeavesOutSubagents(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	parent := newAgyFixture(t, dir, agyTestConv, work)
	parent.step(0, 14, agyDone, agyUserStep(10, "hi"), nil)
	child := newAgyFixture(t, dir, agyTestChild, work)
	// A sub-agent's blob names its parent (5) and the root conversation (6).
	uri := "file://" + filepath.ToSlash(work)
	if runtime.GOOS == "windows" {
		uri = "file:///" + filepath.ToSlash(work)
	}
	if _, err := child.db.Exec("UPDATE trajectory_metadata_blob SET data = ?", pb(1, pb(1, uri), 5, agyTestConv, 6, agyTestConv, 7, uri)); err != nil {
		t.Fatal(err)
	}
	child.step(0, 101, agyDone, pb(1, 101, 114, pb(3, "agent_message", 4, pb(2, agyTestChild, 3, agyTestConv, 4, "Review the code."))), nil)
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != agyTestConv {
		t.Fatalf("discover: %+v, %v (want only the parent)", got, err)
	}
}
