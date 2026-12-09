package sqlite

import (
	"context"
	"strconv"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestListLatestEventsReturnsNewestOldestFirst(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.CreateTask(ctx, store.Task{ID: "t1", SID: "tlatest1", Agent: "claude", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if _, err := s.AppendEvent(ctx, store.TaskEvent{TaskID: "t1", Kind: "milestone", Message: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := s.ListLatestEvents(ctx, "t1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Message != "3" || evs[1].Message != "4" {
		t.Fatalf("latest = %+v, want 3 then 4", evs)
	}
}
