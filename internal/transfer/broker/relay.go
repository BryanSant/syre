package broker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// The relay: a sender sends the encoded bytes over its link's bulk socket, and the hub
// forwards them to the receiver's bulk socket without decoding them. The hub checks only the route
// (an open relay from the sending link's machine).

// relayForwardTimeout bounds how long the hub waits for room in the receiver's send
// queue for one relayed frame (flow control keeps it short in practice).
const relayForwardTimeout = 30 * time.Second

// RelayMessages are the relay's control messages (HandleRelay).
var RelayMessages = []string{
	protocol.MsgTransferRelayOpen, protocol.MsgTransferRelayClose, protocol.MsgTransferRelayAck,
	protocol.MsgTransferRelayDone, protocol.MsgTransferRelayAbort,
}

// relayRoute is one arranged relay, from the grant's sender to its receiver.
type relayRoute struct {
	id, from, to string
	open         bool
	closed       bool
	bytes        int64 // encoded bytes the hub forwarded
	chunks       uint64
	done         chan protocol.TransferReceipt
}

// ArrangeRelay lets from relay transfer id's bytes to to through the hub until end is
// called (Move arranges the relays of its own transfers).
func (s *Service) ArrangeRelay(id, from, to string) (end func()) {
	_, end = s.arrangeRelay(id, from, to)
	return end
}

// arrangeRelay arranges relay id from from to to and returns its route and the func
// that forgets it.
func (s *Service) arrangeRelay(id, from, to string) (*relayRoute, func()) {
	r := &relayRoute{id: id, from: from, to: to, done: make(chan protocol.TransferReceipt, 1)}
	s.mu.Lock()
	if s.relays == nil {
		s.relays = map[string]*relayRoute{}
	}
	s.relays[r.id] = r
	s.mu.Unlock()
	return r, func() {
		s.mu.Lock()
		delete(s.relays, id)
		s.mu.Unlock()
	}
}

// route is relay id (nil when none is arranged).
func (s *Service) route(id string) *relayRoute {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.relays[id]
}

// openRouteFrom returns relay id when it is open and from is its sender (open is set
// by openRelay's goroutine, so it is read under the lock).
func (s *Service) openRouteFrom(id, from string) *relayRoute {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.relays[id]; r != nil && r.open && r.from == from {
		return r
	}
	return nil
}

// forwardFrame queues a binary frame for machine, waiting for room (bounded).
func (s *Service) forwardFrame(ctx context.Context, machine string, frame []byte) bool {
	fctx, cancel := context.WithTimeout(ctx, relayForwardTimeout)
	defer cancel()
	return s.links.Forward(fctx, machine, frame) == nil
}

// forwardJSON queues a message for machine, waiting for room (bounded).
func (s *Service) forwardJSON(ctx context.Context, machine, msgType string, payload any) bool {
	fctx, cancel := context.WithTimeout(ctx, relayForwardTimeout)
	defer cancel()
	return s.links.ForwardJSON(fctx, machine, msgType, payload) == nil
}

// OnChunk forwards one relay chunk from its sender to its receiver as it is: the hub
// checks only the route (an open relay from this link's machine).
func (s *Service) OnChunk(ctx context.Context, from fleet.Link, raw []byte) {
	id, _, data, err := protocol.DecodeTransferChunk(raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	r := s.relays[id]
	ok := r != nil && r.open && !r.closed && r.from == from.Machine
	if ok {
		r.bytes += int64(len(data))
		r.chunks++
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	if !s.forwardFrame(ctx, r.to, raw) {
		s.abortRelay(ctx, r, "the receiver's link is not taking the relay")
	}
}

// abortRelay ends r once: both ends are told why, and a waiting Move gets the error.
func (s *Service) abortRelay(ctx context.Context, r *relayRoute, why string) {
	s.mu.Lock()
	already := r.closed
	r.closed = true
	s.mu.Unlock()
	if already {
		return
	}
	p := protocol.TransferRelayPayload{TransferID: r.id, Error: why}
	s.forwardJSON(ctx, r.from, protocol.MsgTransferRelayAbort, p)
	s.forwardJSON(ctx, r.to, protocol.MsgTransferRelayAbort, p)
	select {
	case r.done <- protocol.TransferReceipt{TransferID: r.id, Error: why}:
	default:
	}
}

// HandleRelay handles the relay's control messages (RelayMessages). Open runs in the
// background (it waits on the receiver); the others are forwarded inline, in the order
// they came. The chunks travel on the machines' bulk sockets, so a close may reach the
// receiver before the last of them: it names how many there are, and the receiver waits
// for them.
func (s *Service) HandleRelay(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	switch env.Type {
	case protocol.MsgTransferRelayOpen:
		s.relayOpen(ctx, from, env)
	case protocol.MsgTransferRelayClose:
		s.relayClose(ctx, from, env)
	case protocol.MsgTransferRelayAck:
		s.relayAck(ctx, from, env)
	case protocol.MsgTransferRelayDone:
		s.relayDone(ctx, from, env)
	case protocol.MsgTransferRelayAbort:
		s.relayAbort(ctx, from, env)
	}
}

// relayOpen opens the relay the sender on from asks for, in the background.
func (s *Service) relayOpen(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env)
	if err != nil {
		return
	}
	s.bg.Go(func(context.Context) { s.openRelay(ctx, from, p.TransferID) })
}

// relayClose forwards the sender's end of the stream to the receiver.
func (s *Service) relayClose(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TransferRelayClose](env)
	if r := s.openRouteFrom(p.TransferID, from.Machine); err == nil && r != nil {
		s.forwardJSON(ctx, r.to, protocol.MsgTransferRelayClose, p)
	}
}

// relayAck forwards the receiver's flow-control ack to the sender.
func (s *Service) relayAck(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TransferRelayAck](env)
	if r := s.route(p.TransferID); err == nil && r != nil && r.to == from.Machine {
		s.forwardJSON(ctx, r.from, protocol.MsgTransferRelayAck, p)
	}
}

// relayDone closes the relay on the receiver's receipt, hands the receipt to the
// waiting Move and forwards it to the sender.
func (s *Service) relayDone(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TransferReceipt](env)
	if r := s.route(p.TransferID); err == nil && r != nil && r.to == from.Machine {
		s.mu.Lock()
		r.closed = true
		s.mu.Unlock()
		select {
		case r.done <- p:
		default:
		}
		s.forwardJSON(ctx, r.from, protocol.MsgTransferRelayDone, p)
	}
}

// relayAbort aborts the relay when either of its ends asks.
func (s *Service) relayAbort(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TransferRelayPayload](env)
	if r := s.route(p.TransferID); err == nil && r != nil && (r.from == from.Machine || r.to == from.Machine) {
		s.abortRelay(ctx, r, p.Error)
	}
}

// openRelay spends the grant for the sender on link (its registered key), asks the
// receiver to open its sink, and answers the sender.
func (s *Service) openRelay(ctx context.Context, link fleet.Link, id string) {
	answer := func(err error) {
		p := protocol.TransferRelayPayload{TransferID: id, OK: err == nil}
		if err != nil {
			p.Error = err.Error()
		}
		_ = s.links.SendOn(link, protocol.MsgTransferRelayOpened, p)
	}
	r := s.route(id)
	if r == nil || r.from != link.Machine {
		answer(errors.New("no relay is arranged for this transfer"))
		return
	}
	key, err := s.st.GetTransferKey(ctx, link.Machine)
	if err != nil {
		answer(errors.New("this machine has no registered transfer key"))
		return
	}
	if _, err := s.Redeem(ctx, id, link.Machine, key.Fingerprint); err != nil {
		answer(err)
		return
	}
	opened, err := request[protocol.TransferRelayPayload](ctx, s, r.to, protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: id}, 30*time.Second)
	if err == nil && !opened.OK {
		err = errors.New(opened.Error)
	}
	if err != nil {
		answer(fmt.Errorf("the receiver did not open the relay: %w", err))
		return
	}
	s.mu.Lock()
	r.open = true
	s.mu.Unlock()
	answer(nil)
}
