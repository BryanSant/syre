package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// nextActivity returns the next fleet.update activity frame for key, skipping others.
func nextActivity(t *testing.T, b *fakeWorker, key string, timeout time.Duration) protocol.SessionActivity {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		env := b.expect(protocol.MsgFleetUpdate, time.Until(deadline))
		p, err := protocol.DecodePayload[struct {
			Kind     string                   `json:"kind"`
			Activity protocol.SessionActivity `json:"activity"`
		}](env)
		if err == nil && p.Kind == "activity" && p.Activity.Key() == key {
			return p.Activity
		}
	}
	t.Fatalf("no activity for %s", key)
	return protocol.SessionActivity{}
}

func TestSessionActivityFlowsToBrowsersFromItsHostOnly(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	w1 := th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	w2 := th.connectWorker(t, testWorkerInfo("w-2", "two"), nil, "w-2")
	browser := th.dialBrowser(t)

	res, err := th.svc.DispatchTask(ctx, fleetapi.DispatchRequest{WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w-1"}, Agent: "mock", RepoPath: "/repo", Prompt: "do SYR-2Q0CH"})
	if err != nil {
		t.Fatal(err)
	}
	key := "task:" + res.TaskID
	// The hub reports what only it knows: the task is starting on its machine.
	if a := nextActivity(t, browser, key, 3*time.Second); a.State != protocol.ActivityQueued {
		t.Fatalf("dispatched task activity %+v, want queued", a)
	}

	// Another worker cannot report activity for a task it doesn't host.
	w2.send(protocol.MsgSessionActivity, protocol.SessionActivity{TaskID: res.TaskID, State: protocol.ActivitySpeaking, At: time.Now()})
	w1.send(protocol.MsgSessionActivity, protocol.SessionActivity{TaskID: res.TaskID, State: protocol.ActivityWorking, Tool: "Bash", Label: "Run: cd /repo && go test\n./...", At: time.Now()})
	a := nextActivity(t, browser, key, 3*time.Second)
	// The hub adds the readable now line and keeps the raw label.
	if a.State != protocol.ActivityWorking || a.Tool != "Bash" || a.WorkerID != "w-1" || strings.Contains(a.Label, "\n") ||
		a.Summary != "running tests" || !strings.HasPrefix(a.Label, "Run: cd /repo") {
		t.Fatalf("activity %+v, want working Bash from w-1 on one line", a)
	}
	if got, _ := th.h.sessionActivity(key); got.State != protocol.ActivityWorking {
		t.Fatalf("hub keeps %+v", got)
	}

	// The worker's running status doesn't override its better report.
	if _, err := th.h.setTaskStatus(ctx, res.TaskID, protocol.TaskStatusRunning, "", "", nil, store.Cause{Actor: store.ActorAgent}); err != nil {
		t.Fatal(err)
	}
	if got, _ := th.h.sessionActivity(key); got.State != protocol.ActivityWorking {
		t.Fatalf("running status replaced the worker's report: %+v", got)
	}
	// A final status is final, and a late report doesn't revive it.
	code := 0
	if _, err := th.h.setTaskStatus(ctx, res.TaskID, protocol.TaskStatusCompleted, "all good", "", &code, store.Cause{Actor: store.ActorAgent}); err != nil {
		t.Fatal(err)
	}
	if a := nextActivity(t, browser, key, 3*time.Second); a.State != protocol.ActivityDone {
		t.Fatalf("completed task activity %+v", a)
	}

	// The snapshot carries the current set.
	found := false
	for _, x := range th.h.activityList() {
		if x.Key() == key && x.State == protocol.ActivityDone {
			found = true
		}
	}
	if !found {
		t.Fatalf("activityList misses %s: %+v", key, th.h.activityList())
	}
}

func TestTaskStatusActivityQueuedBlockedFailed(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	h.taskStatusActivity(store.Task{ID: "t1", Status: protocol.TaskStatusQueued})
	if a, _ := h.sessionActivity("task:t1"); a.State != protocol.ActivityQueued || a.Coarse {
		t.Fatalf("queued: %+v", a)
	}
	h.taskStatusActivity(store.Task{ID: "t1", Status: protocol.TaskStatusSuspended, SuspendedBy: "pause"})
	if a, _ := h.sessionActivity("task:t1"); a.State != protocol.ActivityBlocked || !strings.Contains(a.Label, "Pause") {
		t.Fatalf("paused: %+v", a)
	}
	h.taskStatusActivity(store.Task{ID: "t1", Status: protocol.TaskStatusRunning})
	if a, _ := h.sessionActivity("task:t1"); a.State != protocol.ActivityThinking || !a.Coarse {
		t.Fatalf("resumed: %+v", a)
	}
	h.taskStatusActivity(store.Task{ID: "t1", Status: protocol.TaskStatusFailed, Summary: "exit 1\nmore"})
	if a, _ := h.sessionActivity("task:t1"); a.State != protocol.ActivityError || a.Label != "exit 1" {
		t.Fatalf("failed: %+v", a)
	}
	// Observed sessions are left to handleExternalSession.
	h.taskStatusActivity(store.Task{ID: "t2", Origin: protocol.TaskOriginExternal, Status: protocol.TaskStatusRunning})
	if _, ok := h.sessionActivity("task:t2"); ok {
		t.Fatal("external task got a status activity")
	}
}

func TestExternalActivityIsCoarse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		p     protocol.ExternalSessionPayload
		state protocol.ActivityState
		tool  string
	}{
		{protocol.ExternalSessionPayload{Status: "working", Source: protocol.ObservedSourceHook, Event: "PreToolUse", Tool: "Bash", Summary: "Bash: go test"}, protocol.ActivityWorking, "Bash"},
		{protocol.ExternalSessionPayload{Status: "working", Source: protocol.ObservedSourceHook, Event: "PostToolUse"}, protocol.ActivityThinking, ""},
		{protocol.ExternalSessionPayload{Status: "working", Source: protocol.ObservedSourceTranscript, Tool: "Read"}, protocol.ActivityWorking, "Read"},
		{protocol.ExternalSessionPayload{Status: "working", Source: protocol.ObservedSourceTranscript}, protocol.ActivityThinking, ""},
		{protocol.ExternalSessionPayload{Status: "working", Source: protocol.ObservedSourcePassive}, protocol.ActivityWorking, ""},
		{protocol.ExternalSessionPayload{Status: "awaiting_decision", Source: protocol.ObservedSourceHook, Summary: "Claude needs your permission"}, protocol.ActivityAsking, ""},
		{protocol.ExternalSessionPayload{Status: "awaiting_decision", Source: protocol.ObservedSourceTranscript, Summary: "Fix the build", Waiting: "approve Bash"}, protocol.ActivityAsking, ""},
		{protocol.ExternalSessionPayload{Status: "idle", Source: protocol.ObservedSourceHook}, protocol.ActivityDone, ""},
		{protocol.ExternalSessionPayload{Status: protocol.ChatStatusFailed, Source: protocol.ObservedSourceHook}, protocol.ActivityError, ""},
	}
	for _, c := range cases {
		a, ok := externalActivity("t1", "w1", c.p)
		if !ok || a.State != c.state || a.Tool != c.tool || !a.Coarse {
			t.Errorf("%+v -> %+v (ok=%v), want %s/%s coarse", c.p, a, ok, c.state, c.tool)
		}
		if c.p.Waiting != "" && a.Label != c.p.Waiting {
			t.Errorf("label %q, want what the session waits for (%q)", a.Label, c.p.Waiting)
		}
		if c.p.Source == protocol.ObservedSourceHook && a.Source != protocol.ActivitySourceHook {
			t.Errorf("source %s, want hook", a.Source)
		}
	}
}

func TestHeartbeatReportsLoadToBrowsers(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	info := testWorkerInfo("w-h", "hot")
	info.Facts = &protocol.MachineFacts{CPUCores: 8}
	w := th.connectWorker(t, info, nil, "w-h")
	browser := th.dialBrowser(t)
	w.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{
		ActiveTaskIDs: []string{},
		Metrics:       &protocol.WorkerMetrics{CPUPercent: 20, LoadAvg: 7, MemUsedMB: 4000, MemTotalMB: 16000},
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		env := browser.expect(protocol.MsgFleetUpdate, time.Until(deadline))
		p, _ := protocol.DecodePayload[struct {
			Kind   string                    `json:"kind"`
			Worker fleetapi.WorkerStatusView `json:"worker"`
		}](env)
		// The fake worker's first heartbeat (testHeartbeat, sent right after hello) is
		// broadcast after the hub stores its vitals, so its update can reach a browser
		// that connected in between: wait for the update of this heartbeat.
		if p.Kind != "worker" || p.Worker.Load == nil || p.Worker.Metrics == nil || p.Worker.Metrics.CPUPercent != 20 {
			continue
		}
		hh := p.Worker.Load
		// CPU 20 % is used directly; LoadAvg 7 on 8 cores does not inflate CPU load.
		if hh.Cause != capacity.LoadCauseCPU || hh.Raw != 0.2 || hh.Level == "" {
			t.Fatalf("load %+v", hh)
		}
		fs, err := th.svc.FleetStatus(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range fs.Workers {
			if v.ID == "w-h" && (v.Load == nil || v.Load.Raw != 0.2) {
				t.Fatalf("fleet status load %+v", v.Load)
			}
		}
		return
	}
	t.Fatal("no worker update with load")
}

func TestActivitySummaryShortensPathsAgainstTheCheckout(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	w := th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	browser := th.dialBrowser(t)
	res, err := th.svc.DispatchTask(ctx, fleetapi.DispatchRequest{WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w-1"}, Agent: "mock", RepoPath: "/home/dev/wc", Prompt: "count words"})
	if err != nil {
		t.Fatal(err)
	}
	key := "task:" + res.TaskID
	nextActivity(t, browser, key, 3*time.Second) // queued
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{TaskID: res.TaskID, State: protocol.ActivityWorking, Tool: "Edit", Label: "Edit: /home/dev/wc/wc.py", At: time.Now()})
	if a := nextActivity(t, browser, key, 3*time.Second); a.Summary != "editing wc.py" || a.Label != "Edit: /home/dev/wc/wc.py" {
		t.Fatalf("activity %+v, want summary 'editing wc.py' and the raw label", a)
	}
	// Not working: no summary.
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{TaskID: res.TaskID, State: protocol.ActivityThinking, At: time.Now()})
	if a := nextActivity(t, browser, key, 3*time.Second); a.Summary != "" {
		t.Fatalf("thinking activity has summary %q", a.Summary)
	}
}

func TestActivitySettlementFlowsPreservesAcrossDetailAndClearsOnResume(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	w := th.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	browser := th.dialBrowser(t)
	res, err := th.svc.DispatchTask(ctx, fleetapi.DispatchRequest{WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w-1"}, Agent: "mock", RepoPath: "/home/dev/wc", Prompt: "run"})
	if err != nil {
		t.Fatal(err)
	}
	key := "task:" + res.TaskID
	nextActivity(t, browser, key, 3*time.Second) // queued

	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{
		TaskID:     res.TaskID,
		State:      protocol.ActivityDone,
		Settlement: "All checks passed cleanly.",
		At:         time.Now(),
	})
	if a := nextActivity(t, browser, key, 3*time.Second); a.State != protocol.ActivityDone || a.Settlement != "All checks passed cleanly." {
		t.Fatalf("done activity = %+v, want settlement", a)
	}

	// Shell/detail update while still done preserves the settlement text.
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{
		TaskID: res.TaskID,
		State:  protocol.ActivityDone,
		Nodes:  shellList()[:1],
		At:     time.Now(),
	})
	if a := nextActivity(t, browser, key, 3*time.Second); shellsOf(a) != 1 || a.Settlement != "All checks passed cleanly." {
		t.Fatalf("shell update lost settlement: %+v", a)
	}

	// Resuming clears settlement.
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{
		TaskID: res.TaskID,
		State:  protocol.ActivityThinking,
		At:     time.Now(),
	})
	if a := nextActivity(t, browser, key, 3*time.Second); a.State != protocol.ActivityThinking || a.Settlement != "" {
		t.Fatalf("thinking kept settlement: %+v", a)
	}

	// External session idle report maps Settlement onto SessionActivity.
	ext, ok := externalActivity("t-ext", "w-1", protocol.ExternalSessionPayload{
		Status:     "idle",
		Source:     protocol.ObservedSourceTranscript,
		Settlement: "Finished refactoring the parser.",
	})
	if !ok || ext.State != protocol.ActivityDone || ext.Settlement != "Finished refactoring the parser." {
		t.Fatalf("externalActivity = (%+v, %v)", ext, ok)
	}
}

// An observed session between turns is dated from its transcript's last write, not from
// when it was reported: one idle for weeks is not "done just now" after a restart.
func TestExternalActivityRestsSinceLastWrite(t *testing.T) {
	wrote := time.Now().Add(-17 * 24 * time.Hour)
	for _, status := range []protocol.ChatStatus{protocol.ChatStatusIdle, protocol.ChatStatusReady} {
		a, ok := externalActivity("t1", "w1", protocol.ExternalSessionPayload{Status: status, LastWrite: wrote})
		if !ok || !a.Since.Equal(wrote) {
			t.Fatalf("%s: since = %v (ok %v), want %v", status, a.Since, ok, wrote)
		}
	}
	if a, _ := externalActivity("t1", "w1", protocol.ExternalSessionPayload{Status: protocol.ChatStatusWorking, LastWrite: wrote}); !a.Since.IsZero() {
		t.Fatalf("working: since = %v, want unset (it began when reported)", a.Since)
	}
	h := &Hub{}
	a, _ := externalActivity("t1", "w1", protocol.ExternalSessionPayload{Status: protocol.ChatStatusIdle, LastWrite: wrote})
	// Reported first by a syred that sent no last write: the date still corrects.
	h.setActivity(protocol.SessionActivity{TaskID: "t1", WorkerID: "w1", Coarse: true, Source: protocol.ActivitySourcePassive, State: protocol.ActivityDone})
	h.setActivity(a)
	list := h.activityList()
	if len(list) != 1 || !list[0].Since.Equal(wrote) {
		t.Fatalf("stored = %+v, want one entry since %v", list, wrote)
	}
}
