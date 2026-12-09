// Package fleettest is a fake fleet.Dispatcher and fleet.Links for domain and core
// package tests: it records what a package sends, lets the test deliver machine
// messages and answer requests, and plays machines linking and unlinking.
package fleettest

import (
	"context"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// Sent is one message a domain sent (Send or Reply).
type Sent struct {
	Machine string
	Type    string
	Payload any
}

type watch struct {
	kind string
	w    fleet.Watcher
}

// Fleet is a fleet.Dispatcher that runs nothing. Its zero value is not usable; call New.
type Fleet struct {
	mu       sync.Mutex
	queues   []fleet.Queue
	handlers map[string]fleet.Handler
	watchers []watch
	sent     []Sent
	offline  map[string]bool
	allDown  error
	respond  func(Sent)
	answer   func(Sent) (protocol.Envelope, error)
	name     func(id string) string
}

var (
	_ fleet.Dispatcher = (*Fleet)(nil)
	_ fleet.Links      = (*Fleet)(nil)
)

// New returns an empty fleet whose machines are all linked; Machine(id) is named
// "box-"+id.
func New() *Fleet {
	return &Fleet{
		handlers: map[string]fleet.Handler{},
		offline:  map[string]bool{},
		name:     func(id string) string { return "box-" + id },
	}
}

// NameMachines sets the name Machine(id) reports.
func (f *Fleet) NameMachines(name func(id string) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.name = name
}

// Respond plays the machines: fn runs after each recorded send, off the fleet's lock,
// so it may Deliver an answer.
func (f *Fleet) Respond(fn func(Sent)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

// Answer plays the machines' replies to Request: fn gets each request and returns the
// reply.
func (f *Fleet) Answer(fn func(Sent) (protocol.Envelope, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = fn
}

// SetOffline makes sends to machine fail with fleet.ErrNoLink until it is set back.
func (f *Fleet) SetOffline(machine string, offline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offline[machine] = offline
}

// FailSends makes every send fail with err (fleet.ErrBusy, fleet.ErrNoLink) until it
// is called with nil.
func (f *Fleet) FailSends(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allDown = err
}

// AddQueue implements fleet.Dispatcher.
func (f *Fleet) AddQueue(q fleet.Queue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queues = append(f.queues, q)
}

// Kick implements fleet.Dispatcher; the test runs scheduler passes itself.
func (f *Fleet) Kick() {}

// Send implements fleet.Dispatcher.
func (f *Fleet) Send(machine, msgType string, payload any) error {
	f.mu.Lock()
	if f.allDown != nil {
		err := f.allDown
		f.mu.Unlock()
		return err
	}
	if f.offline[machine] {
		f.mu.Unlock()
		return fleet.ErrNoLink
	}
	m := Sent{Machine: machine, Type: msgType, Payload: payload}
	f.sent = append(f.sent, m)
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		respond(m)
	}
	return nil
}

// Reply implements fleet.Dispatcher: it is a Send to the link's machine.
func (f *Fleet) Reply(_ context.Context, to fleet.Link, msgType string, payload any) error {
	return f.Send(to.Machine, msgType, payload)
}

// ReplyFrame implements fleet.Dispatcher; frames are dropped.
func (f *Fleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }

// Handle implements fleet.Dispatcher.
func (f *Fleet) Handle(msgType string, h fleet.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[msgType] = h
}

// HandleFrame implements fleet.Dispatcher; frames are never delivered.
func (f *Fleet) HandleFrame(byte, fleet.FrameHandler) {}

// Watch implements fleet.Dispatcher.
func (f *Fleet) Watch(kind string, w fleet.Watcher) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watchers = append(f.watchers, watch{kind, w})
}

// Machine implements fleet.Dispatcher: every id is a known machine.
func (f *Fleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fleet.Machine{ID: id, Name: f.name(id)}, true
}

// Linked implements fleet.Links: a machine is linked unless it is set offline.
func (f *Fleet) Linked(machine string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.offline[machine]
}

// Request implements fleet.Links: it records the request as Send does and returns what
// the Answer func replies (an empty envelope when none is set).
func (f *Fleet) Request(_ context.Context, machine, msgType string, payload any) (protocol.Envelope, error) {
	if err := f.Send(machine, msgType, payload); err != nil {
		return protocol.Envelope{}, err
	}
	f.mu.Lock()
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return protocol.Envelope{}, nil
	}
	return answer(Sent{Machine: machine, Type: msgType, Payload: payload})
}

// Label implements fleet.Links: the machine's name, as Machine reports it.
func (f *Fleet) Label(_ context.Context, machine string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.name(machine)
}

// Queues returns the queues the domain added.
func (f *Fleet) Queues() []fleet.Queue {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fleet.Queue(nil), f.queues...)
}

// Deliver hands the domain a message machine sent, failing t if it does not encode.
func (f *Fleet) Deliver(t testing.TB, machine, msgType string, payload any) {
	t.Helper()
	if err := f.DeliverErr(machine, msgType, payload); err != nil {
		t.Fatal(err)
	}
}

// DeliverErr is Deliver for use off the test's goroutine.
func (f *Fleet) DeliverErr(machine, msgType string, payload any) error {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return err
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		return err
	}
	f.mu.Lock()
	h := f.handlers[msgType]
	f.mu.Unlock()
	h(context.Background(), fleet.Link{Machine: machine, Seq: 1}, env)
	return nil
}

// Link plays machine linking again (a new link, Seq 2): every watcher is told Linked
// with active, then Current, as the hub does once the machine's spool is replayed.
func (f *Fleet) Link(machine string, active ...string) {
	f.mu.Lock()
	ws := append([]watch(nil), f.watchers...)
	delete(f.offline, machine)
	f.mu.Unlock()
	ctx := context.Background()
	link := fleet.Link{Machine: machine, Seq: 2}
	for _, w := range ws {
		if w.w.Linked != nil {
			w.w.Linked(ctx, link, active)
		}
	}
	for _, w := range ws {
		if w.w.Current != nil {
			w.w.Current(ctx, link)
		}
	}
}

// Unlink plays machine's link (Seq 2) ending while it is the machine's current one:
// every watcher is told Unlinked, then Disconnected, and sends to it fail until it links
// again.
func (f *Fleet) Unlink(machine string) {
	f.mu.Lock()
	ws := append([]watch(nil), f.watchers...)
	f.offline[machine] = true
	f.mu.Unlock()
	ctx := context.Background()
	link := fleet.Link{Machine: machine, Seq: 2}
	for _, w := range ws {
		if w.w.Unlinked != nil {
			w.w.Unlinked(ctx, link)
		}
	}
	for _, w := range ws {
		if w.w.Disconnected != nil {
			w.w.Disconnected(ctx, machine)
		}
	}
}

// Take returns and forgets everything sent.
func (f *Fleet) Take() []Sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

// TakeType returns and forgets what was sent of msgType.
func (f *Fleet) TakeType(msgType string) []Sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, rest []Sent
	for _, m := range f.sent {
		if m.Type == msgType {
			out = append(out, m)
		} else {
			rest = append(rest, m)
		}
	}
	f.sent = rest
	return out
}

// Last returns the last message sent (the zero Sent when none was).
func (f *Fleet) Last() Sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return Sent{}
	}
	return f.sent[len(f.sent)-1]
}

// Count reports how many messages of msgType were sent and not taken.
func (f *Fleet) Count(msgType string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.sent {
		if m.Type == msgType {
			n++
		}
	}
	return n
}

// Placer is a fleet.Placer that places every ask: on Placement when its machine is
// set, else on the machine the ask requires.
type Placer struct {
	Placement fleet.Placement
	// Asks are the asks placed, in order.
	Asks []fleet.Ask
}

// Place implements fleet.Placer.
func (p *Placer) Place(_ context.Context, ask fleet.Ask, start func(fleet.Placement) bool) bool {
	p.Asks = append(p.Asks, ask)
	pl := p.Placement
	if pl.Machine.ID == "" {
		pl.Machine = fleet.Machine{ID: ask.Requires.Machine}
	}
	return start(pl)
}
