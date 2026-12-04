package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// directTicketHarness is a hub with one fake worker and a project, for direct sessions
// on tickets (SYR-80X5C).
type directTicketHarness struct {
	cs    *chatServer
	fw    *fakeWorker
	proj  store.Project
	repos []store.Repo
}

func newDirectTicketHarness(t *testing.T) *directTicketHarness {
	t.Helper()
	cs := newChatServer(t)
	fw := cs.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	proj, repos := newTaskProject(t, cs.st)
	return &directTicketHarness{cs: cs, fw: fw, proj: proj, repos: repos}
}

// start starts a direct terminal session from the New session dialog: on a new task
// when title is set, else on ticketID.
func (d *directTicketHarness) start(t *testing.T, title, ticketID string) DispatchResult {
	t.Helper()
	body := map[string]any{
		"worker_selector": map[string]any{"worker_id": "w-1"},
		"project_id":      d.proj.ID,
		"repo_id":         d.repos[0].ID,
		"session_kind":    "terminal",
		"agent":           "shell",
		"repo_path":       "/work/syre",
		"mode":            "interactive",
		"origin":          "direct",
	}
	if title != "" {
		body["new_task"] = map[string]any{"title": title}
	} else {
		body["ticket_id"] = ticketID
	}
	code, raw := d.cs.api(t, http.MethodPost, "/api/sessions", body)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/sessions: %d %s", code, raw)
	}
	var res DispatchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.TicketID == "" {
		t.Fatalf("dispatch result has no ticket: %s", raw)
	}
	return res
}

// end reports the session's end from the worker, as syred does when its process exits,
// and waits until the hub has handled it (ticket included: waiters wake after that).
func (d *directTicketHarness) end(t *testing.T, taskID, status string, exit int, git *protocol.GitSummary) {
	t.Helper()
	done, cancel := d.cs.h.WaitForTask(taskID)
	defer cancel()
	d.fw.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: taskID, Status: status, ExitCode: &exit, GitSummary: git})
	select {
	case got := <-done:
		if got.Status != status {
			t.Fatalf("task ended %s, want %s", got.Status, status)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("task %s: no %s within 5s", taskID, status)
	}
}

func (d *directTicketHarness) ticket(t *testing.T, id string) store.Ticket {
	t.Helper()
	tk, err := d.cs.st.GetTicket(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func (d *directTicketHarness) wantStatus(t *testing.T, id, want string) store.Ticket {
	t.Helper()
	tk := d.ticket(t, id)
	if tk.Status != want {
		t.Fatalf("ticket %s is %s, want %s", tk.SID, tk.Status, want)
	}
	return tk
}

// lastComment is the newest comment on the ticket ("" when none).
func (d *directTicketHarness) lastComment(t *testing.T, id string) string {
	t.Helper()
	cms, err := d.cs.st.ListTicketComments(context.Background(), id)
	if err != nil || len(cms) == 0 {
		return ""
	}
	return cms[len(cms)-1].Body
}

var someChanges = &protocol.GitSummary{Commits: []string{"abc123 Speed up the board"}, DiffStat: "2 files changed, 10 insertions(+)"}

func TestDirectTicketSessionWithChangesMovesToReview(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	res := d.start(t, "Speed up the board load", "")
	d.wantStatus(t, res.TicketID, store.TicketStatusRunning)
	if from := mustTask(t, d.cs.st, res.TaskID).TicketFrom; from != store.TicketStatusBacklog {
		t.Fatalf("task ticket_from = %q, want backlog", from)
	}

	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, res.TicketID, store.TicketStatusReview)
	if c := d.lastComment(t, res.TicketID); !strings.Contains(c, "with changes to review") || !strings.Contains(c, "moved to review") {
		t.Fatalf("comment %q: want it to say why", c)
	}
}

func TestDirectTicketSessionWithoutChangesGoesBackToBacklog(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	res := d.start(t, "Look into the flaky test", "")

	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, &protocol.GitSummary{BaseSHA: "a", HeadSHA: "a"})
	d.wantStatus(t, res.TicketID, store.TicketStatusBacklog)
	if c := d.lastComment(t, res.TicketID); !strings.Contains(c, "without changes") || !strings.Contains(c, "moved to backlog") {
		t.Fatalf("comment %q: want it to say why", c)
	}
}

// An interactive session's exit code is no verdict on the ticket: never failed, but
// needs you so it shows.
func TestDirectTicketSessionFailedWithoutChangesAwaitingDecision(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	res := d.start(t, "Try the thing", "")

	d.end(t, res.TaskID, protocol.TaskStatusFailed, 2, nil)
	d.wantStatus(t, res.TicketID, store.TicketStatusAwaitingDecision)
	if c := d.lastComment(t, res.TicketID); !strings.Contains(c, "failed (exit 2)") || !strings.Contains(c, "moved to awaiting_decision") {
		t.Fatalf("comment %q: want it to say how it ended", c)
	}
}

// Changes are reviewed however the session ended.
func TestDirectTicketSessionFailedWithChangesMovesToReview(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	res := d.start(t, "Try the thing", "")
	d.end(t, res.TaskID, protocol.TaskStatusFailed, 1, &protocol.GitSummary{DirtyFiles: []string{"main.go"}})
	d.wantStatus(t, res.TicketID, store.TicketStatusReview)
}

func TestDirectTicketSessionCanceledGoesBackWhereItCameFrom(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	ctx := context.Background()

	// A new task: back to the backlog.
	res := d.start(t, "Never mind", "")
	d.end(t, res.TaskID, protocol.TaskStatusCanceled, -1, nil)
	d.wantStatus(t, res.TicketID, store.TicketStatusBacklog)
	if c := d.lastComment(t, res.TicketID); !strings.Contains(c, "was stopped") {
		t.Fatalf("comment %q: want it to say the session was stopped", c)
	}

	// An existing ready ticket: running while the session lasts, then ready again.
	tk, err := d.cs.st.CreateTicket(ctx, store.Ticket{ProjectID: d.proj.ID, Kind: store.TicketKindFeature, Title: "Ready one", Status: store.TicketStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	res = d.start(t, "", tk.ID)
	d.wantStatus(t, tk.ID, store.TicketStatusRunning)
	d.end(t, res.TaskID, protocol.TaskStatusCanceled, -1, nil)
	d.wantStatus(t, tk.ID, store.TicketStatusReady)
}

// Reopening a ticket in review: running again while the new session lasts, back to
// review when it ends, with or without new changes.
func TestDirectTicketSessionReopenedFromReview(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	first := d.start(t, "Speed up the board load", "")
	d.end(t, first.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, first.TicketID, store.TicketStatusReview)

	again := d.start(t, "", first.TicketID)
	d.wantStatus(t, first.TicketID, store.TicketStatusRunning)
	if from := mustTask(t, d.cs.st, again.TaskID).TicketFrom; from != store.TicketStatusReview {
		t.Fatalf("task ticket_from = %q, want review", from)
	}
	d.end(t, again.TaskID, protocol.TaskStatusCompleted, 0, nil)
	d.wantStatus(t, first.TicketID, store.TicketStatusReview)
}

// Two sessions on one ticket: the ticket moves when the last one ends, and the changes
// of either count.
func TestDirectTicketSessionWaitsForTheLastSession(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	first := d.start(t, "Pair on it", "")
	second := d.start(t, "", first.TicketID) // already running: joins, remembers nothing
	if from := mustTask(t, d.cs.st, second.TaskID).TicketFrom; from != "" {
		t.Fatalf("joining session ticket_from = %q, want empty", from)
	}

	d.end(t, second.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, first.TicketID, store.TicketStatusRunning)
	d.end(t, first.TaskID, protocol.TaskStatusCompleted, 0, nil)
	d.wantStatus(t, first.TicketID, store.TicketStatusReview)
}

// What the user or autopilot did meanwhile wins: a ticket moved off running, or one that
// holds a lease, is left alone.
func TestDirectTicketSessionLeavesMovedOrLeasedTickets(t *testing.T) {
	t.Parallel()
	d := newDirectTicketHarness(t)
	ctx := context.Background()

	res := d.start(t, "Done by hand", "")
	tk := d.ticket(t, res.TicketID)
	tk.Status = store.TicketStatusDone
	if _, err := d.cs.st.UpdateTicket(ctx, tk); err != nil {
		t.Fatal(err)
	}
	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, res.TicketID, store.TicketStatusDone)

	leased, err := d.cs.st.CreateTicket(ctx, store.Ticket{ProjectID: d.proj.ID, Kind: store.TicketKindFeature, Title: "Autopilot's", Status: store.TicketStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: leased.ID, RepoID: d.repos[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.cs.st.ClaimTicket(ctx, leased.ID, "w-1", "t-autopilot", time.Now(), time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	res = d.start(t, "", leased.ID)
	d.wantStatus(t, leased.ID, store.TicketStatusRunning) // the claim's, not the session's
	if from := mustTask(t, d.cs.st, res.TaskID).TicketFrom; from != "" {
		t.Fatalf("session on a leased ticket ticket_from = %q, want empty", from)
	}
	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	tk = d.wantStatus(t, leased.ID, store.TicketStatusRunning)
	if tk.Lease == nil {
		t.Fatal("the lease was dropped")
	}
}
