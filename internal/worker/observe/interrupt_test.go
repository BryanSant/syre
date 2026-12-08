package observe

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// testdata/interrupt holds a real recording of a user interrupting each agent CLI
// Syre observes (Ctrl-C or Esc, mid-reply and mid-tool), trimmed and anonymized.
// manifest.json lists them; the daemon's own test (observed_interrupt_test.go) checks
// that every agent it observes has an entry, so a new agent comes with its recording.

// interruptStore is the on-disk format a recording is in: it says how to read it.
type interruptStore string

const (
	storeClaude      interruptStore = "claude"       // a transcript (projects/<cwd>/<id>.jsonl)
	storeCodex       interruptStore = "codex"        // a rollout
	storeGrokUpdates interruptStore = "grok-updates" // grok 1.0's updates.jsonl
	storeGrokHost    interruptStore = "grok-host"    // grok 2.0's session store: its messages
	storeCopilot     interruptStore = "copilot"      // events.jsonl
	storeAgy         interruptStore = "agy"          // the steps and the summary row
	storeMuse        interruptStore = "muse"         // session.jsonl
	storePi          interruptStore = "pi"           // a session file
	storeOpencode    interruptStore = "opencode"     // the session's rows of opencode.db
)

// interruptRecording is one manifest entry.
type interruptRecording struct {
	Agent    string         `json:"agent"`
	Store    interruptStore `json:"store"`
	File     string         `json:"file"`
	Recorded string         `json:"recorded"`
	Cases    string         `json:"cases"`
	// Cancels is how many turns the records end as cancelled.
	Cancels int `json:"cancels"`
	// StatusFile is the status claude's sessions/<pid>.json held after the interrupt.
	StatusFile string `json:"statusFile"`
	// OpenTools says why a tool call stays open after the interrupt ("": none may).
	OpenTools string `json:"openTools"`
	// Missing says why there is no recording yet (File is then empty).
	Missing string `json:"missing"`
}

func readInterruptManifest(t *testing.T) []interruptRecording {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "interrupt", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recs []interruptRecording
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	return recs
}

// Every recorded interrupt reads as the end of its turn: the records end the turns they
// cancelled, no tool call stays open, and the session's status (the one the agent
// publishes, else the records') ends idle.
func TestRecordedInterruptsEndTheTurn(t *testing.T) {
	for _, rec := range readInterruptManifest(t) {
		t.Run(rec.Agent+"/"+rec.File, func(t *testing.T) {
			if rec.Missing != "" {
				t.Skipf("no %s recording yet: %s", rec.Agent, rec.Missing)
			}
			evs, published := readInterruptRecording(t, rec)
			cancels, end := 0, protocol.StopReason("")
			var status protocol.ChatStatus
			open := map[string]protocol.ToolCallStatus{}
			for _, ev := range evs {
				switch ev.Kind {
				case protocol.EventTurnEnd:
					end = ev.StopReason
					if ev.StopReason == protocol.StopCancelled {
						cancels++
					}
				case protocol.EventStatus:
					status = ev.Status
				case protocol.EventToolCall:
					open[ev.ToolCall.ID] = ev.ToolCall.Status
				case protocol.EventSessionReady, protocol.EventUserMessage, protocol.EventMessage,
					protocol.EventMessageDelta, protocol.EventThoughtDelta, protocol.EventPlan,
					protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
					protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventTitle,
					protocol.EventError, protocol.EventNotice, protocol.EventSteerHeard,
					protocol.EventSyreNote, protocol.EventMachineSwitched:
				}
			}
			if cancels != rec.Cancels {
				t.Errorf("cancelled turn ends = %d, want %d (%s)", cancels, rec.Cancels, rec.Cases)
			}
			if rec.Cancels > 0 && end != protocol.StopCancelled && published == "" {
				t.Errorf("the records' last turn end is %q, want cancelled", end)
			}
			for id, st := range open {
				if st == protocol.ToolCompleted || st == protocol.ToolFailed {
					delete(open, id)
				}
			}
			switch {
			case rec.OpenTools == "" && len(open) > 0:
				t.Errorf("tool calls still open after the interrupt: %v", open)
			case rec.OpenTools != "" && len(open) == 0:
				t.Errorf("no tool call stays open: drop openTools (%q)", rec.OpenTools)
			}
			if published != "" {
				status = published
			}
			if status != protocol.ChatStatusIdle {
				t.Errorf("status after the interrupt = %q (published %q), want idle", status, published)
			}
		})
	}
}

// readInterruptRecording reads a recording the way its agent's source does: its events,
// and the status the agent published with it ("" none).
func readInterruptRecording(t *testing.T, rec interruptRecording) ([]protocol.AgentChatEvent, protocol.ChatStatus) {
	t.Helper()
	path := filepath.Join("testdata", "interrupt", rec.File)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	switch rec.Store {
	case storeClaude:
		var published protocol.ChatStatus
		if rec.StatusFile != "" {
			published = claudeLiveStatus(rec.StatusFile)
		}
		return ClaudeEvents("s", raw), published
	case storeCodex:
		return CodexEvents("s", raw), ""
	case storeGrokUpdates:
		return GrokEvents("s", raw), ""
	case storeCopilot:
		return CopilotEvents("s", raw), ""
	case storeMuse:
		return MuseEvents("s", raw), ""
	case storePi:
		return PiEvents("s", raw), ""
	case storeOpencode:
		return readOpencodeRecording(t, raw)
	case storeGrokHost:
		return readGrokHostRecording(t, raw)
	case storeAgy:
		return readAgyRecording(t, raw)
	}
	t.Fatalf("store %q: no reader", rec.Store)
	return nil, ""
}

// readGrokHostRecording writes the recorded messages as a grok 2.0 session a running
// grok holds and reads it through GrokSource: while grok-started-run is there the session
// is working, and once grok deleted it (as it did on the Ctrl-C) idle.
func readGrokHostRecording(t *testing.T, raw []byte) ([]protocol.AgentChatEvent, protocol.ChatStatus) {
	t.Helper()
	var fix struct {
		Messages []any `json:"messages"`
	}
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	const id = "2b6c7a10-5f0e-4c3e-9d8a-1f2e3d4c5b6a"
	dir := grokHostSession(t, home, id, "Spell numbers one through two thousand", "/work/proj", fix.Messages...)
	lease := filepath.Join(home, "agent-host", "session-leases", id+".lock")
	if err := os.MkdirAll(filepath.Dir(lease), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lease, []byte("9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "grok"}}}}
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: procs,
		OpenFiles: func(int) []string { return []string{lease} }, ListEvery: time.Hour, ProcTTL: -1}
	discover := func() Session {
		t.Helper()
		got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
		if err != nil || len(got) != 1 || !got[0].Alive {
			t.Fatalf("discover: %+v %v", got, err)
		}
		return got[0]
	}
	run := filepath.Join(dir, grokHostRunFile)
	if err := os.WriteFile(run, []byte("cb958a2b-0072-497a-91db-252c76c669fd"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := discover(); s.Status != protocol.ChatStatusWorking {
		t.Fatalf("status with a run in progress = %q, want working", s.Status)
	}
	if err := os.Remove(run); err != nil {
		t.Fatal(err)
	}
	s := discover()
	evs, _, err := src.Read(context.Background(), s, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs, s.Status
}

// agyRecordedStep is one recorded step: its type and status, and the text its payload is
// rebuilt from.
type agyRecordedStep struct {
	Type   int    `json:"type"`
	Status int    `json:"status"`
	Prompt string `json:"prompt"`
	Text   string `json:"text"`
	Call   *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Args string `json:"args"`
	} `json:"call"`
	Result string `json:"result"`
	// Async: agy flagged the command as running on in the background (field 148).
	Async bool `json:"async"`
}

// readAgyRecording writes the recorded steps and summary row as an agy conversation a
// running agy holds, and reads it through AgySource.
func readAgyRecording(t *testing.T, raw []byte) ([]protocol.AgentChatEvent, protocol.ChatStatus) {
	t.Helper()
	var fix struct {
		Steps   []agyRecordedStep `json:"steps"`
		Summary struct {
			Status    string `json:"status"`
			StepCount int    `json:"step_count"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const id = "7c0fae82-0000-4000-8000-000000000001"
	f := newAgyFixture(t, dir, id, t.TempDir())
	const sec = 1796686600
	for i, st := range fix.Steps {
		var payload []byte
		switch st.Type {
		case 14:
			payload = agyUserStep(sec+i, st.Prompt)
		case 15:
			var calls [][]byte
			if st.Call != nil {
				calls = append(calls, agyCall(st.Call.ID, st.Call.Name, st.Call.Args))
			}
			payload = agyModelStep(sec+i, st.Text, calls...)
		case 132:
			payload = agyToolStep(sec+i, agyCall(st.Call.ID, st.Call.Name, st.Call.Args), st.Result)
			if st.Async {
				payload = append(payload, pb(148, pb(1, 1))...)
			}
		default:
			payload = pb(1, st.Type)
		}
		f.step(i, st.Type, st.Status, payload, nil)
	}
	sums := newAgySummaries(t, dir, agySummariesDDL)
	execAgySummaries(t, sums, fmt.Sprintf(`INSERT INTO conversation_summaries(conversation_id, title, step_count, status) VALUES ('%s', 'Numbers One To Two Thousand', %d, '%s')`,
		id, fix.Summary.StepCount, fix.Summary.Status))
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, LockProbe: func(string) agyLock { return agyLockHeld }}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	var evs []protocol.AgentChatEvent
	for offset := int64(0); ; {
		more, next, err := src.Read(context.Background(), got[0], offset)
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, more...)
		if next == offset {
			break
		}
		offset = next
	}
	return evs, got[0].Status
}
