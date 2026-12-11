package controller

import (
	"context"
	"sync"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
)

// fleetDispatcher is the hub's fleet.Dispatcher (docs/design/modules.md): the factory
// domains run work on machines through it, over the hub's links, spool and placement
// gate, without seeing any of them. The composition root (compose.go) hands it to each
// domain; the hub calls into it from its scheduler pass, its slot count, its worker
// read loop and its link lifecycle.
type fleetDispatcher struct {
	h *Hub

	mu       sync.RWMutex
	queues   []fleet.Queue
	handlers map[string]fleet.Handler
	frames   map[byte]fleet.FrameHandler
	watchers []kindWatcher
	// conns are the live connections by link Seq, so a hub part's handler or hook gets
	// back the connection behind the fleet.Link it is given (conn).
	conns map[uint64]*workerConn
}

// kindWatcher is one Watch registration. owner names the hub part that registered it
// (watchAs; "" for a domain): the hub's parts run their link hooks in a fixed order.
type kindWatcher struct {
	kind  string
	owner hubPart
	w     fleet.Watcher
}

// hubPart names a hub part that registers link hooks with watchAs.
type hubPart string

// The hub parts with link hooks.
const (
	partUpdate       hubPart = "update"
	partSubscription hubPart = "subscription"
	partAgentUpdate  hubPart = "agent update"
	partObserved     hubPart = "observed"
)

var (
	_ fleet.Dispatcher = (*fleetDispatcher)(nil)
	_ fleet.Links      = (*fleetDispatcher)(nil)
)

func newFleetDispatcher(h *Hub) *fleetDispatcher {
	return &fleetDispatcher{h: h, handlers: map[string]fleet.Handler{}, frames: map[byte]fleet.FrameHandler{},
		conns: map[uint64]*workerConn{}}
}

// AddQueue places q's work in every scheduler pass.
func (d *fleetDispatcher) AddQueue(q fleet.Queue) {
	d.mu.Lock()
	d.queues = append(d.queues, q)
	d.mu.Unlock()
}

// Kick asks for a scheduler pass soon.
func (d *fleetDispatcher) Kick() { d.h.kickScheduler() }

// Send queues a message for machine's current link without waiting.
func (d *fleetDispatcher) Send(machine, msgType string, payload any) error {
	wc := d.h.workerConnFor(machine)
	if wc == nil {
		return fleet.ErrNoLink
	}
	if !d.h.sendWorkerJSON(wc, msgType, payload) {
		return fleet.ErrBusy
	}
	return nil
}

// Reply queues a message on link, waiting for room until ctx ends.
func (d *fleetDispatcher) Reply(ctx context.Context, to fleet.Link, msgType string, payload any) error {
	wc := d.h.workerConnFor(to.Machine)
	if wc == nil || wc.linkSeq != to.Seq {
		return fleet.ErrNoLink
	}
	return d.h.sendWorkerJSONCtx(ctx, wc, msgType, payload)
}

// ReplyFrame queues a binary frame on link, waiting for room until ctx ends. Bulk chunk
// frames route over the link's uncompressed bulk WebSocket; other binary frames stay on
// the control link.
func (d *fleetDispatcher) ReplyFrame(ctx context.Context, to fleet.Link, frame []byte) error {
	wc := d.h.workerConnFor(to.Machine)
	if wc == nil || wc.linkSeq != to.Seq {
		return fleet.ErrNoLink
	}
	if protocol.IsBulkFrame(frame) {
		return d.h.sendWorkerBulkFrame(ctx, wc, frame)
	}
	select {
	case wc.sendCh <- wsFrame{msgType: websocket.MessageBinary, data: frame}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Handle routes the messages of msgType machines send to fn.
func (d *fleetDispatcher) Handle(msgType string, fn fleet.Handler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.handlers[msgType]; dup {
		panic("fleet: two handlers of " + msgType)
	}
	d.handlers[msgType] = fn
}

// HandleFrame routes the binary frames whose first byte is kind to fn.
func (d *fleetDispatcher) HandleFrame(kind byte, fn fleet.FrameHandler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.frames[kind]; dup {
		panic("fleet: two handlers of a frame kind")
	}
	d.frames[kind] = fn
}

// Watch tells w about machines linking and unlinking.
func (d *fleetDispatcher) Watch(kind string, w fleet.Watcher) { d.watchAs("", kind, w) }

// watchAs is Watch for a hub part: owner names it. The hub's parts register in NewHub,
// before any domain, so their hooks run first and in the order the parts register.
func (d *fleetDispatcher) watchAs(owner hubPart, kind string, w fleet.Watcher) {
	d.mu.Lock()
	d.watchers = append(d.watchers, kindWatcher{kind: kind, owner: owner, w: w})
	d.mu.Unlock()
}

// Machine returns a machine by id.
func (d *fleetDispatcher) Machine(ctx context.Context, id string) (fleet.Machine, bool) {
	if id == "" || d.h.store == nil {
		return fleet.Machine{}, false
	}
	w, err := d.h.store.GetWorker(ctx, id)
	if err != nil {
		return fleet.Machine{}, false
	}
	return fleet.Machine{ID: w.ID, Name: w.Name}, true
}

// Linked reports whether machine has a live link.
func (d *fleetDispatcher) Linked(machine string) bool { return d.h.IsWorkerConnected(machine) }

// Request sends a message to machine and waits for its reply (RequestWorker).
func (d *fleetDispatcher) Request(ctx context.Context, machine, msgType string, payload any) (protocol.Envelope, error) {
	return d.h.RequestWorker(ctx, machine, msgType, payload)
}

// Label names machine for people (workerLabel).
func (d *fleetDispatcher) Label(ctx context.Context, machine string) string {
	return d.h.workerLabel(ctx, machine)
}

// --- the hub's side ---------------------------------------------------------------

func linkOf(wc *workerConn) fleet.Link {
	return fleet.Link{Machine: wc.id, Seq: wc.linkSeq, Compresses: protocol.LinkCompresses(wc.transport)}
}

// attach makes wc's link known to conn, from before its first message or hook until
// detach.
func (d *fleetDispatcher) attach(wc *workerConn) {
	d.mu.Lock()
	d.conns[wc.linkSeq] = wc
	d.mu.Unlock()
}

// detach forgets wc's link once its connection is done.
func (d *fleetDispatcher) detach(wc *workerConn) {
	d.mu.Lock()
	delete(d.conns, wc.linkSeq)
	d.mu.Unlock()
}

// conn returns the connection behind link (nil once it is done).
func (d *fleetDispatcher) conn(link fleet.Link) *workerConn {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if wc := d.conns[link.Seq]; wc != nil && wc.id == link.Machine {
		return wc
	}
	return nil
}

// onConn adapts a hub part's message handler, which needs the connection the message
// arrived on, to a fleet.Handler.
func (h *Hub) onConn(fn func(ctx context.Context, wc *workerConn, env protocol.Envelope)) fleet.Handler {
	return func(ctx context.Context, from fleet.Link, env protocol.Envelope) {
		if wc := h.dispatch.conn(from); wc != nil {
			fn(ctx, wc, env)
		}
	}
}

// onLinked adapts a hub part's hello hook to a fleet.Watcher's Linked.
func (h *Hub) onLinked(fn func(ctx context.Context, wc *workerConn)) func(context.Context, fleet.Link, []string) {
	return func(ctx context.Context, link fleet.Link, _ []string) {
		if wc := h.dispatch.conn(link); wc != nil {
			fn(ctx, wc)
		}
	}
}

// onCurrent adapts a hub part's replay-done hook to a fleet.Watcher's Current.
func (h *Hub) onCurrent(fn func(ctx context.Context, wc *workerConn)) func(context.Context, fleet.Link) {
	return func(ctx context.Context, link fleet.Link) {
		if wc := h.dispatch.conn(link); wc != nil {
			fn(ctx, wc)
		}
	}
}

// handles reports whether a domain handles msgType (the spool advances its applied seq
// at once for such a record: a domain's spooled messages change state a replay must
// not roll back).
func (d *fleetDispatcher) handles(msgType string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	_, ok := d.handlers[msgType]
	return ok
}

// message hands env to the domain that handles its type; false when none does.
func (d *fleetDispatcher) message(ctx context.Context, wc *workerConn, env protocol.Envelope) bool {
	d.mu.RLock()
	fn := d.handlers[env.Type]
	d.mu.RUnlock()
	if fn == nil {
		return false
	}
	fn(ctx, linkOf(wc), env)
	return true
}

// frame hands a binary frame to the domain that handles its kind; false when none does.
func (d *fleetDispatcher) frame(ctx context.Context, wc *workerConn, raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	d.mu.RLock()
	fn := d.frames[raw[0]]
	d.mu.RUnlock()
	if fn == nil {
		return false
	}
	fn(ctx, linkOf(wc), raw)
	return true
}

func (d *fleetDispatcher) watching() []kindWatcher {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]kindWatcher(nil), d.watchers...)
}

// linked tells the watchers a machine linked, with the work of their kind its hello
// says it still runs.
func (d *fleetDispatcher) linked(ctx context.Context, wc *workerConn, active map[string][]string) {
	for _, kw := range d.watching() {
		if kw.w.Linked != nil {
			kw.w.Linked(ctx, linkOf(wc), active[kw.kind])
		}
	}
}

// current tells the watchers everything the machine spooled before wc was replayed.
func (d *fleetDispatcher) current(ctx context.Context, wc *workerConn) {
	for _, kw := range d.watching() {
		if kw.w.Current != nil {
			kw.w.Current(ctx, linkOf(wc))
		}
	}
}

// unlinked tells the watchers wc ended.
func (d *fleetDispatcher) unlinked(ctx context.Context, wc *workerConn) {
	for _, kw := range d.watching() {
		if kw.w.Unlinked != nil {
			kw.w.Unlinked(ctx, linkOf(wc))
		}
	}
}

// disconnected tells the watchers wc was its machine's current link, so the machine has
// none now.
func (d *fleetDispatcher) disconnected(ctx context.Context, wc *workerConn) {
	for _, kw := range d.watching() {
		if kw.w.Disconnected != nil {
			kw.w.Disconnected(ctx, wc.id)
		}
	}
}

// slots adds the domains' running work to the machines' slot holders.
func (d *fleetDispatcher) slots(ctx context.Context, add func(workerID, id string)) {
	d.mu.RLock()
	queues := append([]fleet.Queue(nil), d.queues...)
	d.mu.RUnlock()
	for _, q := range queues {
		running, err := q.Running(ctx)
		if err != nil {
			d.h.logger.Warn("counting a domain's running work for machine slots failed", "err", err)
			continue
		}
		for _, s := range running {
			add(s.Machine, s.Subject)
		}
	}
}

// schedule places the domains' queued work in a scheduler pass (after queued tasks,
// before new issue runs: the build of what merged is not starved by more work). Gate
// refusals of work left waiting are added to waits.
func (d *fleetDispatcher) schedule(ctx context.Context, waits *[]placementWait) {
	d.mu.RLock()
	queues := append([]fleet.Queue(nil), d.queues...)
	d.mu.RUnlock()
	for _, q := range queues {
		if ctx.Err() != nil {
			return
		}
		q.Schedule(ctx, &passPlacer{h: d.h, waits: waits})
	}
}

// passPlacer is one queue's fleet.Placer in a scheduler pass: the fleet snapshot is
// read on its first Place and shared by the rest.
type passPlacer struct {
	h     *Hub
	fleet *placementFleet
	waits *[]placementWait
}

// Place chooses a machine for ask through the placement gate and starts the work there.
func (p *passPlacer) Place(ctx context.Context, ask fleet.Ask, start func(fleet.Placement) bool) bool {
	h := p.h
	if ctx.Err() != nil || h.fleetPaused(ctx) {
		return false
	}
	if p.fleet == nil {
		f, err := h.placementFleet(ctx)
		if err != nil {
			return false
		}
		p.fleet = &f
	}
	sel := h.requiresSelector(ctx, ask.Requires)
	sel.Container = ask.Container
	reserve := int(ask.PeakMB)
	if reserve <= 0 {
		reserve = int(capacity.UnknownTaskPeakMB)
	}
	gate := h.newGateRun(ctx, p.fleet, placementAsk{
		automatic: !ask.ByPerson, work: ask.Work, subject: ask.Subject,
		hold: holdCheck{text: ask.Hold}, reserveMB: reserve,
	})
	var locality routing.LocalityScoreFn
	var repo store.Repo
	if ask.Checkout != nil {
		r, err := h.store.GetRepo(ctx, ask.Checkout.RepoID)
		if err != nil {
			return false
		}
		repo = r
		locality = func(w store.Worker) (int, bool, bool) {
			if _, ok := h.repoCheckoutPath(ctx, w.ID, repo); ok {
				return 1, true, true
			}
			return 0, false, repoCloneable(repo)
		}
	}
	popts := h.placementOpts(ctx, h.placementScopeOf(ctx, ask.ProjectID, ask.RepoID, "", ask.Ref, ""), ask.PeakMB, ask.Seed, locality)
	popts.Gate = gate.admit
	// Domain work runs commands, not an agent: any permission mode will do.
	w, pout, ok := routing.SelectWorkerScored(p.fleet.workers, p.fleet.occupied, sel, "", protocol.PermissionSandboxed, popts)
	if !ok {
		*p.waits = append(*p.waits, gate.waits()...)
		h.noteWaiting(ctx, ask.Subject, "", pout, placementWorkInfo{})
		return false
	}
	if h.workerConnFor(w.ID) == nil {
		return false
	}
	pl := fleet.Placement{Machine: fleet.Machine{ID: w.ID, Name: w.Name}}
	if ask.Checkout != nil {
		pl.CheckoutPath, _ = h.repoCheckoutPath(ctx, w.ID, repo)
		pl.RemoteURL = h.repoRemote(ctx, repo, w.ID)
	}
	if !start(pl) {
		return false
	}
	h.logPlacement(ctx, ask.Subject, "", "scheduler", w.ID, pout, placementWorkInfo{})
	h.notePlaced(ask.Subject)
	gate.started(w.ID)
	return true
}
