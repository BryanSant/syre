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

// A syred reaching the hub over loopback counts as the hub's own machine only when it
// reports the hub's hostname: one on another machine, tunnelled or reverse-proxied to
// the hub's loopback, does not.
func TestLoopbackWorkerIsLocalOnlyOnTheHubsHost(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.hostname = func() string { return "hubhost" }
	here := testWorkerInfo("w-here", "here")
	here.Hostname = "HubHost.local"
	away := testWorkerInfo("w-away", "away")
	away.Hostname = "laptop"
	th.connectWorker(t, here, nil, "w-here")
	th.connectWorker(t, away, nil, "w-away")
	if !th.h.IsWorkerLocal("w-here") {
		t.Fatal("the hub's own syred is not local")
	}
	if th.h.IsWorkerLocal("w-away") {
		t.Fatal("a syred on another machine, connected through loopback, counts as local")
	}
}

// A relay close racing the relay's opening reads the route under its lock (run with
// -race).
func TestRelayCloseReadsOpenUnderLock(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	r := &relayRoute{id: "x1", from: "w-1", to: "w-2", done: make(chan protocol.TransferReceipt, 1)}
	th.h.xfer.mu.Lock()
	th.h.xfer.relays = map[string]*relayRoute{"x1": r}
	th.h.xfer.mu.Unlock()
	raw, err := protocol.NewEnvelope(protocol.MsgTransferRelayClose, "", protocol.TransferRelayClose{TransferID: "x1"})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		th.h.xfer.mu.Lock()
		r.open = true
		th.h.xfer.mu.Unlock()
	}()
	th.h.handleTransferRelay(ctx, &workerConn{id: "w-1"}, env)
	<-done
}
