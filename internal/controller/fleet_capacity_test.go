package controller

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestFleetCapacityAggregationAndBottlenecks(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	now := time.Now().UTC()

	// Connect two heterogeneous online workers: 32G desktop + 8G laptop, plus one offline host.
	desktopFacts := protocol.MachineFacts{RAMTotalMB: 32768, CPUCores: 24, SurvivalReserveMB: 2048}
	laptopFacts := protocol.MachineFacts{RAMTotalMB: 8192, CPUCores: 4, SurvivalReserveMB: 1024}
	info1 := testWorkerInfo("w-desktop", "daybreak")
	info1.Facts = &desktopFacts
	info2 := testWorkerInfo("w-laptop", "macbook")
	info2.Facts = &laptopFacts
	fw1 := cs.connectWorker(t, info1, nil, "w-desktop")
	fw2 := cs.connectWorker(t, info2, nil, "w-laptop")
	// The machines report their vitals in heartbeats, as syred does: the hub folds
	// them into headroom and load. The hub stores a heartbeat's metrics before its load,
	// whose cause names the bottleneck, so wait for both.
	vitals := func(fw *fakeWorker, id string, m protocol.WorkerMetrics) {
		t.Helper()
		sent := time.Now()
		fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{ActiveTaskIDs: []string{}, Metrics: &m, At: time.Now().UTC()})
		waitFor(t, 3*time.Second, id+" vitals", func() bool {
			got, load := cs.h.WorkerMetrics(id), cs.h.workerLoad(id)
			return got != nil && got.MemUsedMB == m.MemUsedMB && load != nil && !load.UpdatedAt.Before(sent)
		})
	}

	// Offline host shouldn't add to online compute pool.
	if err := cs.st.UpsertWorker(t.Context(), store.Worker{
		ID: "w-off", Name: "offline-box", OS: "linux", Arch: "amd64", Status: "offline", LastSeenAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	vitals(fw1, "w-desktop", protocol.WorkerMetrics{
		MemTotalMB: 32768,
		MemUsedMB:  12000,
		CPUPercent: 15,
	})
	vitals(fw2, "w-laptop", protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 3000, CPUPercent: 20})

	// Report external sessions on w-desktop:
	// - ext-working: actively running -> counts as 1 active
	// - ext-idle: sitting idle at prompt -> counts as 0 active
	// - ext-sub: own turn idle, but has a live sub-agent -> counts as 1 active
	fw1.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "ext-working", Agent: "claude", Cwd: "/work", Status: protocol.ChatStatusWorking, Source: protocol.ObservedSourceTranscript,
	})
	fw1.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "ext-idle", Agent: "agy", Cwd: "/work", Status: protocol.ChatStatusIdle, Source: protocol.ObservedSourceTranscript,
	})
	fw1.send(protocol.MsgExternalSession, protocol.ExternalSessionPayload{
		ExternalID: "ext-sub", Agent: "agy", Cwd: "/work", Status: protocol.ChatStatusIdle, Source: protocol.ObservedSourceTranscript,
	})
	waitFor(t, 3*time.Second, "external tasks stored", func() bool {
		_, err1 := cs.st.GetExternalTask(t.Context(), "w-desktop", "ext-working")
		_, err2 := cs.st.GetExternalTask(t.Context(), "w-desktop", "ext-idle")
		_, err3 := cs.st.GetExternalTask(t.Context(), "w-desktop", "ext-sub")
		return err1 == nil && err2 == nil && err3 == nil
	})
	subTask, err := cs.st.GetExternalTask(t.Context(), "w-desktop", "ext-sub")
	if err != nil {
		t.Fatal(err)
	}
	fw1.send(protocol.MsgExternalSessionNodes, protocol.ExternalSessionNodes{
		ExternalID: "ext-sub",
		Nodes:      []protocol.ActivityNode{{ID: "sub-1", Kind: protocol.NodeSubagent, State: protocol.NodeWorking, Title: "E2E Fixer"}},
	})
	waitFor(t, 3*time.Second, "ext-sub nodes stored", func() bool {
		a, ok := cs.h.sessionActivity("task:" + subTask.ID)
		return ok && a.HasActiveAgents()
	})

	// Call GET /api/fleet/capacity.
	code, raw := cs.api(t, http.MethodGet, "/api/fleet/capacity", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/fleet/capacity = %d: %s", code, raw)
	}
	var fc fleetapi.FleetCapacity
	if err := json.Unmarshal(raw, &fc, protocol.JSONOptions); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if fc.ActiveSessions != 2 {
		t.Fatalf("active_sessions = %d, want 2 (1 running external + 1 waiting on sub-agents)", fc.ActiveSessions)
	}
	var desktopActive int
	for _, n := range fc.Nodes {
		if n.WorkerID == "w-desktop" {
			desktopActive = n.Active
		}
	}
	if desktopActive != 2 {
		t.Fatalf("desktop node active = %d, want 2", desktopActive)
	}
	if fc.RAMTotalMB != 32768+8192 || fc.CPUTotalCores != 28 {
		t.Fatalf("aggregate pool mismatch: ram=%d cpu=%d", fc.RAMTotalMB, fc.CPUTotalCores)
	}
	if fc.MachineStates["offline"] != 1 || fc.MachineStates[fleetapi.AdmissionAccepting] != 2 {
		t.Fatalf("machine states = %+v", fc.MachineStates)
	}
	if !fc.Accepting || fc.Load == nil || fc.Load.Level != capacity.LoadLight {
		t.Fatalf("expected accepting fleet with light load, got accepting=%v load=%+v", fc.Accepting, fc.Load)
	}
	if fc.Bottleneck != fleetapi.BottleneckNone {
		t.Fatalf("expected bottleneck none, got %s (%s)", fc.Bottleneck, fc.BottleneckSummary)
	}
	if len(fc.Nodes) != 3 {
		t.Fatalf("expected 3 node summaries, got %d", len(fc.Nodes))
	}

	// Exhaust both hosts' RAM -> fleet is no longer accepting, bottleneck flips to ram,
	// and fleet load floors to heavy.
	vitals(fw1, "w-desktop", protocol.WorkerMetrics{MemTotalMB: 32768, MemUsedMB: 31000, CPUPercent: 15})
	vitals(fw2, "w-laptop", protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 7800, CPUPercent: 20})

	code, raw = cs.api(t, http.MethodGet, "/api/fleet/capacity", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/fleet/capacity (ram tight) = %d: %s", code, raw)
	}
	fc = fleetapi.FleetCapacity{}
	_ = json.Unmarshal(raw, &fc, protocol.JSONOptions)
	if fc.Accepting || fc.Bottleneck != fleetapi.BottleneckRAM || fc.Load == nil || fc.Load.Level != capacity.LoadHeavy {
		t.Fatalf("expected accepting=false bottleneck=ram load=heavy, got accepting=%v bottleneck=%s (%s) load=%+v",
			fc.Accepting, fc.Bottleneck, fc.BottleneckSummary, fc.Load)
	}
}

// An Orchestrator chat is the control plane: a machine's policy never refuses it, and it
// never counts as one of the machine's active sessions. A chat a person opened is still
// refused there.
func TestOrchestratorChatPassesMachinePolicyAndHoldsNoSession(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	if err := cs.st.SetWorkerPolicy(t.Context(), "w1", `{"role":"serving","max_sessions":1}`); err != nil {
		t.Fatal(err)
	}

	user := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: user.ID, Content: "hi"})
	if ev := expectChatEvent(t, b, protocol.EventError); ev.Error == nil || !strings.Contains(ev.Error.Message, "box:") {
		t.Fatalf("a person's chat on a serving machine: %+v", ev.Error)
	}
	if got := w.drain(protocol.MsgAgentChatOpen, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("agent.chat.open sent for a chat the machine's policy refuses")
	}

	orch := cs.createChat(t, map[string]any{"worker_id": "w1", "agent": "claude", "fleet_tools": true})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: orch.ID, Content: "status check"})
	if open := decodeOpen(t, w); open.ChatID != orch.ID || !open.FleetTools {
		t.Fatalf("orchestrator open: %+v", open)
	}
	waitFor(t, 3*time.Second, "orchestrator working", func() bool {
		return mustSession(t, cs.st, orch.ID).Status == protocol.ChatStatusWorking
	})
	if n := cs.h.slotUse(t.Context())["w1"]; n != 0 {
		t.Fatalf("the orchestrator chat holds %d of the machine's sessions, want 0", n)
	}
}

// With one online machine, the fleet's load is that machine's load.
func TestSingleMachineFleetLoadIsTheMachineLoad(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	facts := protocol.MachineFacts{RAMTotalMB: 32768, CPUCores: 24, SurvivalReserveMB: 2048}
	info := testWorkerInfo("w1", "daybreak")
	info.Facts = &facts
	fw := cs.connectWorker(t, info, nil, "w1")
	fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{
		ActiveTaskIDs: []string{},
		Metrics:       &protocol.WorkerMetrics{MemTotalMB: 32768, MemUsedMB: 14000, CPUPercent: 32},
		At:            time.Now().UTC(),
	})
	waitFor(t, 3*time.Second, "w1 load", func() bool { return cs.h.workerLoad("w1") != nil })
	fs, err := cs.srv.service.FleetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if fs.Capacity == nil || fs.Capacity.Load == nil || len(fs.Workers) != 1 || fs.Workers[0].Load == nil {
		t.Fatalf("expected fleet and worker load: %+v", fs.Capacity)
	}
	wl, fl := fs.Workers[0].Load, fs.Capacity.Load
	if fl.Score != wl.Score || fl.Level != wl.Level || fl.Cause != wl.Cause {
		t.Fatalf("single-machine fleet load %+v != worker load %+v", fl, wl)
	}
}

// fleetLoadVector is one case of the fleet load vectors the hub (fleetLoad) and the web
// app (fleetLoad in web/src/core/state/fleet-load.ts) both check.
type fleetLoadVector struct {
	Name     string `json:"name"`
	Blocked  bool   `json:"blocked"`
	Machines []struct {
		Score  *float64           `json:"score"`
		Cause  capacity.LoadCause `json:"cause"`
		RAMMB  float64            `json:"ram_mb"`
		Paused bool               `json:"paused"`
	} `json:"machines"`
	Want *fleetapi.FleetLoad `json:"want"`
}

func TestFleetLoadSharedVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "core", "state", "fleet-load.vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []fleetLoadVector
	if err := json.Unmarshal(raw, &vectors, protocol.JSONOptions); err != nil {
		t.Fatal(err)
	}
	if len(vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range vectors {
		machines := make([]fleetLoadMachine, 0, len(v.Machines))
		for _, m := range v.Machines {
			fm := fleetLoadMachine{ramMB: m.RAMMB, paused: m.Paused}
			if m.Score != nil {
				fm.load = &fleetapi.WorkerLoad{Score: *m.Score, Level: capacity.LoadLevelOf(*m.Score), Cause: m.Cause}
			}
			machines = append(machines, fm)
		}
		got := fleetLoad(machines, v.Blocked)
		switch {
		case v.Want == nil && got != nil:
			t.Errorf("%s: got %+v, want none", v.Name, *got)
		case v.Want != nil && (got == nil || *got != *v.Want):
			t.Errorf("%s: got %+v, want %+v", v.Name, got, *v.Want)
		}
	}
}
