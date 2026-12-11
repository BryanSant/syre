package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/store"
)

func TestBatchTellsOnceWhenEveryItemSettled(t *testing.T) {
	var reg batchBarrierRegistry
	items := []batchItemRef{{TaskID: "t-1", IssueID: "i-1"}, {TaskID: "t-2", IssueID: "i-2"}, {TaskID: "t-3"}}
	bid := reg.Register("chat-orch", items)
	if bid == "" {
		t.Fatal("no batch id")
	}
	if member, told := reg.Settle(items[0], batchDone, "SYR-1 (fix auth)"); !member || told != nil {
		t.Fatalf("item 1: member %v told %+v, want held for the batch", member, told)
	}
	// The same end reported again by the item's task: still one member, nothing told.
	if member, told := reg.Settle(batchItemRef{TaskID: "t-1"}, batchDone, "t-1"); !member || told != nil {
		t.Fatalf("item 1 again: member %v told %+v", member, told)
	}
	if note := reg.Progress(items[1]); !strings.Contains(note, bid) || !strings.Contains(note, "1/3 settled") {
		t.Fatalf("progress = %q", note)
	}
	// A failure settles its item: the batch can still finish.
	if _, told := reg.Settle(items[1], batchFailed, "SYR-2 (mac build)"); told != nil {
		t.Fatalf("told before the last item: %+v", told)
	}
	if note := reg.Progress(items[2]); !strings.Contains(note, "2/3 settled, 1 failed") {
		t.Fatalf("progress = %q", note)
	}
	member, told := reg.Settle(items[2], batchDone, "t-3 (lint)")
	if !member || told == nil {
		t.Fatalf("last item: member %v told %+v, want the batch told", member, told)
	}
	if told.ParentChatID != "chat-orch" || !strings.Contains(told.Summary, "1 failed, 2 done") || !strings.Contains(told.Summary, "SYR-2 (mac build)") {
		t.Fatalf("told = %+v", told)
	}
	// The last item's second report is not told on its own; the failed item retried is.
	if member, _ := reg.Settle(batchItemRef{TaskID: "t-3"}, batchDone, "t-3"); !member {
		t.Fatal("the last item's second report would be told on its own")
	}
	if member, _ := reg.Settle(items[1], batchDone, "SYR-2"); member {
		t.Fatal("a failed item that later completes must be told")
	}
	// An item outside any batch is nobody's.
	if member, told := reg.Settle(batchItemRef{TaskID: "t-9"}, batchDone, "t-9"); member || told != nil {
		t.Fatalf("stranger: member %v told %+v", member, told)
	}
}

func TestBatchSettlesWhenAnItemIsCanceledAndFollowsARedispatch(t *testing.T) {
	var reg batchBarrierRegistry
	a, b := batchItemRef{TaskID: "t-1", IssueID: "i-1"}, batchItemRef{TaskID: "t-2", IssueID: "i-2"}
	first := reg.Register("chat", []batchItemRef{a, b})
	reg.Settle(a, batchDone, "SYR-1")
	if _, told := reg.Settle(b, batchGone, "SYR-2"); told == nil || !strings.Contains(told.Summary, "1 canceled, 1 done") {
		t.Fatalf("a canceled last item left the batch waiting: %+v", told)
	}
	// An item dispatched again belongs to the newer batch only.
	old := reg.Register("chat", []batchItemRef{a, b})
	newer := reg.Register("chat", []batchItemRef{{TaskID: "t-1b", IssueID: "i-1"}})
	if _, told := reg.Settle(b, batchDone, "SYR-2"); told == nil || !strings.HasPrefix(told.Summary, old) {
		t.Fatalf("the older batch waits for an item it no longer has: %+v", told)
	}
	if _, told := reg.Settle(batchItemRef{IssueID: "i-1"}, batchDone, "SYR-1"); told == nil || !strings.HasPrefix(told.Summary, newer) {
		t.Fatalf("the newer batch was not told: %+v", told)
	}
	if first == old || old == newer {
		t.Fatal("batch ids repeat")
	}
	if got := reg.Register("chat", nil); got != "" {
		t.Fatalf("an empty batch got id %q", got)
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
