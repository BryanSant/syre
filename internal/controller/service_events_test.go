package controller

import (
	"context"
	"strconv"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A task's last milestone and recent milestones are its newest events, however many
// it has.
func TestTaskMilestonesAreTheNewest(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-ms", SID: "tms0001", Agent: "claude", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	for i := range 120 {
		if _, err := cs.st.AppendEvent(ctx, store.TaskEvent{TaskID: "t-ms", Kind: "milestone", Message: "m" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	items, err := cs.srv.service.ListTasks(ctx, "", "", 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListTasks = %+v, %v", items, err)
	}
	if items[0].LastMilestone != "m119" {
		t.Fatalf("last milestone = %q, want m119", items[0].LastMilestone)
	}
	res, err := cs.srv.service.GetTaskResult(ctx, "t-ms", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(res.RecentMilestones); n != 10 || res.RecentMilestones[n-1] != "[milestone] m119" {
		t.Fatalf("milestones = %q", res.RecentMilestones)
	}
}
