package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// execWorker answers each exec request a fake machine gets with answer's result, and
// returns the run payloads it saw.
func execWorker(t *testing.T, fw *fakeWorker, answer func(protocol.ExecRunPayload) protocol.ExecRunResult) func() []protocol.ExecRunPayload {
	t.Helper()
	seen := make(chan protocol.ExecRunPayload, 8)
	go func() {
		for {
			var env protocol.Envelope
			select {
			case env = <-fw.frames:
			case <-fw.ctx.Done():
				return
			}
			switch env.Type {
			case protocol.MsgExecRun:
				p, _ := protocol.DecodePayload[protocol.ExecRunPayload](env)
				seen <- p
				fw.sendWithID(protocol.MsgExecRunResult, env.ID, answer(p))
			case protocol.MsgExecStatus, protocol.MsgExecCancel:
				p, _ := protocol.DecodePayload[protocol.ExecControlPayload](env)
				res := protocol.ExecRunResult{ExecID: p.ExecID, Status: protocol.ExecStatusRunning, Stdout: "so far"}
				if env.Type == protocol.MsgExecCancel {
					res.Status = protocol.ExecStatusCanceled
				}
				fw.sendWithID(env.Type+".result", env.ID, res)
			}
		}
	}()
	return func() []protocol.ExecRunPayload {
		var out []protocol.ExecRunPayload
		for {
			select {
			case p := <-seen:
				out = append(out, p)
			default:
				return out
			}
		}
	}
}

func execCompleted(p protocol.ExecRunPayload) protocol.ExecRunResult {
	code := 0
	return protocol.ExecRunResult{ExecID: p.ExecID, Status: protocol.ExecStatusCompleted, ExitCode: &code, Stdout: "ok\n", DurationMS: 12}
}

func TestFleetExecValidatesBeforeAnythingRuns(t *testing.T) {
	th := newTestHub(t)
	ctx := orchestratorCtx("chat-1")
	for name, in := range map[string]fleetapi.FleetExecInput{
		"no command":       {All: true, TimeoutSeconds: 10},
		"no limit":         {Command: "uptime", All: true},
		"limit too long":   {Command: "uptime", All: true, TimeoutSeconds: protocol.ExecMaxTimeoutSeconds + 1},
		"check too often":  {Command: "uptime", All: true, CheckIntervalSeconds: protocol.ExecMinCheckIntervalSeconds - 1},
		"check too rarely": {Command: "uptime", All: true, CheckIntervalSeconds: protocol.ExecMaxCheckIntervalSeconds + 1},
		"no machines":      {Command: "uptime", TimeoutSeconds: 10},
		"too much output":  {Command: "uptime", All: true, TimeoutSeconds: 10, MaxOutputBytes: protocol.ExecMaxOutputBytes + 1},
		"unknown action":   {Action: "keepalive", ExecIDs: []string{"x-a-1"}},
		"status, no ids":   {Action: fleetapi.ExecActionStatus},
		"nobody connected": {Command: "uptime", All: true, TimeoutSeconds: 10},
	} {
		if _, err := th.svc.FleetExec(ctx, in); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestFleetExecRunsOnTheMachinesThatMatchAndSaysWhyNotOnTheNamedRest(t *testing.T) {
	th := newTestHub(t)
	ctx := orchestratorCtx("chat-1")
	lin := testWorkerInfo("w-lin", "lin")
	lin.OS = "linux"
	win := testWorkerInfo("w-win", "win")
	win.OS = "windows"
	held := testWorkerInfo("w-held", "held")
	held.OS = "linux"
	seenLin := execWorker(t, th.connectWorker(t, lin, nil, "w-lin"), execCompleted)
	seenWin := execWorker(t, th.connectWorker(t, win, nil, "w-win"), execCompleted)
	seenHeld := execWorker(t, th.connectWorker(t, held, nil, "w-held"), execCompleted)
	if _, err := th.st.CreateHold(ctx, store.Hold{
		ScopeKind: store.HoldScopeMachine, WorkerID: "w-held", Summary: "hands off",
		Cause: store.Cause{Actor: store.ActorUser, Confidence: store.ConfidenceCertain},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := th.svc.FleetExec(ctx, fleetapi.FleetExecInput{Command: "  uptime  ", OS: "linux", TimeoutSeconds: 10, MaxOutputBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]fleetapi.FleetExecMachineResult{}
	for _, r := range res.Results {
		by[r.Machine] = r
	}
	if len(res.Results) != 2 || by["lin"].Status != protocol.ExecStatusCompleted || by["lin"].Stdout != "ok\n" {
		t.Fatalf("results = %+v", res.Results)
	}
	// The held machine is said, with the hold; the Windows one the filter left out is not.
	if by["held"].Status != protocol.ExecStatusSkipped || !strings.Contains(by["held"].Error, "on hold") {
		t.Fatalf("held machine = %+v", by["held"])
	}
	if len(seenWin()) != 0 || len(seenHeld()) != 0 {
		t.Fatal("a machine that was filtered out or held got the command")
	}
	got := seenLin()
	if len(got) != 1 {
		t.Fatalf("lin got %d run requests", len(got))
	}
	p := got[0]
	if p.Command != "uptime" || p.TimeoutSeconds != 10 || p.WaitSeconds != 15 || p.OutputBytes != 512 || p.OriginChatID != "chat-1" {
		t.Fatalf("payload = %+v", p)
	}
	if by["lin"].ExecID != p.ExecID || execIDMachine(p.ExecID) == "" {
		t.Fatalf("exec id %q does not name its machine", p.ExecID)
	}
	if res.Note != "" {
		t.Fatalf("note %q for a run with nothing left running", res.Note)
	}

	// A named machine that is unknown is said, and the rest still run.
	res, err = th.svc.FleetExec(ctx, fleetapi.FleetExecInput{Command: "uptime", Machines: []string{"WIN", "nope"}, TimeoutSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 2 || res.Results[0].Machine != "win" || res.Results[0].Status != protocol.ExecStatusCompleted ||
		res.Results[1].Machine != "nope" || res.Results[1].Status != protocol.ExecStatusSkipped {
		t.Fatalf("results = %+v", res.Results)
	}
	if w := seenWin(); len(w) != 1 || w[0].WaitSeconds != int(fleetExecInlineWait/time.Second) {
		t.Fatalf("a long command must be waited for only the inline wait: %+v", w)
	}

	// Recorded once per run in the timeline.
	evs, _ := th.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindAction, Limit: 10})
	n := 0
	for _, e := range evs {
		if e.Action == "fleet_exec" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d fleet_exec timeline events, want 2", n)
	}
}

func TestFleetExecPausedFleetStartsNothingAutomatic(t *testing.T) {
	th := newTestHub(t)
	seen := execWorker(t, th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1"), execCompleted)
	if err := th.h.saveFleetPause(context.Background(), store.FleetPause{Paused: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.svc.FleetExec(orchestratorCtx("chat-1"), fleetapi.FleetExecInput{Command: "uptime", All: true, TimeoutSeconds: 10}); err == nil || len(seen()) != 0 {
		t.Fatalf("a paused fleet ran the Orchestrator's command (err %v)", err)
	}
}

func TestFleetExecRunningCommandIsNotedAndReadByItsID(t *testing.T) {
	th := newTestHub(t)
	ctx := orchestratorCtx("chat-1")
	execWorker(t, th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1"), func(p protocol.ExecRunPayload) protocol.ExecRunResult {
		return protocol.ExecRunResult{ExecID: p.ExecID, Status: protocol.ExecStatusRunning}
	})
	res, err := th.svc.FleetExec(ctx, fleetapi.FleetExecInput{Command: "make all", All: true, TimeoutSeconds: 7200, IdleTimeoutSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 1 || res.Results[0].Status != protocol.ExecStatusRunning || !strings.Contains(res.Note, "Do not poll") {
		t.Fatalf("result = %+v", res)
	}
	id := res.Results[0].ExecID
	// The hub holds no record: the id alone routes status and cancel.
	st, err := th.svc.FleetExec(ctx, fleetapi.FleetExecInput{Action: fleetapi.ExecActionStatus, ExecIDs: []string{id, "x-nosuch-1234", "garbage"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Results[0].Status != protocol.ExecStatusRunning || st.Results[0].Stdout != "so far" || st.Results[0].Machine != "one" {
		t.Fatalf("status = %+v", st.Results[0])
	}
	if st.Results[1].Status != protocol.ExecStatusUnknown || st.Results[2].Status != protocol.ExecStatusUnknown {
		t.Fatalf("unknown ids = %+v", st.Results[1:])
	}
	cn, err := th.svc.FleetExec(ctx, fleetapi.FleetExecInput{Action: fleetapi.ExecActionCancel, ExecIDs: []string{id}})
	if err != nil || cn.Results[0].Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel = %+v (err %v)", cn, err)
	}
}

func TestFleetExecEndOfALongCommandPulsesTheChatThatRanIt(t *testing.T) {
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	code := 2
	fw.send(protocol.MsgExecEvent, protocol.ExecEventPayload{
		ExecID: "x-abc-12345678", OriginChatID: "chat-7", Command: "make all", Status: protocol.ExecStatusFailed,
		ExitCode: &code, DurationMS: 754_000, OutputTail: "cc: error\nmake: *** [all] Error 2\n",
	})
	var pulse store.FleetEvent
	waitFor(t, 5*time.Second, "the exec pulse", func() bool {
		evs, _ := th.st.ListFleetEvents(context.Background(), store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 10})
		for _, e := range evs {
			if e.Action == string(protocol.PulseTriggerExecFinished) {
				pulse = e
				return true
			}
		}
		return false
	})
	if pulse.ChatID != "chat-7" || pulse.WorkerID != "w-1" {
		t.Fatalf("pulse goes to chat %q on %q", pulse.ChatID, pulse.WorkerID)
	}
	for _, want := range []string{"x-abc-12345678", "one", "failed", "exit 2", "12m34s", "make all", "make: *** [all] Error 2"} {
		if !strings.Contains(pulse.Summary, want) {
			t.Fatalf("pulse %q lacks %q", pulse.Summary, want)
		}
	}
}

func TestFleetExecLongJobRunsWithCheckinsAndNoLimit(t *testing.T) {
	th := newTestHub(t)
	fw := th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	seen := execWorker(t, fw, func(p protocol.ExecRunPayload) protocol.ExecRunResult {
		return protocol.ExecRunResult{ExecID: p.ExecID, Status: protocol.ExecStatusRunning}
	})
	res, err := th.svc.FleetExec(orchestratorCtx("chat-1"), fleetapi.FleetExecInput{Command: "./load-data.sh", All: true, CheckIntervalSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	got := seen()
	if len(got) != 1 || got[0].TimeoutSeconds != 0 || got[0].CheckIntervalSeconds != 3600 || got[0].WaitSeconds != int(fleetExecInlineWait/time.Second) {
		t.Fatalf("payload = %+v", got)
	}
	if !strings.Contains(res.Note, "check-in") || !strings.Contains(res.Note, "1h0m0s") {
		t.Fatalf("note = %q", res.Note)
	}
	// With check-ins a limit may pass a day; without them it may not.
	if _, err := th.svc.FleetExec(orchestratorCtx("chat-1"), fleetapi.FleetExecInput{Command: "x", All: true, CheckIntervalSeconds: 3600, TimeoutSeconds: 3 * protocol.ExecMaxTimeoutSeconds}); err != nil {
		t.Fatalf("a three-day limit with check-ins: %v", err)
	}

	// syred's check-in becomes a check-in pulse for the chat, saying how long it has
	// been silent.
	fw.send(protocol.MsgExecCheckin, protocol.ExecEventPayload{
		ExecID: got[0].ExecID, OriginChatID: "chat-1", Command: "./load-data.sh", Status: protocol.ExecStatusRunning,
		DurationMS: 2 * 3600_000, IdleSeconds: 5400, OutputTail: "loaded 41%\nwaiting for lock\n",
	})
	var pulse store.FleetEvent
	waitFor(t, 5*time.Second, "the check-in pulse", func() bool {
		evs, _ := th.st.ListFleetEvents(context.Background(), store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 10})
		for _, e := range evs {
			if e.Action == string(protocol.PulseTriggerExecCheckin) {
				pulse = e
				return true
			}
		}
		return false
	})
	if pulse.ChatID != "chat-1" {
		t.Fatalf("check-in goes to chat %q", pulse.ChatID)
	}
	for _, want := range []string{"still running after 2h0m0s", "last output 1h30m0s ago", "./load-data.sh", "waiting for lock"} {
		if !strings.Contains(pulse.Summary, want) {
			t.Fatalf("pulse %q lacks %q", pulse.Summary, want)
		}
	}
}

func TestExecIDNamesItsMachine(t *testing.T) {
	if a, b := newExecID("m1"), newExecID("m1"); a == b {
		t.Fatalf("two commands got the id %s", a)
	}
	if got := execIDMachine(newExecID("mb0rpt")); got != "mb0rpt" {
		t.Fatalf("machine of a new id = %q", got)
	}
	for _, bad := range []string{"", "x-", "x-abc", "ex-abc-1", "abc-def", "x--1"} {
		if got := execIDMachine(bad); got != "" {
			t.Fatalf("execIDMachine(%q) = %q", bad, got)
		}
	}
}
