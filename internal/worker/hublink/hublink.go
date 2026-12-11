// Package hublink is how the factory domains' syred side talks to the hub
// (docs/design/modules.md, "The syred handler registry"). A domain does not grow the
// daemon's message switch: it registers a handler per hub message type with the
// daemon's Registry, says which of its outgoing messages are spooled, reports the work
// it still runs (worker.hello lists it, so the hub can tell lost work), and, when it
// streams frames of its own (blob uploads), is told about each hub link.
package hublink

import (
	"context"
	"slices"
	"sync"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Handler handles one message the hub sent. It must not block: start long work in a
// goroutine.
type Handler func(ctx context.Context, env protocol.Envelope)

// FrameHandler handles one binary frame the hub sent (its first byte names its kind).
// It must not block.
type FrameHandler func(ctx context.Context, frame []byte)

// Sender sends messages to the hub. A message type registered with Spool goes through
// the daemon's spool, so it reaches the hub even across a disconnect; any other is sent
// on the current link, or dropped while there is none.
type Sender interface {
	Send(msgType string, payload any)
}

// Link is one hub link as a domain streaming frames sees it.
type Link interface {
	// Push queues a control message (JSON envelope or non-bulk frame) on the link; false
	// when the link is gone.
	Push(msgType websocket.MessageType, data []byte) bool
	// PushBulk sends a binary bulk frame over the link's uncompressed bulk channel,
	// opening it on demand if idle.
	PushBulk(ctx context.Context, frame []byte) error
	// Compresses reports whether this link crosses a WAN/SSH transport where app-level
	// compression on compressible bulk payloads is worthwhile (false on local sockets).
	Compresses() bool
	// Done is closed when the link ends.
	Done() <-chan struct{}
}

// Registry is the daemon's routing of hub messages to domain handlers.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	frames   map[byte]FrameHandler
	active   map[string]func() []string
	spooled  map[string]spool.Class
	links    []func(Link)
}

// Handle routes the hub's messages of msgType to h. It panics on a second handler of a
// type.
func (r *Registry) Handle(msgType string, h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handlers == nil {
		r.handlers = map[string]Handler{}
	}
	if _, dup := r.handlers[msgType]; dup {
		panic("hublink: two handlers of " + msgType)
	}
	r.handlers[msgType] = h
}

// Dispatch hands env to its handler; false when no domain handles its type.
func (r *Registry) Dispatch(ctx context.Context, env protocol.Envelope) bool {
	r.mu.RLock()
	h := r.handlers[env.Type]
	r.mu.RUnlock()
	if h == nil {
		return false
	}
	h(ctx, env)
	return true
}

// HandleFrame routes the hub's binary frames whose first byte is kind to h. It panics on
// a second handler of a kind.
func (r *Registry) HandleFrame(kind byte, h FrameHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frames == nil {
		r.frames = map[byte]FrameHandler{}
	}
	if _, dup := r.frames[kind]; dup {
		panic("hublink: two handlers of a frame kind")
	}
	r.frames[kind] = h
}

// DispatchFrame hands a binary frame to its handler; false when no domain handles its
// kind.
func (r *Registry) DispatchFrame(ctx context.Context, frame []byte) bool {
	if len(frame) == 0 {
		return false
	}
	r.mu.RLock()
	h := r.frames[frame[0]]
	r.mu.RUnlock()
	if h == nil {
		return false
	}
	h(ctx, frame)
	return true
}

// Spool makes the outgoing messages of msgType spooled with class (spool.Class*:
// ClassTaskEvent for progress, ClassFinalStatus for an outcome).
func (r *Registry) Spool(msgType string, class spool.Class) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spooled == nil {
		r.spooled = map[string]spool.Class{}
	}
	r.spooled[msgType] = class
}

// SpoolClass reports whether a domain spools msgType, and how.
func (r *Registry) SpoolClass(msgType string) (spool.Class, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.spooled[msgType]
	return c, ok
}

// ReportActive lists, under kind, the work a domain still runs: worker.hello carries it
// (protocol.WorkerHelloPayload.Active).
func (r *Registry) ReportActive(kind string, fn func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[string]func() []string{}
	}
	r.active[kind] = fn
}

// Active is the work every domain still runs, by kind (nil when none).
func (r *Registry) Active() map[string][]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out map[string][]string
	for kind, fn := range r.active {
		if ids := fn(); len(ids) > 0 {
			if out == nil {
				out = map[string][]string{}
			}
			out[kind] = slices.Clone(ids)
		}
	}
	return out
}

// OnLink calls fn with every hub link once worker.hello is sent on it.
func (r *Registry) OnLink(fn func(Link)) {
	r.mu.Lock()
	r.links = append(r.links, fn)
	r.mu.Unlock()
}

// Linked tells the OnLink funcs about a new link.
func (r *Registry) Linked(l Link) {
	r.mu.RLock()
	fns := slices.Clone(r.links)
	r.mu.RUnlock()
	for _, fn := range fns {
		fn(l)
	}
}
