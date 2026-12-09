package controller

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// TestKernelAdapters checks that each kernel adapter is the hub call it names.
func TestKernelAdapters(t *testing.T) {
	th := newTestHub(t)
	h := th.h
	if err := (hubChats{h}).Send(t.Context(), hubchat.SendRequest{SessionID: "no-such-chat", Content: "hi"}); err == nil {
		t.Fatal("Send to a chat that does not exist succeeded")
	}
	if _, ok := (hubChats{h}).Emit(t.Context(), "no-such-chat", protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "x"}, hubchat.EmitOpts{}); ok {
		t.Fatal("Emit into a chat that does not exist succeeded")
	}
	e := (hubTimeline{h}).Record(t.Context(), store.FleetEvent{Kind: store.EventKindStatus, Summary: "kernel test"})
	if e.ID == 0 || e.Cause.IsZero() {
		t.Fatalf("Record = %+v, want a stored event with a cause", e)
	}
	ran := make(chan struct{})
	if !(hubBackground{h}).Go(func(context.Context) { close(ran) }) {
		t.Fatal("Go refused while the hub runs")
	}
	<-ran
	if (hubLinks{h.dispatch}).Linked("m-gone") {
		t.Fatal("an unknown machine is linked")
	}
	h.Close()
	if (hubBackground{h}).Go(func(context.Context) {}) {
		t.Fatal("Go ran work after Shutdown")
	}
}
