package observe

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
)

// No kiro session was ever recorded (testdata/interrupt/manifest.json says why): these
// lines are written by hand from the LogEntryV1 variants and fields the kiro-cli 3.9.0
// binary names, not copied from a real session.
const kiroHandLog = `{"version":"v1","kind":"Prompt","data":{"message_id":"m1","content":[{"kind":"text","data":"List the files"}],"meta":{"timestamp":1796746000}}}
{"version":"v1","kind":"AssistantMessage","data":{"message_id":"m2","content":[{"kind":"text","data":"Listing them."},{"kind":"toolUse","data":{"toolUseId":"t1","name":"execute_bash","input":{"command":"ls"}}}]}}
{"version":"v1","kind":"ToolResults","data":{"message_id":"m3","content":[],"results":{"t1":{"content":[{"kind":"text","data":"a.go"}],"status":"success"}}}}
{"version":"v1","kind":"AssistantMessage","data":{"message_id":"m4","content":[{"kind":"text","data":"One file: a.go."}]}}
{"version":"v1","kind":"Prompt","data":{"message_id":"m5","content":[{"kind":"text","data":"Run sleep 30"}]}}
{"version":"v1","kind":"AssistantMessage","data":{"message_id":"m6","content":[{"kind":"toolUse","data":{"toolUseId":"t2","name":"execute_bash","input":{"command":"sleep 30"}}}]}}
{"version":"v1","kind":"CancelledPrompt","data":{"message_id":"m7"}}
`

func TestKiroEventsFromHandLog(t *testing.T) {
	evs := KiroEvents("k1", []byte(kiroHandLog), time.Unix(1796746100, 0))
	want := []string{
		"user_message:List the files",
		"status:working",
		"message:Listing them.",
		"tool_call:running:execute:Run: ls",
		"tool_call:completed:execute:Run: ls",
		"message:One file: a.go.",
		"turn_end:end_turn",
		"status:idle",
		"user_message:Run sleep 30",
		"status:working",
		"tool_call:running:execute:Run: sleep 30",
		"tool_call:failed:execute:Run: sleep 30",
		"turn_end:cancelled",
		"status:idle",
	}
	if got := grokSummary(evs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if evs[0].At.Unix() != 1796746000 || evs[2].At.Unix() != 1796746100 {
		t.Fatalf("times: %v %v", evs[0].At, evs[2].At)
	}
}

func TestKiroSourceDiscover(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	const id = "f2946a26-3735-4b08-8d05-c928010302d5"
	writeFile(t, filepath.Join(dir, id+".json"), `{"session_id":"`+id+`","cwd":"/work/proj","session_state":{"rts_model_state":{"model_info":{"model_id":"claude-sonnet-4.6"}}}}`, now)
	writeFile(t, filepath.Join(dir, id+".jsonl"), kiroHandLog, now)
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 5, PPID: 1, Name: "kiro-cli"}}}}
	src := &KiroSource{Dirs: func() []KiroDir { return []KiroDir{{Dir: dir}} }, Procs: procs,
		Cwd: func(int) string { return "/work/proj" }, ProcTTL: -1}
	got, err := src.Discover(context.Background(), now.Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != id || !got[0].Alive || got[0].PID != 5 || got[0].Cwd != "/work/proj" || got[0].Model != "claude-sonnet-4.6" {
		t.Fatalf("discover: %+v %v", got, err)
	}
}
