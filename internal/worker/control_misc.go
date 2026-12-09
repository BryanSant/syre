package worker

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/agentpin"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// attachMiscHandlers registers the remaining daemon messages: directives, ports,
// transfer peers, checkout refresh and scan, the wake lock, process kill and node
// detail.
func (d *Daemon) attachMiscHandlers() {
	d.handlers.Handle(protocol.MsgWorkerDirectives, d.recvWorkerDirectives)
	d.handlers.Handle(protocol.MsgWorkerPortsRequest, d.recvWorkerPortsRequest)
	d.handlers.Handle(protocol.MsgTransferPeers, d.recvTransferPeers)
	d.handlers.Handle(protocol.MsgTransferPeerAdd, d.recvTransferPeerAdd)
	d.handlers.Handle(protocol.MsgWorkerCheckoutsRefresh, d.recvWorkerCheckoutsRefresh)
	d.handlers.Handle(protocol.MsgCheckoutScan, d.recvCheckoutScan)
	d.handlers.Handle(protocol.MsgHostWakeLock, d.recvHostWakeLock)
	d.handlers.Handle(protocol.MsgProcessKill, d.recvProcessKill)
	d.handlers.Handle(protocol.MsgNodeDetail, d.recvNodeDetail)
}

// recvWorkerDirectives applies the hub's directives, policy, policy lifts and agent pins.
func (d *Daemon) recvWorkerDirectives(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](env)
	if err != nil {
		d.logger.Warn("decode worker.directives failed", "err", err)
		return
	}
	d.setDirectives(p.Directives)
	d.setPolicy(p.Policy)
	d.setPolicyLifts(p.PolicyLifts)
	agentpin.Set(p.AgentPins)
}

// recvWorkerPortsRequest answers with the listening ports.
func (d *Daemon) recvWorkerPortsRequest(ctx context.Context, env protocol.Envelope) {
	go d.sendPorts(ctx, env.ID)
}

// recvTransferPeers takes the hub's list of transfer peers.
func (d *Daemon) recvTransferPeers(_ context.Context, env protocol.Envelope) {
	if p, err := protocol.DecodePayload[protocol.TransferPeersPayload](env); err == nil {
		go d.onTransferPeers(p)
	}
}

// recvTransferPeerAdd adds one transfer peer and answers with the outcome.
func (d *Daemon) recvTransferPeerAdd(_ context.Context, env protocol.Envelope) {
	if p, err := protocol.DecodePayload[protocol.TransferPeerAddPayload](env); err == nil {
		go func(reqID string) { d.sendJSONWithID(protocol.MsgTransferPeerAddResult, reqID, d.onTransferPeerAdd(p)) }(env.ID)
	}
}

// recvWorkerCheckoutsRefresh collects and reports the checkouts again.
func (d *Daemon) recvWorkerCheckoutsRefresh(ctx context.Context, _ protocol.Envelope) {
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		d.RefreshCheckouts(ctx)
	}()
}

// recvCheckoutScan answers with the repositories found under a folder.
func (d *Daemon) recvCheckoutScan(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.CheckoutScanRequest](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.CheckoutScanRequest) {
		d.sendJSONWithID(protocol.MsgCheckoutScanResult, reqID, d.handleCheckoutScan(req))
	}(env.ID, p)
}

// recvHostWakeLock turns the wake lock on or off and always answers with its state.
func (d *Daemon) recvHostWakeLock(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.HostWakeLockPayload](env)
	if err != nil {
		d.logger.Warn("decode host.wakelock failed", "err", err)
		return
	}
	// Set reports changes through onChange. Answer explicitly as well so the hub
	// always gets a reply, even when nothing changed (idempotent request).
	before := d.wake.State()
	st := d.wake.Set(p.Enabled, p.Reason)
	if wakeStateEqual(before, st) {
		d.sendJSON(protocol.MsgHostWakeLockState, st)
	}
}

// recvProcessKill kills a process (with its grace period) and answers with the outcome.
func (d *Daemon) recvProcessKill(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ProcessKillPayload](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() { // the grace period must not stall the read loop
		res := d.killProcess(p, shells.OSKiller())
		d.logger.Info("process kill requested", "pid", p.PID, "name", res.Name, "killed", res.Killed, "forced", res.Forced, "err", res.Error)
		d.sendJSONWithID(protocol.MsgProcessKillResult, reqID, res)
	}()
}

// recvNodeDetail answers with one node of a chat's or an observed session's jobs.
func (d *Daemon) recvNodeDetail(ctx context.Context, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.NodeDetailRequest](env)
	if err != nil {
		return
	}
	reqID := env.ID
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		res := protocol.NodeDetail{NodeID: req.NodeID, Reason: "this machine doesn't track that session's jobs"}
		switch {
		case req.ChatID != "":
			res = d.chatNodeDetail(ctx, req)
		case d.observed() != nil:
			res = d.observed().NodeDetail(ctx, req)
		}
		d.sendJSONWithID(protocol.MsgNodeDetail, reqID, res)
	}()
}
