package controller

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A machine cannot write events into, or stream a terminal for, a task another
// machine runs.
func TestWorkerFramesForAnotherMachinesTaskAreDropped(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	for _, id := range []string{"w-1", "w-2"} {
		if _, err := th.st.EnsureWorker(ctx, store.Worker{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := th.st.CreateTask(ctx, store.Task{ID: "t-own", SID: "town001", WorkerID: "w-1", Agent: "mock", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	owner, other := &workerConn{id: "w-1"}, &workerConn{id: "w-2"}

	send := func(wc *workerConn, msg string) {
		env, err := protocol.NewEnvelope(protocol.MsgTaskEvent, "", protocol.TaskEventPayload{TaskID: "t-own", Kind: "milestone", Message: msg})
		if err != nil {
			t.Fatal(err)
		}
		dec, err := protocol.DecodeEnvelope(env)
		if err != nil {
			t.Fatal(err)
		}
		th.h.onTaskEvent(ctx, wc, dec)
	}
	send(other, "forged")
	send(owner, "real")
	evs, err := th.st.ListEvents(ctx, "t-own", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Message != "real" {
		t.Fatalf("events = %+v, want only the owner's", evs)
	}

	c := &browserClient{sendCh: make(chan wsFrame, 4), cancel: func() {}}
	th.h.mu.Lock()
	th.h.taskWorker["t-own"] = "w-1"
	th.h.ptySubs["t-own"] = map[*browserClient]bool{c: false}
	th.h.mu.Unlock()
	frame, err := protocol.EncodeFrame(protocol.FramePtyData, "t-own", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	th.h.handleWorkerBinary(other, frame)
	if len(c.sendCh) != 0 {
		t.Fatal("another machine's PTY frame reached the task's terminal")
	}
	th.h.handleWorkerBinary(owner, frame)
	if len(c.sendCh) != 1 {
		t.Fatal("the owner's PTY frame was not relayed")
	}
}
