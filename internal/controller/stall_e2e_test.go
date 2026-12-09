package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// Stall handling end to end (docs/design/stall-handling.md): a real syred with the mock
// engine, whose stall directives run real processes, so the CPU and I/O syred samples
// are a real command's. The ladder runs in seconds (Hub.Stall).

// startStallDaemon boots a real syred (mock engine) that reports progress often.
func startStallDaemon(t *testing.T, cs *chatServer, workerID, root string) *worker.Daemon {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID = workerID
	wCfg.Name = workerID
	wCfg.HostGroup = workerID
	wCfg.EnableMockDriver = true
	if root != "" {
		wCfg.AllowedRoots = []string{root}
	}
	d := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	// Fast enough for a ladder of seconds, and slow enough that a loaded hub keeps up: it
	// reads a link's frames in order, so heartbeats it falls behind on delay the agent's
	// relayed MCP calls queued after them.
	d.HeartbeatInterval = time.Second
	d.ShellInterval = 500 * time.Millisecond
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitFor(t, 10*time.Second, "mock chat account", func() bool {
		views, _ := cs.h.agentAccountViews(ctx)
		for _, v := range views {
			if v.Agent == "mock" && v.ChatSupported && v.WorkerID == workerID {
				return true
			}
		}
		return false
	})
	return d
}

// setStallTimings sets the ladder (seconds), also while sweeps run.
func (h *Hub) setStallTimings(tm StallTimings) {
	h.stalls.mu.Lock()
	h.stalls.timings = tm
	h.stalls.mu.Unlock()
}

// stallClock is the stall monitor's clock in a test: the wall clock moved ahead by what
// the test skipped.
type stallClock struct{ skew atomic.Int64 }

func (c *stallClock) now() time.Time { return time.Now().Add(time.Duration(c.skew.Load())) }

// quietFor plays d of silence without waiting it out: the clock moves ahead a step at a
// time, each a ladder step long, and the monitor sweeps after each.
func (c *stallClock) quietFor(cs *chatServer, d, step time.Duration) {
	for skipped := time.Duration(0); skipped < d; skipped += step {
		c.skew.Add(int64(step))
		cs.h.stallSweep(context.Background())
	}
}

// runStallLadder sets a ladder in seconds and sweeps it until the test ends; the
// monitor reads the returned clock.
func runStallLadder(t *testing.T, cs *chatServer, tm StallTimings) *stallClock {
	t.Helper()
	clock := &stallClock{}
	cs.h.stalls.mu.Lock() // the hub's own sweeps read stallNow after taking this lock
	cs.h.stallNow = clock.now
	cs.h.stalls.timings = tm
	cs.h.stalls.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				cs.h.stallSweep(ctx)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return clock
}

func (cs *chatServer) stallView(chatID string) protocol.SessionStall {
	cs.h.stalls.mu.Lock()
	defer cs.h.stalls.mu.Unlock()
	if r := cs.h.stalls.recs[chatID]; r != nil {
		return r.doc.View
	}
	return protocol.SessionStall{}
}

// chatTexts returns the chat's events of kind with their text.
func (cs *chatServer) chatTexts(t *testing.T, chatID string, kind protocol.ChatEventKind) []string {
	t.Helper()
	evs, err := cs.st.ListChatEvents(context.Background(), chatID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != kind {
			continue
		}
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil {
			out = append(out, ev.Text)
		}
	}
	return out
}

func hasText(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (cs *chatServer) audits(t *testing.T, action string) []store.AuditEvent {
	t.Helper()
	rows, err := cs.st.ListAudit(context.Background(), store.AuditFilter{Action: action, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// ladderTrail lists the stall steps taken so far, oldest first: a count that is off says
// which step, on which task, at what time.
// stallState describes a chat's stall record, ladder trail and events, for a failure.
func (cs *chatServer) stallState(t *testing.T, chatID string) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "stall %+v\nladder:%s\nevents:", cs.stallView(chatID), cs.ladderTrail(t))
	evs, _ := cs.st.ListChatEvents(context.Background(), chatID, 0, 500)
	for _, e := range evs {
		fmt.Fprintf(&b, "\n  %d %s %.2000s", e.Seq, e.Kind, e.JSON)
	}
	return b.String()
}

func (cs *chatServer) ladderTrail(t *testing.T) string {
	t.Helper()
	var rows []store.AuditEvent
	for _, a := range []string{AuditStallNote, AuditStallInterrupt, AuditStallOrchestrator, AuditStallEnd, AuditStallWait} {
		rows = append(rows, cs.audits(t, a)...)
	}
	slices.SortFunc(rows, func(a, b store.AuditEvent) int { return cmp.Compare(a.ID, b.ID) })
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "\n  %s %s task %s: %s", r.CreatedAt.Format("15:04:05.000"), r.Action, r.TaskSID, r.Message)
	}
	return b.String()
}

func mockAccountID(t *testing.T, cs *chatServer, workerID string) string {
	t.Helper()
	views, _ := cs.h.agentAccountViews(context.Background())
	for _, v := range views {
		if v.Agent == "mock" && v.WorkerID == workerID {
			return v.ID
		}
	}
	t.Fatal("no mock account")
	return ""
}

// A user's chat ends its turn leaving a background job that shows nothing: after the
// quiet window Syre sends one note as a new message, and the session acts (stops it).
func TestStallE2EBackgroundJobAfterTurnEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	startStallDaemon(t, cs, "w-stall-job", "")
	runStallLadder(t, cs, StallTimings{Quiet: 3 * time.Second, Interrupt: 30 * time.Second, SecondNote: time.Minute, ThirdNote: time.Minute})
	chat := cs.createChat(t, map[string]any{"worker_id": "w-stall-job", "agent": "mock", "account_id": mockAccountID(t, cs, "w-stall-job"), "cwd": t.TempDir()})
	cs.send(t, chat, "run the e2e suite in the background LEAVE_SILENT_JOB")

	waitFor(t, 20*time.Second, "between turns with an unfinished job", func() bool {
		v := cs.stallView(chat.ID)
		return v.Shape == protocol.StallBetweenTurns && v.Subject != ""
	})
	waitFor(t, 30*time.Second, "the note as a new message", func() bool {
		return hasText(cs.chatTexts(t, chat.ID, protocol.EventUserMessage), "[Syre] No progress for")
	})
	if v := cs.stallView(chat.ID); v.Automatic {
		t.Fatalf("a user's chat counted as automatic: %+v", v)
	}
	waitFor(t, 20*time.Second, "the session acts on it", func() bool {
		return hasText(cs.chatTexts(t, chat.ID, protocol.EventMessage), "Stopped the stuck job.")
	})
	waitFor(t, 20*time.Second, "nothing left running: it waits for the user", func() bool {
		return cs.stallView(chat.ID).State == protocol.StallWaitingUser
	})
	if v := cs.stallView(chat.ID); v.Notes != 0 || !v.InterruptedAt.IsZero() || !v.StalledAt.IsZero() {
		t.Fatalf("after the session acted: %+v", v)
	}
	notes := cs.audits(t, AuditStallNote)
	if len(notes) != 1 || !strings.Contains(notes[0].MetaJSON, "new_turn") {
		t.Fatalf("note audits = %+v", notes)
	}
}

// stallIssue creates a ready mock issue with body text and a git-backed repo binding.
func stallIssue(t *testing.T, cs *chatServer, root, title, body string) store.Issue {
	t.Helper()
	ctx := context.Background()
	origin := filepath.Join(t.TempDir(), "origin")
	initTestGitRepo(t, origin, "main")
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Stall " + title, Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "stallrepo", RemoteURL: origin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title, Body: body,
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID, BaseBranch: "main", TargetBranch: "feat/stall"}); err != nil {
		t.Fatal(err)
	}
	return tk
}

// issueChat returns the chat of the issue's current lease.
func (cs *chatServer) issueChat(t *testing.T, issueID string) (store.ChatSession, bool) {
	t.Helper()
	tk, err := cs.st.GetIssue(context.Background(), issueID)
	if err != nil || tk.Lease == nil || tk.Lease.TaskID == "" {
		return store.ChatSession{}, false
	}
	c, err := cs.st.GetChatSessionByTaskID(context.Background(), tk.Lease.TaskID)
	return c, err == nil
}

// An issue run blocks in a foreground command that shows no CPU, no I/O and no output:
// the note steered into the turn is never heard (the agent waits on the command), so at
// the interrupt threshold Syre interrupts the turn and sends the note as a new turn. The
// run goes on (it is not canceled) and finishes.
func TestStallE2EInertCommandIsInterrupted(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	root := t.TempDir()
	startStallDaemon(t, cs, "w-stall-inert", root)
	runStallLadder(t, cs, StallTimings{Quiet: 3 * time.Second, Interrupt: 6 * time.Second, SecondNote: time.Minute, ThirdNote: time.Minute})
	tk := stallIssue(t, cs, root, "Inert command", "Run the integration suite. HANG_INERT")
	cs.h.SchedulePending(context.Background())

	var chat store.ChatSession
	waitFor(t, 20*time.Second, "the issue run's chat", func() bool {
		var ok bool
		chat, ok = cs.issueChat(t, tk.ID)
		return ok
	})
	waitFor(t, 30*time.Second, "the foreground command classified inert", func() bool {
		return cs.stallView(chat.ID).CommandState == protocol.CommandInert
	})
	waitFor(t, 30*time.Second, "the interrupt", func() bool { return len(cs.audits(t, AuditStallInterrupt)) == 1 })
	waitFor(t, 20*time.Second, "the note as a new turn", func() bool {
		return hasText(cs.chatTexts(t, chat.ID, protocol.EventUserMessage), "Syre interrupted your turn")
	})
	if !hasText(cs.chatTexts(t, chat.ID, protocol.EventSyreNote), "[Syre] No progress for") {
		t.Fatal("the first note was not steered into the turn")
	}
	waitFor(t, 30*time.Second, "the run finishes normally", func() bool {
		cur, _ := cs.st.GetIssue(context.Background(), tk.ID)
		return cur.Status == store.IssueStatusReview
	})
	if n := len(cs.audits(t, AuditStallInterrupt)); n != 1 {
		t.Fatalf("%d interrupts:%s", n, cs.ladderTrail(t))
	}
	if n := len(cs.audits(t, AuditStallEnd)); n != 0 {
		t.Fatalf("%d stalled endings", n)
	}
}

// An issue run declares a CI wait with wait_for and ends its turn: the run stays open
// (lease kept), nothing prods it before its deadline though it is quiet far longer than
// the quiet window, and Syre wakes it when the checks finish.
func TestStallE2EDeclaredCIWaitIsNotProdded(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ff := &fakeForge{pr: &forge.PR{Number: 12, State: forge.PROpen, Checks: forge.ChecksPending}}
	cs.h.SetForge(ff)
	cs.h.stallCIPoll = 200 * time.Millisecond
	root := t.TempDir()
	startStallDaemon(t, cs, "w-stall-ci", root)
	// No step fires before the wait is declared, however long the run takes to get there
	// (an MCP call on a loaded machine can take seconds): the claim is about the ladder
	// during the declared wait, which runs in seconds from then on.
	clock := runStallLadder(t, cs, StallTimings{Quiet: time.Hour, Interrupt: time.Hour, SecondNote: time.Hour, ThirdNote: time.Hour, Orchestrator: time.Hour, End: time.Hour})
	tk := stallIssue(t, cs, root, "Wait for CI", "Push and wait for CI. DECLARE_WAIT_CI")
	cs.h.SchedulePending(context.Background())

	var chat store.ChatSession
	waitFor(t, 20*time.Second, "the issue run's chat", func() bool {
		var ok bool
		chat, ok = cs.issueChat(t, tk.ID)
		return ok
	})
	waitForState(t, 60*time.Second, "the declared wait", func() bool {
		v := cs.stallView(chat.ID)
		return v.Wait != nil && v.Wait.Kind == protocol.WaitFor && v.State == protocol.StallDeclared
	}, func() string { return cs.stallState(t, chat.ID) })
	if v := cs.stallView(chat.ID); v.Wait.Label() != "CI checks of PR 12" || v.Wait.Until.Sub(v.Wait.DeclaredAt) != 2*time.Hour {
		t.Fatalf("wait = %+v", v.Wait)
	}
	// The run ends its turn before the quiet starts: checks that finish while the turn
	// still runs are steered into it as a note, not sent as the wake this test is about.
	waitFor(t, 30*time.Second, "the declaring turn ends", func() bool {
		return len(cs.chatTexts(t, chat.ID, protocol.EventTurnEnd)) == 1
	})
	cs.h.setStallTimings(StallTimings{Quiet: 2 * time.Second, Interrupt: 4 * time.Second, SecondNote: 2 * time.Second, ThirdNote: 2 * time.Second, Orchestrator: 2 * time.Second, End: 2 * time.Second})
	// Quiet well past every threshold of the ladder: no note, no interrupt, the run open.
	clock.quietFor(cs, time.Minute, 2*time.Second)
	if n := len(cs.audits(t, AuditStallNote)) + len(cs.audits(t, AuditStallInterrupt)) + len(cs.audits(t, AuditStallOrchestrator)); n != 0 {
		t.Fatalf("%d ladder actions during a declared wait:%s", n, cs.ladderTrail(t))
	}
	cur, _ := cs.st.GetIssue(context.Background(), tk.ID)
	if cur.Status != store.IssueStatusRunning || cur.Lease == nil {
		t.Fatalf("the run did not stay open: %s lease %+v", cur.Status, cur.Lease)
	}
	ff.mu.Lock()
	ff.pr.Checks = forge.ChecksPassed
	ff.mu.Unlock()
	waitFor(t, 20*time.Second, "the wake message", func() bool {
		return hasText(cs.chatTexts(t, chat.ID, protocol.EventUserMessage), "wait_for: CI checks of PR 12 met")
	})
	waitFor(t, 20*time.Second, "the woken run finishes", func() bool {
		cur, _ := cs.st.GetIssue(context.Background(), tk.ID)
		return cur.Status == store.IssueStatusReview
	})
	// The wake is audited after it is delivered, so the woken run may finish first.
	waitFor(t, 10*time.Second, "the wake audited", func() bool { return len(cs.audits(t, AuditStallWaitResolved)) > 0 })
	if len(cs.audits(t, AuditStallWait)) != 1 || len(cs.audits(t, AuditStallWaitResolved)) != 1 {
		t.Fatalf("the wait and its resolution must be audited once each:%s", cs.ladderTrail(t))
	}
}

// An issue run polls something that never answers (I/O, no CPU, no output): never
// interrupted; three unanswered notes wake the Orchestrator once; then the hub ends the
// attempt as stalled through the normal end-of-run path, the retry policy retries it,
// and the retry's dispatch packet says what stalled the first attempt.
func TestStallE2EAutomaticRunStalledAndRetriedWithLesson(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	root := t.TempDir()
	startStallDaemon(t, cs, "w-stall-end", root)
	runStallLadder(t, cs, StallTimings{Quiet: 2 * time.Second, Interrupt: 4 * time.Second, SecondNote: time.Second, ThirdNote: time.Second, Orchestrator: time.Second, End: time.Second})
	tk := stallIssue(t, cs, root, "Poll forever", "Wait for the remote deploy. HANG_POLLING")
	ctx := context.Background()
	cs.h.SchedulePending(ctx)

	var chat store.ChatSession
	waitFor(t, 20*time.Second, "the issue run's chat", func() bool {
		var ok bool
		chat, ok = cs.issueChat(t, tk.ID)
		return ok
	})
	firstTask := chat.TaskID
	waitFor(t, 30*time.Second, "the polling command", func() bool {
		return cs.stallView(chat.ID).CommandState == protocol.CommandPolling
	})
	waitFor(t, 60*time.Second, "the attempt ended as stalled", func() bool {
		rows, _ := cs.st.ListAttempts(ctx, tk.ID, "")
		return len(rows) > 0 && rows[0].FailureCategory == protocol.ErrKindStalled
	})
	if n := len(cs.audits(t, AuditStallInterrupt)); n != 0 {
		t.Fatalf("a polling command was interrupted (%d):%s", n, cs.ladderTrail(t))
	}
	if n := len(cs.audits(t, AuditStallOrchestrator)); n != 1 {
		t.Fatalf("Orchestrator woken %d times, want once:%s", n, cs.ladderTrail(t))
	}
	if n := len(cs.audits(t, AuditStallNote)); n != 3 {
		t.Fatalf("%d notes, want 3:%s", n, cs.ladderTrail(t))
	}
	rows, _ := cs.st.ListAttempts(ctx, tk.ID, "")
	if a := rows[0]; a.Status != store.AttemptFailed || !strings.Contains(a.Detail, "Stalled: no progress") || !strings.Contains(a.Detail, pollingCommand()) {
		t.Fatalf("attempt 1 = %+v", a)
	}
	// The normal end: the first task failed, its chat failed and closed, the lease moved
	// to the retry (the retry policy runs stalled once more).
	waitFor(t, 10*time.Second, "the first task failed", func() bool {
		return mustTask(t, cs.st, firstTask).Status == protocol.TaskStatusFailed
	})
	waitFor(t, 10*time.Second, "the first chat failed", func() bool {
		c, err := cs.st.GetChatSession(ctx, chat.ID)
		return err == nil && c.Status != protocol.ChatStatusWorking && c.Status != protocol.ChatStatusStarting
	})
	waitFor(t, 20*time.Second, "the retry runs with the lesson", func() bool {
		cur, _ := cs.st.GetIssue(ctx, tk.ID)
		if cur.Attempt != 2 || cur.Lease == nil || cur.Lease.TaskID == firstTask {
			return false
		}
		c, err := cs.st.GetChatSessionByTaskID(ctx, cur.Lease.TaskID)
		return err == nil && hasText(cs.chatTexts(t, c.ID, protocol.EventUserMessage), "previous attempt: Stalled: no progress")
	})
	if pulses := cs.pulseTriggers(t, protocol.PulseTriggerStalledSession); len(pulses) != 1 || !strings.Contains(pulses[0], "3 notes") {
		t.Fatalf("stalled_session pulses = %v", pulses)
	}
	if _, err := cs.h.CancelIssue(ctx, tk.ID, "test done"); err != nil {
		t.Fatal(err)
	}
}

// pollingCommand is a word of the mock's polling command (mock_stall_*.go).
func pollingCommand() string {
	if runtime.GOOS == "windows" {
		return "ping -n 3600"
	}
	return "/proc/self/stat"
}

// pulseTriggers returns the summaries of the recorded pulse triggers of kind.
func (cs *chatServer) pulseTriggers(t *testing.T, kind string) []string {
	t.Helper()
	evs, err := cs.st.ListFleetEvents(context.Background(), store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Action == kind {
			out = append(out, e.Summary)
		}
	}
	return out
}

// A user's chat answers the note by declaring its wait with waiting_on: no more notes
// before the deadline, and the card shows the declared wait.
func TestStallE2ESessionDeclaresAfterNote(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	startStallDaemon(t, cs, "w-stall-decl", "")
	// The first note is about the silent job, so the ladder runs in seconds only once the
	// hub has the heartbeat that reports it: a note judged before that says the session
	// runs nothing, and the job's report then restarts the ladder. The second note waits
	// until the session has answered the first (its waiting_on call can take seconds on a
	// loaded machine); from the declaration on, the ladder's notes run in seconds, and
	// none goes out during the declared wait.
	clock := runStallLadder(t, cs, StallTimings{Quiet: time.Hour, SecondNote: time.Hour, ThirdNote: time.Hour})
	chat := cs.createChat(t, map[string]any{"worker_id": "w-stall-decl", "agent": "mock", "account_id": mockAccountID(t, cs, "w-stall-decl"), "cwd": t.TempDir()})
	cs.send(t, chat, "deploy and watch it LEAVE_SILENT_JOB DECLARE_ON_PROD")
	waitFor(t, 30*time.Second, "the silent job reported", func() bool {
		cs.h.stalls.mu.Lock()
		defer cs.h.stalls.mu.Unlock()
		r := cs.h.stalls.recs[chat.ID]
		return r != nil && slices.ContainsFunc(r.progress.Jobs, unfinishedJob)
	})
	cs.h.setStallTimings(StallTimings{Quiet: 2 * time.Second, SecondNote: time.Hour, ThirdNote: time.Hour})
	waitForState(t, 60*time.Second, "the declared wait", func() bool {
		v := cs.stallView(chat.ID)
		return v.State == protocol.StallDeclared && v.Wait != nil && v.Wait.Kind == protocol.WaitingOn
	}, func() string { return cs.stallState(t, chat.ID) })
	if w := cs.stallView(chat.ID).Wait; w.Label() != "the release build" || w.Until.Sub(w.DeclaredAt) != time.Hour {
		t.Fatalf("wait = %+v", w)
	}
	cs.h.setStallTimings(StallTimings{Quiet: 2 * time.Second, SecondNote: 2 * time.Second, ThirdNote: 2 * time.Second})
	clock.quietFor(cs, time.Minute, 2*time.Second)
	if n := len(cs.audits(t, AuditStallNote)); n != 1 {
		t.Fatalf("%d notes, want 1 (none during the declared wait):%s", n, cs.ladderTrail(t))
	}
}
