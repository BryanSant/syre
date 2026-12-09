package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/spool"
	"github.com/coder/websocket"
)

// sendSeq sends a spooled record (Envelope.Seq and Sent set) as syred does.
func (fw *fakeWorker) sendSeq(seq uint64, msgType string, payload any) {
	fw.t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		fw.t.Fatal(err)
	}
	if err := fw.conn.Write(fw.ctx, websocket.MessageText, protocol.WithSeqSent(raw, seq, time.Now())); err != nil {
		fw.t.Fatalf("fake worker write %s: %v", msgType, err)
	}
}

// dialSpoolWorker connects a fake syred that spools and returns the hub's resume point.
func (th *testHub) dialSpoolWorker(t *testing.T, id, epoch string, last uint64, chats []protocol.ActiveChatInfo) (*fakeWorker, uint64) {
	t.Helper()
	fw := th.dialPeer(t, "/ws/worker", false)
	fw.send(protocol.MsgWorkerHello, protocol.WorkerHelloPayload{
		Worker:      testWorkerInfo(id, id),
		ActiveChats: chats,
		Spool:       &protocol.SpoolHello{Epoch: epoch, FirstSeq: 1, LastSeq: last},
	})
	env := fw.expect(protocol.MsgWorkerSpoolResume, 5*time.Second)
	p, err := protocol.DecodePayload[protocol.SpoolResume](env)
	if err != nil || p.Epoch != epoch {
		t.Fatalf("resume %+v: %v", p, err)
	}
	return fw, p.AppliedSeq
}

type spoolCounts struct {
	chatEvents, taskEvents, usageIn, vitalsN, rollupN, fleetEvents int
}

func countSpoolEffects(t *testing.T, th *testHub, chatID, taskID string) spoolCounts {
	t.Helper()
	ctx := context.Background()
	var c spoolCounts
	evs, err := th.st.ListChatEvents(ctx, chatID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	c.chatEvents = len(evs)
	tes, _ := th.st.ListEvents(ctx, taskID, 0, 1000)
	c.taskEvents = len(tes)
	sum, _ := th.st.GetUsageSummary(ctx)
	c.usageIn = int(sum.TotalInputTokens)
	th.h.flushVitals(ctx, true)
	vs, _ := th.st.ListVitals(ctx, time.Now().Add(-48*time.Hour), time.Now().Add(time.Hour))
	for _, v := range vs {
		c.vitalsN += v.N
	}
	// Hours past the raw tier only (a hub start rolls recent raw hours up as well).
	rs, _ := th.st.ListVitalsRollups(ctx, store.VitalsHourly, time.Now().Add(-60*24*time.Hour), time.Now().Add(-store.VitalsRawKeep-2*time.Hour))
	for _, r := range rs {
		c.rollupN += r.N
	}
	fes, _ := th.st.ListFleetEvents(ctx, store.FleetEventFilter{})
	c.fleetEvents = len(fes)
	return c
}

// sendAllRecordTypes sends one record of every spooled type, seqs 1..11.
func sendAllRecordTypes(fw *fakeWorker, chatID, taskID string, now time.Time) {
	fw.sendSeq(1, protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chatID, Seq: 1, Kind: protocol.EventMessageDelta, Text: "hel"})
	fw.sendSeq(2, protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chatID, Seq: 2, Kind: protocol.EventUsage,
		Usage: &protocol.AgentTokenUsage{InputTokens: 10, OutputTokens: 5}})
	fw.sendSeq(3, protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: taskID, Kind: "log", Message: "step"})
	fw.sendSeq(4, protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: taskID, Kind: "usage",
		Meta: map[string]any{"provider": "claude", "model": "haiku", "input_tokens": float64(100), "output_tokens": float64(7)}})
	fw.sendSeq(5, protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: taskID, Status: protocol.TaskStatusWaitingInput})
	fw.sendSeq(6, protocol.MsgExternalSession, protocol.ExternalSessionPayload{ExternalID: "pid-1", Agent: "claude", Status: protocol.ChatStatusWorking})
	fw.sendSeq(7, protocol.MsgOperatorCommand, protocol.OperatorCommandPayload{TaskID: taskID, CommandID: "cmd-1", Command: "ls"})
	fw.sendSeq(8, protocol.MsgSessionActivity, protocol.SessionActivity{ChatID: chatID, State: protocol.ActivityThinking, At: now})
	m := &protocol.WorkerMetrics{CPUPercent: 50, MemUsedMB: 1000, MemTotalMB: 8000, LoadAvg: 1}
	// A heartbeat from an hour ago (raw tier), one from a day ago (hourly roll-up), a live one.
	fw.sendSeq(9, protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{Metrics: m, At: now.Add(-time.Hour)})
	fw.sendSeq(10, protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{Metrics: m, At: now.Add(-25 * time.Hour), Samples: 4})
	fw.sendSeq(11, protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{Metrics: m, At: now})
}

// spoolDups is how many replayed records the hub skipped as already applied.
func spoolDups(th *testHub, id string) int {
	th.h.spoolMu.Lock()
	ws := th.h.spools[id]
	th.h.spoolMu.Unlock()
	if ws == nil {
		return 0
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return int(ws.dups)
}

func appliedSeq(th *testHub, id string) uint64 {
	th.h.spoolMu.Lock()
	ws := th.h.spools[id]
	th.h.spoolMu.Unlock()
	if ws == nil {
		return 0
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.applied
}

// A replay of records the hub already applied changes nothing, for every record type:
// on the same hub (a reconnect) and after a hub restart (applied seqs come from SQLite).
func TestSpoolReplayIsIdempotent(t *testing.T) {
	t.Parallel()
	dbPath := t.TempDir() + "/hub.db"
	th := newTestHubAt(t, dbPath)
	ctx := context.Background()
	const wid, chatID, taskID = "w-spool", "chat-spool", "t-spool"

	fw, applied := th.dialSpoolWorker(t, wid, "epoch-1", 0, nil)
	if applied != 0 {
		t.Fatalf("fresh machine resumes at %d", applied)
	}
	waitFor(t, 5*time.Second, "registration", func() bool { return th.h.IsWorkerConnected(wid) })
	seedRunningTask(t, th, taskID, wid, protocol.OrphanPolicyFail)
	if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: chatID, Title: "c", Backend: store.ChatBackendAgent, WorkerID: wid, Agent: "claude", Status: protocol.ChatStatusWorking}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	sendAllRecordTypes(fw, chatID, taskID, now)
	waitFor(t, 5*time.Second, "all records applied", func() bool { return appliedSeq(th, wid) == 11 })
	// Acks tick every spoolAckEvery, so one sent while the records were still being
	// applied can be queued ahead of the one for seq 11: each ack only moves forward.
	var acked uint64
	for acked < 11 {
		p, _ := protocol.DecodePayload[protocol.SpoolAck](fw.expect(protocol.MsgWorkerSpoolAck, 3*time.Second))
		if p.Seq < acked || p.Seq > 11 {
			t.Fatalf("ack %d after ack %d, want them rising to 11", p.Seq, acked)
		}
		acked = p.Seq
	}
	want := countSpoolEffects(t, th, chatID, taskID)
	if want.chatEvents != 2 || want.taskEvents < 1 || want.usageIn != 100 || want.vitalsN != 2 || want.rollupN != 4 {
		t.Fatalf("first application: %+v", want)
	}
	if got := mustTask(t, th.st, taskID); got.Status != protocol.TaskStatusWaitingInput {
		t.Fatalf("status not applied: %s", got.Status)
	}

	// Reconnect: the daemon never got the ack and replays everything.
	fw.close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th.h.IsWorkerConnected(wid) })
	alive := []protocol.ActiveChatInfo{{ChatID: chatID, TurnActive: true}}
	fw2, applied := th.dialSpoolWorker(t, wid, "epoch-1", 11, alive)
	if applied != 11 {
		t.Fatalf("reconnect resumes at %d, want 11", applied)
	}
	sendAllRecordTypes(fw2, chatID, taskID, now)
	fw2.sendSeq(12, protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: taskID, Kind: "log", Message: "new"})
	waitFor(t, 5*time.Second, "new record applied", func() bool { return appliedSeq(th, wid) == 12 })
	got := countSpoolEffects(t, th, chatID, taskID)
	want.taskEvents++ // only seq 12
	// The hello (not the replay) ends the external session reported before the reconnect.
	want.fleetEvents++
	if got != want {
		t.Fatalf("replay changed state:\n got %+v\nwant %+v", got, want)
	}

	// Hub restart: the applied seq comes back from SQLite.
	fw2.close()
	th.stop()
	th2 := newTestHubAt(t, dbPath)
	fw3, applied := th2.dialSpoolWorker(t, wid, "epoch-1", 12, alive)
	if applied != 12 {
		t.Fatalf("after hub restart resumes at %d, want 12", applied)
	}
	sendAllRecordTypes(fw3, chatID, taskID, now)
	fw3.sendSeq(12, protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: taskID, Kind: "log", Message: "new"})
	fw3.sendSeq(13, protocol.MsgWorkerSpoolCaughtUp, protocol.SpoolAck{Seq: 12})
	waitFor(t, 10*time.Second, "the replay skipped", func() bool { return spoolDups(th2, wid) == 12 })
	if got := countSpoolEffects(t, th2, chatID, taskID); got != want {
		t.Fatalf("replay after hub restart changed state:\n got %+v\nwant %+v", got, want)
	}

	// A new epoch (the daemon's state was wiped) starts over at 0.
	fw3.close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th2.h.IsWorkerConnected(wid) })
	_, applied = th2.dialSpoolWorker(t, wid, "epoch-2", 3, nil)
	if applied != 0 {
		t.Fatalf("new epoch resumes at %d, want 0", applied)
	}
}

// The in-transaction guard: an append-style write of a record whose seq is already stored
// as applied is refused, even when the hub's memory lost track (a crash).
func TestSpoolGuardRefusesAppliedRecords(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-g", "g"), nil, "w-g").close()
	seedRunningTask(t, th, "t-g", "w-g", protocol.OrphanPolicyFail)
	if err := th.st.ResetSpoolEpoch(ctx, "w-g", "e"); err != nil {
		t.Fatal(err)
	}
	mark := func(seq uint64) context.Context {
		return store.WithSpoolMark(ctx, &store.SpoolMark{WorkerID: "w-g", Seq: seq})
	}
	if _, err := th.st.AppendEvent(mark(5), store.TaskEvent{TaskID: "t-g", Kind: "log", Message: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.st.AppendEvent(mark(5), store.TaskEvent{TaskID: "t-g", Kind: "log", Message: "a"}); !errors.Is(err, store.ErrSpoolDuplicate) {
		t.Fatalf("duplicate task event: %v", err)
	}
	if err := th.st.RecordUsage(mark(4), store.UsageEvent{Provider: "p", InputTokens: 1}); !errors.Is(err, store.ErrSpoolDuplicate) {
		t.Fatalf("older usage record: %v", err)
	}
	if err := th.st.RecordUsage(mark(6), store.UsageEvent{Provider: "p", InputTokens: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.st.AppendChatEvent(mark(6), store.ChatEvent{ChatID: "x", Seq: 1, Kind: "k", JSON: "{}"}); !errors.Is(err, store.ErrSpoolDuplicate) {
		t.Fatalf("duplicate chat event: %v", err)
	}
	if err := th.st.UpsertVitals(mark(6), []store.VitalsSample{{WorkerID: "w-g", At: time.Now(), N: 1}}); !errors.Is(err, store.ErrSpoolDuplicate) {
		t.Fatalf("duplicate vitals: %v", err)
	}
	// One record may append several rows: only the first write claims it.
	m := &store.SpoolMark{WorkerID: "w-g", Seq: 7}
	mctx := store.WithSpoolMark(ctx, m)
	for i := 0; i < 2; i++ {
		if _, err := th.st.AppendEvent(mctx, store.TaskEvent{TaskID: "t-g", Kind: "log", Message: "b"}); err != nil {
			t.Fatalf("write %d of one record: %v", i, err)
		}
	}
	st, _ := th.st.GetSpoolState(ctx, "w-g")
	if st.AppliedSeq != 7 || st.Epoch != "e" {
		t.Fatalf("spool state %+v", st)
	}
	// Advancing never lowers.
	_ = th.st.AdvanceSpoolApplied(ctx, "w-g", 3)
	if st, _ := th.st.GetSpoolState(ctx, "w-g"); st.AppliedSeq != 7 {
		t.Fatalf("applied lowered to %d", st.AppliedSeq)
	}
}

// A chat whose turn still runs on the daemon is not failed on reconnect; one whose turn
// did not survive is failed only once the replay delivered every event it had.
func TestReconnectKeepsRunningChatsAndFailsAfterReplay(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	const wid = "w-chat"
	th.connectWorker(t, testWorkerInfo(wid, wid), nil, wid).close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th.h.IsWorkerConnected(wid) })
	for _, id := range []string{"chat-alive", "chat-dead"} {
		if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: id, Title: id, Backend: store.ChatBackendAgent, WorkerID: wid, Agent: "claude", Status: protocol.ChatStatusWorking}); err != nil {
			t.Fatal(err)
		}
	}
	fw, _ := th.dialSpoolWorker(t, wid, "e", 2, []protocol.ActiveChatInfo{{ChatID: "chat-alive", TurnActive: true, LastSeq: 9}})
	time.Sleep(200 * time.Millisecond)
	for _, id := range []string{"chat-alive", "chat-dead"} {
		if cs, _ := th.st.GetChatSession(ctx, id); cs.Status != protocol.ChatStatusWorking {
			t.Fatalf("%s failed before the replay finished: %s", id, cs.Status)
		}
	}
	// The dead chat's last events arrive in the replay; then the replay ends.
	fw.sendSeq(1, protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: "chat-dead", Seq: 1, Kind: protocol.EventMessageDelta, Text: "partial"})
	fw.sendSeq(2, protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: "chat-alive", Seq: 1, Kind: protocol.EventMessageDelta, Text: "still going"})
	fw.send(protocol.MsgWorkerSpoolCaughtUp, protocol.SpoolAck{Seq: 2})
	waitFor(t, 3*time.Second, "interrupted chat failed after replay", func() bool {
		cs, _ := th.st.GetChatSession(ctx, "chat-dead")
		return cs.Status == protocol.ChatStatusFailed
	})
	if cs, _ := th.st.GetChatSession(ctx, "chat-alive"); cs.Status != protocol.ChatStatusWorking {
		t.Fatalf("running chat was failed: %s", cs.Status)
	}
	evs, _ := th.st.ListChatEvents(ctx, "chat-dead", 0, 100)
	if len(evs) < 2 || evs[0].Kind != protocol.EventMessageDelta {
		t.Fatalf("replayed event must precede the failure: %+v", evs)
	}
}

// Vitals sampled while the hub slept are stored at their original time, in the tier
// that holds that time: raw while the raw tier still covers it, else hourly / daily.
func TestLateVitalsTierPlacement(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-v", "v"), nil, "w-v").close()
	now := time.Now().UTC()
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	sample := func(t time.Time, cpu float64, n int) store.VitalsSample {
		return store.VitalsSample{WorkerID: "w-v", At: t, N: n, CPU: cpu, Mem: 100, MemTotal: 1000, Load: cpu / 100, LoadMax: cpu / 100, Cause: "cpu"}
	}
	rawT, hourlyT, dailyT := at(2*time.Hour), at(26*time.Hour), at(40*24*time.Hour)
	// An hourly row already exists for hourlyT's hour (from samples before the sleep).
	hourStart := hourlyT.Truncate(time.Hour)
	if _, err := th.st.RollupVitals(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := th.st.StoreLateVitals(ctx, []store.VitalsSample{sample(hourStart.Add(time.Minute), 10, 1)}, now); err != nil {
		t.Fatal(err)
	}
	if err := th.st.StoreLateVitals(ctx, []store.VitalsSample{sample(rawT, 50, 1), sample(hourlyT, 40, 3), sample(dailyT, 70, 2)}, now); err != nil {
		t.Fatal(err)
	}
	raw, _ := th.st.ListVitals(ctx, at(3*time.Hour), now)
	if len(raw) != 1 || !raw[0].At.Equal(rawT.Truncate(store.VitalsBucket)) || raw[0].CPU != 50 {
		t.Fatalf("raw tier %+v", raw)
	}
	hourly, _ := th.st.ListVitalsRollups(ctx, store.VitalsHourly, hourStart, hourStart.Add(time.Hour))
	if len(hourly) != 1 || hourly[0].N != 4 || hourly[0].CPU.Avg != 32.5 || hourly[0].CPU.Min != 10 || hourly[0].CPU.Max != 40 {
		t.Fatalf("hourly tier %+v", hourly)
	}
	// The day holding hourlyT is complete (recomputed from hours) unless it is today.
	if day := hourlyT.Truncate(24 * time.Hour); day.Before(now.Truncate(24 * time.Hour)) {
		daily, _ := th.st.ListVitalsRollups(ctx, store.VitalsDaily, day, day.Add(24*time.Hour))
		if len(daily) != 1 || daily[0].N < 4 {
			t.Fatalf("daily roll-up of the late hour %+v", daily)
		}
	}
	dayStart := dailyT.Truncate(24 * time.Hour)
	daily, _ := th.st.ListVitalsRollups(ctx, store.VitalsDaily, dayStart, dayStart.Add(24*time.Hour))
	if len(daily) != 1 || daily[0].N != 2 || daily[0].CPU.Avg != 70 {
		t.Fatalf("daily tier %+v", daily)
	}
	// The raw sample is rolled up with its hour like any other.
	if _, err := th.st.RollupVitals(ctx, now); err != nil {
		t.Fatal(err)
	}
	h, _ := th.st.ListVitalsRollups(ctx, store.VitalsHourly, rawT.Truncate(time.Hour), rawT.Truncate(time.Hour).Add(time.Hour))
	if len(h) != 1 || h[0].CPU.Avg != 50 {
		t.Fatalf("rolled-up raw sample %+v", h)
	}
}

// A daemon whose spool holds unacked records from hub A must archive that spool instead
// of replaying it when it connects to hub B (a different hub or a reset database), then
// continue live on hub B under a fresh epoch.
func TestSpoolDoesNotReplayAcrossHubs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	thA := newTestHub(t)
	thB := newTestHub(t)
	hubIDA, err := thA.h.hubID(ctx)
	if err != nil || hubIDA == "" {
		t.Fatalf("hub A id %q: %v", hubIDA, err)
	}
	hubIDB, err := thB.h.hubID(ctx)
	if err != nil || hubIDB == "" || hubIDB == hubIDA {
		t.Fatalf("hub B id %q (hub A %q): %v", hubIDB, hubIDA, err)
	}

	const wid = "w-cross-hub"
	stateDir := t.TempDir()

	// 1. Run a real syred against hub A so its spool binds to hub A.
	ctxA, cancelA := context.WithCancel(ctx)
	cfgA := config.DefaultWorkerConfig()
	cfgA.ControllerURL = thA.wsURL("/ws/worker")
	cfgA.WorkerID = wid
	cfgA.Name = wid
	cfgA.StateDir = stateDir
	cfgA.EnableMockDriver = true
	dA := newTestDaemon(t, cfgA, drivers.DefaultRegistry, nil)
	dA.HeartbeatInterval = time.Hour
	dA.FactsInterval = time.Hour
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		_ = dA.Run(ctxA)
	}()
	// On failure, stop syred before its state dir is removed (Windows can't delete open files).
	t.Cleanup(func() {
		cancelA()
		<-doneA
	})
	waitFor(t, 5*time.Second, "worker connected to hub A", func() bool {
		return thA.h.IsWorkerConnected(wid)
	})
	spoolPath := filepath.Join(stateDir, "spool", wid)
	// syred binds its spool to the hub when it handles worker.spool.resume, before it sends
	// any spooled record, so a record applied by hub A means the bind is done. (Polling
	// spool.json instead keeps it open on Windows, where that fails syred's rename of it
	// and so the bind itself.) The bound spool is checked once syred has stopped.
	waitFor(t, 10*time.Second, "hub A applied a spooled record", func() bool {
		return appliedSeq(thA, wid) > 0
	})
	cancelA()
	<-doneA

	// 2. Append unacked records produced for hub A while disconnected.
	sp, err := spool.Open(spool.Options{Dir: spoolPath, SyncEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	if sp.HubID() != hubIDA {
		sp.Close()
		t.Fatalf("spool hub id %q, want %q", sp.HubID(), hubIDA)
	}
	oldEpoch := sp.Epoch()
	rawEv, err := protocol.NewEnvelope(protocol.MsgTaskEvent, "", protocol.TaskEventPayload{
		TaskID: "task-from-a", Kind: "log", Message: "secret from hub A",
	})
	if err != nil {
		sp.Close()
		t.Fatal(err)
	}
	if _, err := sp.Append(spool.ClassTaskEvent, "", rawEv); err != nil {
		sp.Close()
		t.Fatal(err)
	}
	if err := sp.Close(); err != nil {
		t.Fatal(err)
	}

	// Seed the same worker and task id in hub B so that if anything from A were replayed,
	// hub B would store it.
	if err := thB.st.UpsertWorker(ctx, store.Worker{ID: wid, Name: wid, Status: "offline"}); err != nil {
		t.Fatal(err)
	}
	seedRunningTask(t, thB, "task-from-a", wid, protocol.OrphanPolicyFail)

	// 3. Start syred with the same stateDir pointing at hub B.
	ctxB, cancelB := context.WithCancel(ctx)
	cfgB := config.DefaultWorkerConfig()
	cfgB.ControllerURL = thB.wsURL("/ws/worker")
	cfgB.WorkerID = wid
	cfgB.Name = wid
	cfgB.StateDir = stateDir
	cfgB.EnableMockDriver = true
	dB := newTestDaemon(t, cfgB, drivers.DefaultRegistry, nil)
	dB.HeartbeatInterval = 50 * time.Millisecond
	dB.FactsInterval = time.Hour
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		_ = dB.Run(ctxB)
	}()
	defer func() {
		cancelB()
		<-doneB
	}()

	waitFor(t, 5*time.Second, "worker connected to hub B", func() bool {
		return thB.h.IsWorkerConnected(wid)
	})
	// On timeout, say which condition was missing (no new epoch adopted vs. no live
	// record applied).
	var last string
	deadline := time.Now().Add(minWait)
	for {
		thB.h.spoolMu.Lock()
		ws := thB.h.spools[wid]
		thB.h.spoolMu.Unlock()
		ok := false
		if ws == nil {
			last = "no spool state for the worker on hub B"
		} else {
			ws.mu.Lock()
			last = fmt.Sprintf("epoch=%q (old %q) applied=%d", ws.epoch, oldEpoch, ws.applied)
			ok = ws.epoch != "" && ws.epoch != oldEpoch && ws.applied > 0
			ws.mu.Unlock()
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for hub B to adopt the new epoch and apply a live record: %s", last)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Nothing from hub A's spool may appear in hub B.
	evs, err := thB.st.ListEvents(ctx, "task-from-a", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if strings.Contains(ev.Message, "secret from hub A") {
			t.Fatalf("hub A record leaked into hub B: %+v", ev)
		}
	}

	// The old spool was deleted (nothing is kept beside the active spool), and the
	// active spool is bound to hub B.
	entries, err := os.ReadDir(filepath.Join(stateDir, "spool"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(spoolPath) {
		t.Fatalf("expected only the active spool in %s, entries: %v", filepath.Join(stateDir, "spool"), entries)
	}
	rawMeta, err := os.ReadFile(filepath.Join(spoolPath, "spool.json"))
	if err != nil || !strings.Contains(string(rawMeta), hubIDB) {
		t.Fatalf("active spool.json not bound to hub B %q: %s (%v)", hubIDB, rawMeta, err)
	}
}

// An answer to a chat's own prompt given while its machine was away is sent to the
// machine when it reconnects with the chat's turn still running.
func TestReconnectForwardsUndeliveredElicitationAnswer(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	const wid, chatID = "w-elicit", "chat-elicit"
	th.connectWorker(t, testWorkerInfo(wid, wid), nil, wid).close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th.h.IsWorkerConnected(wid) })
	if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: chatID, Title: chatID, Backend: store.ChatBackendAgent, WorkerID: wid, Agent: "claude", Status: protocol.ChatStatusAwaitingDecision}); err != nil {
		t.Fatal(err)
	}
	cs, _ := th.st.GetChatSession(ctx, chatID)
	qid := th.h.questions.ForElicitation(ctx, cs, &protocol.AgentElicitation{
		ID: "el-1", Kind: protocol.ElicitQuestion, Title: "Which database?",
		Options: []protocol.AgentElicitationOption{{ID: "pg", Label: "Postgres"}, {ID: "lite", Label: "SQLite"}},
	})
	if qid == "" {
		t.Fatal("no question for the elicitation")
	}
	if _, err := th.h.questions.Answer(cause.With(ctx, store.Cause{Actor: store.ActorUser}), qid, question.AnswerInput{OptionID: "lite"}); err != nil {
		t.Fatal(err)
	}
	if q, _ := th.st.GetQuestion(ctx, qid); q.Answer == nil || q.Answer.DeliveredAt != nil {
		t.Fatalf("answer must be undelivered while the machine is away: %+v", q.Answer)
	}
	fw, _ := th.dialSpoolWorker(t, wid, "e", 0, []protocol.ActiveChatInfo{{ChatID: chatID, TurnActive: true}})
	fw.send(protocol.MsgWorkerSpoolCaughtUp, protocol.SpoolAck{Seq: 0})
	r, err := protocol.DecodePayload[protocol.AgentChatRespond](fw.expect(protocol.MsgAgentChatRespond, 3*time.Second))
	if err != nil || r.ChatID != chatID || r.ElicitationID != "el-1" || r.OptionID != "lite" {
		t.Fatalf("forwarded %+v (err %v)", r, err)
	}
	waitFor(t, 3*time.Second, "answer delivered", func() bool {
		q, _ := th.st.GetQuestion(ctx, qid)
		return q.Answer != nil && q.Answer.DeliveredAt != nil && q.Answer.Delivery == store.DeliveryWorker
	})
}
