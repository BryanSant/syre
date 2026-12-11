package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestValidateFleetExecGuard(t *testing.T) {
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "echo hi"}); err == nil {
		t.Fatal("expected rejection when neither timeout_seconds nor check_interval_seconds is set")
	}
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "echo hi", TimeoutSeconds: 4000}); err == nil {
		t.Fatal("expected rejection when timeout_seconds exceeds 3600 without check_interval_seconds")
	}
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "echo hi", CheckIntervalSeconds: 10}); err == nil {
		t.Fatal("expected rejection when check_interval_seconds < 30")
	}
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "echo hi", CheckIntervalSeconds: 60, CheckMode: "bogus"}); err == nil {
		t.Fatal("expected rejection for unknown check_mode")
	}
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "echo hi", TimeoutSeconds: 30}); err != nil {
		t.Fatalf("unexpected error for bounded timeout: %v", err)
	}
	if err := validateFleetExecGuard(fleetapi.FleetExecInput{Command: "make all", CheckIntervalSeconds: 300, CheckMode: protocol.ExecCheckOrchestrator}); err != nil {
		t.Fatalf("unexpected error for supervised long-running exec: %v", err)
	}
}

func TestSelectExecTargets(t *testing.T) {
	workers := []fleetapi.WorkerStatusView{
		{ID: "w-mac", SID: "m-mac", Name: "mac-studio", OS: "darwin", Arch: "arm64", Status: store.WorkerOnline, Facts: &protocol.MachineFacts{Tools: map[string]string{"go": "1.24"}}},
		{ID: "w-wsl", SID: "m-wsl", Name: "dev-wsl", OS: "linux", Arch: "amd64", Status: store.WorkerOnline, Facts: &protocol.MachineFacts{IsWSL: true, Virtualization: "wsl", Tools: map[string]string{"bun": "1.2"}}},
		{ID: "w-win", SID: "m-win", Name: "win-box", OS: "windows", Arch: "amd64", Status: store.WorkerOnline, Facts: &protocol.MachineFacts{GPUs: []protocol.GPU{{Model: "RTX 4090"}}}},
		{ID: "w-off", SID: "m-off", Name: "offline-wsl", OS: "linux", Arch: "amd64", Status: store.WorkerOffline, Facts: &protocol.MachineFacts{IsWSL: true}},
	}

	if _, err := selectExecTargets(workers, fleetapi.FleetExecInput{}); err == nil {
		t.Fatal("expected error when no selector is provided")
	}

	wsl, err := selectExecTargets(workers, fleetapi.FleetExecInput{Virtualization: "wsl"})
	if err != nil {
		t.Fatalf("wsl select: %v", err)
	}
	if len(wsl) != 1 || wsl[0].Name != "dev-wsl" {
		t.Fatalf("wsl targets = %+v, want [dev-wsl]", wsl)
	}

	gpu, err := selectExecTargets(workers, fleetapi.FleetExecInput{GPU: true})
	if err != nil {
		t.Fatalf("gpu select: %v", err)
	}
	if len(gpu) != 1 || gpu[0].Name != "win-box" {
		t.Fatalf("gpu targets = %+v, want [win-box]", gpu)
	}

	all, err := selectExecTargets(workers, fleetapi.FleetExecInput{All: true})
	if err != nil {
		t.Fatalf("all select: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("all online targets = %d, want 3", len(all))
	}
}

func TestFleetExecPulseOnCheckinAndFinish(t *testing.T) {
	th := newTestHub(t)
	h := th.h
	h.execRuns.Put(execTrack{
		ExecID:       "ex-1234",
		WorkerID:     "w-1",
		WorkerName:   "dev-wsl",
		WorkerSID:    "m-1",
		ParentChatID: "chat-orch",
		Command:      "long-job",
	})

	h.handleExecEvent("w-1", protocol.ExecEventPayload{
		ExecID:               "ex-1234",
		Kind:                 protocol.ExecEventCheckin,
		Status:               protocol.ExecStatusRunning,
		ElapsedSeconds:       300,
		LastOutputAgeSeconds: 12,
		SilentIntervals:      0,
	})
	code := 0
	h.handleExecEvent("w-1", protocol.ExecEventPayload{
		ExecID:         "ex-1234",
		Kind:           protocol.ExecEventFinished,
		Status:         protocol.ExecStatusCompleted,
		ExitCode:       &code,
		ElapsedSeconds: 600,
	})

	if _, ok := h.execRuns.Get("ex-1234"); ok {
		t.Fatal("expected finished exec to be removed from active registry")
	}

	evs, err := h.store.ListFleetEvents(context.Background(), store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 10})
	if err != nil {
		t.Fatalf("list pulse events: %v", err)
	}
	var sawCheckin, sawFinished bool
	for _, ev := range evs {
		if ev.Action == protocol.PulseTriggerExecCheckin && strings.Contains(ev.Summary, "ex-1234") {
			sawCheckin = true
		}
		if ev.Action == protocol.PulseTriggerExecFinished && strings.Contains(ev.Summary, "ex-1234") {
			sawFinished = true
		}
	}
	if !sawCheckin || !sawFinished {
		t.Fatalf("expected both checkin and finished pulse events, got %+v", evs)
	}
}
