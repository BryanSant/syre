// Package fleet is the seam domains use to run work on machines (docs/design/modules.md,
// "fleet.Dispatcher"). A domain that runs something on a machine (a pipeline run, a
// deploy, a check) never touches the hub's WebSocket links, spool or placement code: it
// asks a Dispatcher to place its queued work through the placement gate, sends its
// protocol messages to a machine, and registers handlers for the machines' replies.
//
// The hub implements Dispatcher over its links in its composition root
// (internal/controller/compose.go); a domain's tests use a fake. In Syre Cloud the
// fleet manager can become a service of its own behind the same contract.
package fleet

import (
	"context"
	"errors"

	"github.com/BryanSant/syre/internal/protocol"
)

// Requires is what a machine must have to run a piece of work, in the vocabulary of
// issue hints: a machine (id, sid or name), os, arch, a discrete GPU, at least
// min_ram_gb of memory and these tools on its PATH. Empty fields ask for nothing.
// Container is not part of that vocabulary: a pipeline that builds images ([[image]])
// asks for a machine with a container runtime by it.
type Requires struct {
	Machine   string   `json:"machine,omitempty" toml:"machine"`
	OS        string   `json:"os,omitempty" toml:"os"`
	Arch      string   `json:"arch,omitempty" toml:"arch"`
	GPU       bool     `json:"gpu,omitzero" toml:"gpu"`
	MinRAMGB  int      `json:"min_ram_gb,omitzero" toml:"min_ram_gb"`
	Tools     []string `json:"tools,omitempty" toml:"tools"`
	Container bool     `json:"container,omitzero" toml:"-"`
}

// Machine is a machine as domains name it.
type Machine struct {
	ID   string
	Name string
}

// Link is one connection of a machine to the hub. A machine that reconnects gets a new
// Link (Seq differs), so state kept per link (an upload in progress) ends with it.
type Link struct {
	Machine    string
	Seq        uint64
	Compresses bool // true on WAN/SSH links where selective zstd on bulk payloads helps
}

// Handler handles one message a machine sent on link. Spooled messages (step reports,
// results) are handled at most once each, in the order the machine sent them.
type Handler func(ctx context.Context, from Link, env protocol.Envelope)

// FrameHandler handles one binary frame a machine sent on link.
type FrameHandler func(ctx context.Context, from Link, frame []byte)

// Ask is one piece of queued work to place.
type Ask struct {
	// Subject names the work in the placement log and the waiting list ("pipeline:<id>").
	Subject string
	// Seed makes the choice among equal machines deterministic (the work's id).
	Seed string
	// Work is the work class the machine policy and admission judge (protocol.Work*).
	Work string
	// Requires is what the machine must have; Container asks for a machine that runs
	// containers (the project names an image).
	Requires  Requires
	Container bool
	// Hold is what holds match by text ("api pipeline").
	Hold string
	// ProjectID, RepoID and Ref scope placement rules and holds.
	ProjectID string
	RepoID    string
	Ref       string
	// Checkout, when set, is the repo the work reads: machines with a checkout of it are
	// preferred, and a repo that cannot be cloned (no remote, not hosted) runs only on
	// those.
	Checkout *Checkout
	// PeakMB is the work's expected peak memory (0: unknown, the small class).
	PeakMB uint64
	// ByPerson is work a person asked for just now (a pipeline run started by hand): as
	// for a terminal they open, only the machine's policy and its session cap hold it,
	// not holds or the hub's admission, which keep automatic work off busy machines.
	ByPerson bool
}

// Checkout names the repo a piece of work reads (the legacy core's repo id).
type Checkout struct {
	RepoID string
}

// Placement is the machine chosen for an Ask.
type Placement struct {
	Machine Machine
	// CheckoutPath is that machine's checkout of Ask.Checkout ("" when it has none).
	CheckoutPath string
	// RemoteURL is the remote that machine clones and fetches Ask.Checkout from: the
	// repo's remote URL, or a hosted repo's URL on the hub's address as that machine
	// reaches it.
	RemoteURL string
}

// Placer places queued work during one scheduler pass. The pass's view of the fleet
// (free slots, the gate's verdicts) is shared by every Place call in it.
type Placer interface {
	// Place chooses a machine for ask and calls start with it. start claims the work in
	// the domain's store and sends it to the machine; it reports whether the work went
	// out, and only then is the placement booked (placement log, slot, launch reserve).
	// Place reports whether start ran and succeeded. When no machine can take the work
	// now it is noted as waiting, and the scheduler runs again when a gate opens.
	Place(ctx context.Context, ask Ask, start func(Placement) bool) bool
}

// Queue is a domain's queued work, placed in every scheduler pass after queued tasks
// and before new issue runs.
type Queue interface {
	// Schedule places what it can of the queue's work.
	Schedule(ctx context.Context, p Placer)
	// Running lists the work running on machines: each holds a slot there.
	Running(ctx context.Context) ([]Slot, error)
}

// Slot is one piece of running work holding a slot on a machine.
type Slot struct {
	Machine string
	Subject string
}

// Watcher is told about a domain's machines coming and going. Nil funcs are skipped.
type Watcher struct {
	// Linked: a machine linked (worker.hello); active lists the work of the watcher's
	// kind it still runs (protocol.WorkerHelloPayload.Active).
	Linked func(ctx context.Context, link Link, active []string)
	// Current: everything the machine spooled before link was replayed; what it no longer
	// runs and did not report is lost.
	Current func(ctx context.Context, link Link)
	// Unlinked: the link ended.
	Unlinked func(ctx context.Context, link Link)
	// Disconnected: the link that ended was the machine's current one, so the machine
	// has no link now (a link a newer one replaced ends without it). It runs after
	// Unlinked.
	Disconnected func(ctx context.Context, machine string)
}

// Errors of Send and Reply.
var (
	// ErrNoLink: the machine (or that link) is not connected.
	ErrNoLink = errors.New("the machine is not linked to the hub")
	// ErrBusy: the machine's send queue is full.
	ErrBusy = errors.New("the machine's link is busy")
)

// Dispatcher runs a domain's work on machines.
type Dispatcher interface {
	// AddQueue places q's work in every scheduler pass.
	AddQueue(q Queue)
	// Kick asks for a scheduler pass soon (new work was queued, a slot freed).
	Kick()
	// Send queues a message for machine's current link without waiting.
	Send(machine, msgType string, payload any) error
	// Reply queues a message on link, waiting for room until ctx ends.
	Reply(ctx context.Context, to Link, msgType string, payload any) error
	// ReplyFrame queues a binary frame on link (its first byte names its kind), waiting
	// for room until ctx ends.
	ReplyFrame(ctx context.Context, to Link, frame []byte) error
	// Handle routes the messages of msgType machines send to h.
	Handle(msgType string, h Handler)
	// HandleFrame routes the binary frames whose first byte is kind to h.
	HandleFrame(kind byte, h FrameHandler)
	// Watch tells w about machines linking and unlinking; kind keys the active work a
	// machine lists in worker.hello ("" for none).
	Watch(kind string, w Watcher)
	// Machine returns a machine by id (ok false: unknown).
	Machine(ctx context.Context, id string) (Machine, bool)
}

// Links is what a hub core package asks of the machines' links beyond Dispatcher. It is
// separate from Dispatcher so the domains' fakes of Dispatcher stay as they are.
type Links interface {
	// Linked reports whether machine has a live link.
	Linked(machine string) bool
	// Request sends a message to machine and waits for the reply that carries its id,
	// until ctx ends.
	Request(ctx context.Context, machine, msgType string, payload any) (protocol.Envelope, error)
	// Label names machine for people: its name, else its id.
	Label(ctx context.Context, machine string) string
}
