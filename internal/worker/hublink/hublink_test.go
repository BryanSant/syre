package hublink

import (
	"context"
	"testing"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/spool"
)

type link struct{ done chan struct{} }

func (link) Push(websocket.MessageType, []byte) bool { return true }
func (link) PushBulk(context.Context, []byte) error  { return nil }
func (link) Compresses() bool                        { return false }
func (l link) Done() <-chan struct{}                 { return l.done }

// A domain registers its message types, spooled messages, active work and link
// interest; the daemon routes by type and asks the registry.
func TestRegistry(t *testing.T) {
	var r Registry
	var got []string
	r.Handle("pipeline.run", func(_ context.Context, env protocol.Envelope) { got = append(got, env.Type) })
	r.Spool("pipeline.result", spool.ClassFinalStatus)
	r.ReportActive("pipeline", func() []string { return []string{"run-1"} })
	r.ReportActive("deploy", func() []string { return nil })
	links := 0
	r.OnLink(func(Link) { links++ })

	if !r.Dispatch(context.Background(), protocol.Envelope{Type: "pipeline.run"}) || r.Dispatch(context.Background(), protocol.Envelope{Type: "task.start"}) {
		t.Fatal("dispatch by type")
	}
	if len(got) != 1 {
		t.Fatalf("handled %v", got)
	}
	if c, ok := r.SpoolClass("pipeline.result"); !ok || c != spool.ClassFinalStatus {
		t.Fatal("spool class")
	}
	if _, ok := r.SpoolClass("pipeline.run"); ok {
		t.Fatal("an unregistered type is spooled")
	}
	if a := r.Active(); len(a) != 1 || len(a["pipeline"]) != 1 {
		t.Fatalf("active %v", a)
	}
	r.Linked(link{done: make(chan struct{})})
	if links != 1 {
		t.Fatal("link not announced")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a second handler of a type was accepted")
		}
	}()
	r.Handle("pipeline.run", func(context.Context, protocol.Envelope) {})
}
