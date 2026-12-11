package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/store"
)

func TestBatchBarrierCoalescesCompletionsAndNeverHidesFailures(t *testing.T) {
	var reg batchBarrierRegistry
	bid := reg.Register("chat-orch", []batchItemRef{
		{TaskID: "t-1", IssueID: "i-1"},
		{TaskID: "t-2", IssueID: "i-2"},
		{TaskID: "t-3", IssueID: "i-3"},
	})
	if bid == "" {
		t.Fatal("expected non-empty batch id")
	}

	// 1st completion: suppressed, no batch completion yet.
	sup, comp := reg.OnItemDone("t-1", "i-1", "SYR-1", "fixed auth")
	if !sup || comp != nil {
		t.Fatalf("item 1: sup=%v comp=%+v, want sup=true comp=nil", sup, comp)
	}

	// Failure on item 2: never suppressed, reports batch progress.
	note := reg.OnItemAttention("t-2", "i-2", true)
	if !strings.Contains(note, bid) || !strings.Contains(note, "1/3 done") || !strings.Contains(note, "1 failed") {
		t.Fatalf("attention note = %q, want batch progress", note)
	}

	// 2nd completion (retried item 2): suppressed.
	sup, comp = reg.OnItemDone("t-2", "i-2", "SYR-2", "retry passed")
	if !sup || comp != nil {
		t.Fatalf("item 2: sup=%v comp=%+v, want sup=true comp=nil", sup, comp)
	}

	// 3rd completion: suppressed individual pulse, emits ONE batch completion!
	sup, comp = reg.OnItemDone("t-3", "i-3", "SYR-3", "mac build green")
	if !sup || comp == nil {
		t.Fatalf("item 3: sup=%v comp=%+v, want sup=true comp!=nil", sup, comp)
	}
	if comp.ParentChatID != "chat-orch" || !strings.Contains(comp.Summary, "3/3 done") {
		t.Fatalf("unexpected completion: %+v", comp)
	}
}

func TestBacklogPriorityFilter(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()

	proj := store.Project{ID: "p-jk", SID: "p-jk", Name: "JumpKick"}
	if err := th.h.store.CreateProject(ctx, proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	for _, tc := range []struct {
		id, title, prio string
	}{
		{"i-p1a", "Fix macOS crash", "P1"},
		{"i-p1b", "Fix Windows tray", "p1"},
		{"i-p2", "Nice to have polish", "P2"},
	} {
		if _, err := th.h.store.CreateIssue(ctx, store.Issue{
			ID:        tc.id,
			SID:       tc.id,
			ProjectID: proj.ID,
			Title:     tc.title,
			Priority:  tc.prio,
			Status:    store.IssueStatusReady,
		}); err != nil {
			t.Fatalf("create issue %s: %v", tc.id, err)
		}
	}

	svc := NewFleetService(th.h.store, th.h)
	res, err := svc.Backlog(ctx, fleetapi.BacklogInput{
		Project:  "JumpKick",
		Priority: "P1",
	})
	if err != nil {
		t.Fatalf("Backlog: %v", err)
	}
	if len(res.Issues) != 2 {
		t.Fatalf("got %d P1 issues, want 2: %+v", len(res.Issues), res.Issues)
	}
}
