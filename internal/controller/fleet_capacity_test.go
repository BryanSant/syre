package controller

import (
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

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
	// them into headroom and load.
	vitals := func(fw *fakeWorker, id string, m protocol.WorkerMetrics) {
		t.Helper()
		fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{ActiveTaskIDs: []string{}, Metrics: &m, At: time.Now().UTC()})
		waitFor(t, 3*time.Second, id+" vitals", func() bool {
			got := cs.h.WorkerMetrics(id)
			return got != nil && got.MemUsedMB == m.MemUsedMB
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
		Load: &protocol.MachineLoad{
			Sessions: []protocol.SessionLoad{
				{ExternalID: "ext-1", CPUPercent: 50, RSSMB: 512, Procs: 3},
				{ExternalID: "ext-2", CPUPercent: 10, RSSMB: 256, Procs: 1},
			},
		},
	})
	vitals(fw2, "w-laptop", protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 3000, CPUPercent: 20})

	// Call GET /api/fleet/capacity.
	code, raw := cs.api(t, http.MethodGet, "/api/fleet/capacity", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/fleet/capacity = %d: %s", code, raw)
	}
	var fc FleetCapacity
	if err := json.Unmarshal(raw, &fc, protocol.JSONOptions); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if fc.ObservedSessions != 2 {
		t.Fatalf("observed_sessions = %d, want 2", fc.ObservedSessions)
	}
	var desktopObserved int
	for _, n := range fc.Nodes {
		if n.WorkerID == "w-desktop" {
			desktopObserved = n.Observed
		}
	}
	if desktopObserved != 2 {
		t.Fatalf("desktop node observed = %d, want 2", desktopObserved)
	}
	if fc.RAMTotalMB != 32768+8192 || fc.CPUTotalCores != 28 {
		t.Fatalf("aggregate pool mismatch: ram=%d cpu=%d", fc.RAMTotalMB, fc.CPUTotalCores)
	}
	if fc.MachineStates["offline"] != 1 || fc.MachineStates[AdmissionAccepting] != 2 {
		t.Fatalf("machine states = %+v", fc.MachineStates)
	}
	// desktop: slow-start ceiling 4; laptop: slow-start ceiling 2 -> effective ceiling 6.
	if fc.AdmittableNow < 4 || fc.EffectiveCeiling != 6 {
		t.Fatalf("expected admittable>=4 and effectiveCeiling=6, got %+v", fc)
	}
	if fc.Bottleneck != BottleneckNone {
		t.Fatalf("expected bottleneck none, got %s (%s)", fc.Bottleneck, fc.BottleneckSummary)
	}
	if len(fc.Nodes) != 3 {
		t.Fatalf("expected 3 node summaries, got %d", len(fc.Nodes))
	}

	// Exhaust both hosts' RAM -> bottleneck flips to ram.
	vitals(fw1, "w-desktop", protocol.WorkerMetrics{MemTotalMB: 32768, MemUsedMB: 31000, CPUPercent: 15})
	vitals(fw2, "w-laptop", protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 7800, CPUPercent: 20})

	code, raw = cs.api(t, http.MethodGet, "/api/fleet/capacity", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/fleet/capacity (ram tight) = %d: %s", code, raw)
	}
	fc = FleetCapacity{}
	_ = json.Unmarshal(raw, &fc, protocol.JSONOptions)
	if fc.AdmittableNow != 0 || fc.Bottleneck != BottleneckRAM {
		t.Fatalf("expected admittable=0 bottleneck=ram, got admittable=%d bottleneck=%s (%s)", fc.AdmittableNow, fc.Bottleneck, fc.BottleneckSummary)
	}
}
