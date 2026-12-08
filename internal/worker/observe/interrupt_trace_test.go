package observe

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// readKiroRecording writes the recorded session.json and messages as a kiro session a
// running kiro-cli holds (its lease names the agent server under kiro-cli's TUI) and
// reads it through KiroSource: working while session.json says in_progress, then the
// status it recorded after the interrupts.
func readKiroRecording(t *testing.T, raw []byte) ([]protocol.AgentChatEvent, protocol.ChatStatus) {
	t.Helper()
	var fix struct {
		Session  map[string]any   `json:"session"`
		Messages []jsontext.Value `json:"messages"`
	}
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	id, _ := fix.Session["id"].(string)
	dir := filepath.Join(home, "sessions", "93bc8e889e017115", id)
	writeFile(t, filepath.Join(dir, kiroMessagesFile), string(kiroLog(t, fix.Messages)), time.Now())
	writeSession := func(status any) {
		t.Helper()
		s := maps.Clone(fix.Session)
		s["status"] = status
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, kiroSessionFile), string(b), time.Now())
	}
	writeFile(t, filepath.Join(home, "session-leases", id+".lease"), `{"v":1,"pid":9,"parentPid":8,"clientName":"kiro-cli"}`, time.Now())
	src := &KiroSource{Dirs: func() []KiroDir { return []KiroDir{{Dir: home}} }, Procs: kiroTree(),
		Cwd: func(int) string { return "/work/proj" }, ProcTTL: -1}
	discover := func() Session {
		t.Helper()
		got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
		if err != nil || len(got) != 1 || !got[0].Alive || got[0].PID != 7 || got[0].Cwd != "/work/proj" || got[0].Store != StoreKiro {
			t.Fatalf("discover: %+v %v", got, err)
		}
		return got[0]
	}
	writeSession("in_progress")
	if s := discover(); s.Status != protocol.ChatStatusWorking {
		t.Fatalf("status with a turn in progress = %q, want working", s.Status)
	}
	writeSession(fix.Session["status"])
	s := discover()
	evs, _, err := src.Read(context.Background(), s, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs, s.Status
}

// kiroTree is kiro-cli 3.9's process tree: kiro-cli, its bun TUI, the node agent server
// the session's lease names.
func kiroTree() *argvProcs {
	return &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{
		{PID: 7, PPID: 1, Name: "kiro-cli"}, {PID: 8, PPID: 7, Name: "bun"}, {PID: 9, PPID: 8, Name: "node"}}}}
}

// Each store's InterruptTrace is what its recordings show: a store whose interrupts are
// all recorded ended every interrupted turn in its records (so the daemon keeps an open
// turn working until its end is written, however long the model thinks), and one marked
// unrecorded has a recording where an interrupt wrote nothing. Every store has a
// recording: a new store comes with one, and with the decision.
func TestInterruptTraceMatchesTheRecordings(t *testing.T) {
	recorded := map[Store]bool{}
	unrecorded := map[Store]bool{}
	for _, rec := range readInterruptManifest(t) {
		if rec.Missing != "" {
			continue
		}
		if rec.Interrupts == 0 {
			t.Errorf("%s: say how many times the user interrupted (interrupts)", rec.File)
		}
		recorded[rec.Store] = true
		if rec.Cancels < rec.Interrupts {
			unrecorded[rec.Store] = true
		}
	}
	for _, s := range Stores {
		if !recorded[s] {
			t.Errorf("store %q has no interrupt recording", s)
			continue
		}
		switch s.Interrupts() {
		case InterruptsRecorded:
			if unrecorded[s] {
				t.Errorf("store %q: a recording has an interrupt that wrote nothing, yet it is InterruptsRecorded", s)
			}
		case InterruptsUnrecorded:
			if !unrecorded[s] {
				t.Errorf("store %q: every recorded interrupt ended its turn: it is InterruptsRecorded", s)
			}
		}
	}
}

// A kiro session is alive only while its lease's process runs under a kiro-cli: a lease a
// crash left behind marks nothing alive, and a session whose kiro-cli exited (the lease
// deleted) is done.
func TestKiroLeaseLiveness(t *testing.T) {
	home := t.TempDir()
	const id = "sess_9b5e755e-1552-4f0f-b4a5-a1f12a9e0127"
	dir := filepath.Join(home, "sessions", "93bc8e889e017115", id)
	now := time.Now()
	writeFile(t, filepath.Join(dir, kiroSessionFile), `{"id":"`+id+`","title":"Respond To Ping Request","workspacePaths":["/work/proj"],"modelId":"auto","status":"idle"}`, now)
	writeFile(t, filepath.Join(dir, kiroMessagesFile), `{"id":"u1","timestamp":"2026-12-08T17:02:19.273Z","payload":{"type":"user","content":"Reply with just the word pong."}}`+"\n", now)
	lease := filepath.Join(home, "session-leases", id+".lease")
	writeFile(t, lease, `{"v":1,"pid":4242,"parentPid":8}`, now)
	src := &KiroSource{Dirs: func() []KiroDir { return []KiroDir{{Dir: home}} }, Procs: kiroTree(), ProcTTL: -1}
	got, err := src.Discover(context.Background(), now.Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].Alive || got[0].Title != "Respond To Ping Request" || got[0].Model != "auto" {
		t.Fatalf("stale lease: %+v %v", got, err)
	}
	writeFile(t, lease, `{"v":1,"pid":9,"parentPid":8}`, now)
	if got, _ = src.Discover(context.Background(), now.Add(-time.Hour)); len(got) != 1 || !got[0].Alive || got[0].Status != protocol.ChatStatusIdle {
		t.Fatalf("held: %+v", got)
	}
	writeFile(t, lease, ``, now)
	if got, _ = src.Discover(context.Background(), now.Add(-time.Hour)); len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("exited: %+v", got)
	}
}
