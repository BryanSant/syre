package signals

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSendReadAckAndReap(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "signals.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Broadcast signal visible to all actors on scope.
	bSig, err := st.Send(ctx, SendIn{
		ScopeID: "iabc12",
		Sender:  "agent/a",
		Kind:    KindFileClaim,
		Body:    "editing internal/auth/auth.go",
	})
	if err != nil {
		t.Fatalf("Send broadcast: %v", err)
	}
	if bSig.Recipient != RecipientBroadcast || bSig.Seq != 1 {
		t.Fatalf("unexpected broadcast signal: %+v", bSig)
	}

	// Directed signal from agent/a to agent/b.
	dSig, err := st.Send(ctx, SendIn{
		ScopeID:   "iabc12",
		Sender:    "agent/a",
		Recipient: "agent/b",
		Kind:      KindReviewNote,
		Body:      "ready for review on branch syre/iabc12",
	})
	if err != nil {
		t.Fatalf("Send directed: %v", err)
	}

	// agent/c sees broadcast only (not directed signal to agent/b).
	cSigs, nextSeq, err := st.Read(ctx, ReadIn{ScopeID: "iabc12", Actor: "agent/c", Ack: true})
	if err != nil {
		t.Fatalf("Read agent/c: %v", err)
	}
	if len(cSigs) != 1 || cSigs[0].Seq != bSig.Seq || nextSeq != bSig.Seq {
		t.Fatalf("agent/c expected only broadcast, got %+v (nextSeq=%d)", cSigs, nextSeq)
	}
	if cSigs[0].AckedAt != nil {
		t.Fatalf("broadcast must not be acked on read")
	}

	// agent/b sees both and acks only the directed signal.
	bSigs, nextSeq, err := st.Read(ctx, ReadIn{ScopeID: "iabc12", Actor: "agent/b", Ack: true})
	if err != nil {
		t.Fatalf("Read agent/b: %v", err)
	}
	if len(bSigs) != 2 || nextSeq != dSig.Seq {
		t.Fatalf("agent/b expected 2 signals, got %+v", bSigs)
	}
	if bSigs[0].AckedAt != nil {
		t.Fatalf("broadcast must remain unacked")
	}
	if bSigs[1].AckedAt == nil {
		t.Fatalf("directed signal should be acked")
	}

	// Reap with 0 ack grace drops the acked directed signal but keeps the broadcast.
	reaped, err := st.Reap(ctx, time.Now().UTC().Add(time.Second), 0)
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected 1 reaped signal, got %d", reaped)
	}
	got, err := st.Get(ctx, bSig.Seq)
	if err != nil || got.Seq != bSig.Seq {
		t.Fatalf("broadcast should survive ack reap: %v", err)
	}
	if _, err := st.Get(ctx, dSig.Seq); !errors.Is(err, ErrNotFound) {
		t.Fatalf("directed signal should be gone, got err=%v", err)
	}

	// CloseScope + future reap drops the broadcast too.
	if err := st.CloseScope(ctx, "iabc12", time.Millisecond); err != nil {
		t.Fatalf("CloseScope: %v", err)
	}
	reaped, err = st.Reap(ctx, time.Now().UTC().Add(time.Second), DefaultAckGrace)
	if err != nil || reaped != 1 {
		t.Fatalf("expected 1 reaped signal after CloseScope, got %d (err=%v)", reaped, err)
	}
}

func TestLongPollWakeup(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	done := make(chan []Signal, 1)
	go func() {
		sigs, _, err := st.Read(ctx, ReadIn{
			ScopeID: "ep-12345",
			Actor:   "agent/waiter",
			Wait:    3 * time.Second,
		})
		if err != nil {
			t.Errorf("Read wait: %v", err)
		}
		done <- sigs
	}()

	time.Sleep(40 * time.Millisecond)
	sent, err := st.Send(ctx, SendIn{
		ScopeID: "ep-12345",
		Sender:  "agent/sender",
		Kind:    KindPing,
		Body:    "schema updated",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case sigs := <-done:
		if len(sigs) != 1 || sigs[0].Seq != sent.Seq {
			t.Fatalf("unexpected wakeup signals: %+v", sigs)
		}
	case <-time.After(time.Second):
		t.Fatal("long-poll reader did not wake up promptly")
	}
}

func TestCorruptedFileRecreated(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "signals.db")
	if err := os.WriteFile(p, []byte("not a valid sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, p)
	if err != nil {
		t.Fatalf("Open should recreate corrupted signals.db, got: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.Send(ctx, SendIn{ScopeID: "i1", Sender: "agent/a", Body: "ok"}); err != nil {
		t.Fatalf("Send after recreate: %v", err)
	}
}

func TestBodySizeCap(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	_, err = st.Send(ctx, SendIn{
		ScopeID: "i1",
		Sender:  "agent/a",
		Body:    strings.Repeat("x", MaxBodyBytes+1),
	})
	if err == nil {
		t.Fatal("expected error for oversized body")
	}
}
