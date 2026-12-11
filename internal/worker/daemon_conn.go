package worker

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/linkwatch"
	"github.com/BryanSant/syre/internal/protocol"
)

// connSession is one hub connection as serveConn's phases share it.
type connSession struct {
	conn *websocket.Conn
	peer linkPeer
	lv   *linkwatch.Liveness
	// daemonCtx bounds what outlives the connection (tasks it starts); connCtx ends with
	// the connection, connCancel ends it.
	daemonCtx  context.Context
	connCtx    context.Context
	connCancel context.CancelFunc
	queues     *connQueues
	bulk       *daemonBulk
	// sc is the connection's position in the spool, set by the hub's worker.spool.resume.
	sc *spoolConn
	// dead is set when the liveness monitor gave up on the link.
	dead atomic.Bool
}

// serveConn speaks the worker protocol on one hub connection, outbound or attached,
// until it ends. daemonCtx bounds what outlives the connection (tasks it starts);
// connParent ends the connection (a newer attach supersedes an older one). lv tracks the
// link's liveness: the caller wires the connection's ping and pong callbacks to it.
func (d *Daemon) serveConn(daemonCtx, connParent context.Context, conn *websocket.Conn, peer linkPeer, lv *linkwatch.Liveness) error {
	conn.SetReadLimit(20 * 1024 * 1024)
	defer conn.Close(websocket.StatusNormalClosure, "shutdown")
	go PruneScratchAttachments("", AttachmentTTL)

	connCtx, connCancel := context.WithCancel(connParent)
	defer connCancel()

	hc := &connSession{conn: conn, peer: peer, lv: lv, daemonCtx: daemonCtx, connCtx: connCtx, connCancel: connCancel,
		queues: newConnQueues(), bulk: newDaemonBulk(), sc: newSpoolConn()}
	d.sendMu.Lock()
	d.queues = hc.queues
	d.session = hc
	d.sendMu.Unlock()
	defer func() {
		hc.bulk.closeAll()
		d.sendMu.Lock()
		if d.queues == hc.queues {
			d.queues = nil
		}
		if d.session == hc {
			d.session = nil
		}
		d.sendMu.Unlock()
	}()

	hello, err := d.sendHello(hc)
	if err != nil {
		return err
	}
	d.onHelloSent(hc, hello)
	d.startWriter(hc)

	// Liveness: when this side has been quiet, the heartbeat goroutine sends a vitals
	// heartbeat (the hub pings when it is quiet, so a live hub is always heard from);
	// when nothing arrived for LinkDead, the link is dead.
	d.kickHeartbeat() // the hub learns the active tasks and vitals right after hello
	go lv.Monitor(connCtx, d.kickHeartbeat, func() {
		hc.dead.Store(true)
		connCancel()
	})

	d.startConnLoops(hc)
	return d.readLoop(hc)
}

// helloPayload is worker.hello with the current capabilities, machine facts, active
// in-flight work and spool bounds.
func (d *Daemon) helloPayload(connCtx context.Context) protocol.WorkerHelloPayload {
	permMode := protocol.PermissionFullAccess
	if d.cfg.Sandbox {
		permMode = protocol.PermissionSandboxed
	}
	// Cached facts, else the base facts: cheap and local, no external command, so a
	// hanging host tool never delays the hello.
	initialFacts, cached := d.cachedFacts()
	if !cached {
		initialFacts = d.baseFacts(connCtx)
	}
	hello := protocol.WorkerHelloPayload{
		Worker: protocol.WorkerInfo{
			ID:             d.cfg.WorkerID,
			Name:           d.cfg.Name,
			HostGroup:      d.cfg.HostGroup,
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			Isolation:      d.cfg.Isolation,
			PermissionMode: permMode,
			Agents:         d.advertisedAgents(),
			ChatAgents:     d.chat.Agents(),
			Tags:           d.cfg.Tags,
			Facts:          &initialFacts,
			Version:        d.version,
			Hostname:       osHostname(),
			TransferPubKey: d.transferPubKey(),
		},
		ActiveTasks: d.runner.ActiveTasks(),
		ActiveChats: d.activeChats(),
		Active:      d.handlers.Active(),
	}
	if d.spool != nil {
		first, last := d.spool.Bounds()
		hello.Spool = &protocol.SpoolHello{Epoch: d.spool.Epoch(), FirstSeq: first, LastSeq: last}
	}
	return hello
}

// sendHello writes worker.hello on the connection, before anything else.
func (d *Daemon) sendHello(hc *connSession) (protocol.WorkerHelloPayload, error) {
	hello := d.helloPayload(hc.connCtx)
	helloBytes, err := protocol.NewEnvelope(protocol.MsgWorkerHello, "", hello)
	if err != nil {
		return hello, err
	}
	if err := hc.conn.Write(hc.connCtx, websocket.MessageText, helloBytes); err != nil {
		return hello, fmt.Errorf("write worker.hello: %w", err)
	}
	hc.lv.Sent()
	d.helloAt = time.Now()
	return hello, nil
}

// onHelloSent queues what the hub needs again after every (re)connect (the wake lock
// state, session activity), links the MCP relay and the domain handlers to the
// connection, marks the hub up and confirms a pending update.
func (d *Daemon) onHelloSent(hc *connSession, hello protocol.WorkerHelloPayload) {
	// Report the host wake lock state right after hello so the hub knows it after every
	// reconnect (the writer sends queued control messages after hello).
	d.wake.Connected()
	d.sendJSON(protocol.MsgHostWakeLockState, d.wake.State())
	// The hub keeps session activity in memory only: re-send what it may have missed.
	d.activity.Prune(activityKeep)
	for _, a := range d.activity.Snapshot() {
		d.sendJSON(protocol.MsgSessionActivity, a)
	}
	d.linkMCPRelay(hc.connCtx, hc.queues)
	d.handlers.Linked(hubLink{d: d, hc: hc})
	d.link.upHub(hc.peer.transport, hc.peer.addr, hc.peer.hubID)
	// Up and linked to the hub: the binary works, confirm an update at once.
	d.confirmUpdate()
	d.logger.Debug("worker.hello sent",
		"worker_id", d.cfg.WorkerID,
		"agents", hello.Worker.Agents,
		"permission_mode", hello.Worker.PermissionMode,
		"active_tasks", len(hello.ActiveTasks),
	)
}

// startWriter starts the connection's writer goroutine. It starts after worker.hello has
// been written; spooled records follow once the hub said where to resume. When it stops,
// the connection ends.
func (d *Daemon) startWriter(hc *connSession) {
	go func() {
		if err := d.writeLoop(hc.connCtx, hc.queues, hc.sc, func(msg outboundMsg) error {
			wCtx, wCancel := context.WithTimeout(hc.connCtx, 10*time.Second)
			defer wCancel()
			if err := hc.conn.Write(wCtx, msg.msgType, msg.data); err != nil {
				return err
			}
			hc.lv.Sent()
			return nil
		}); err != nil && hc.connCtx.Err() == nil {
			d.logger.Debug("write to the hub failed", "err", err)
		}
		hc.connCancel()
	}()
}

// startConnLoops starts the loops that live as long as the connection: probed facts,
// spool status, agent capabilities, the periodic facts and ports reports, session
// discovery, and the shell and load attribution.
func (d *Daemon) startConnLoops(hc *connSession) {
	connCtx := hc.connCtx
	// hello carried cached or base facts; send the probed ones (worker.facts) as soon as
	// the bounded probes finish.
	go func() {
		facts := d.refreshFacts(connCtx)
		if connCtx.Err() == nil {
			d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
		}
	}()

	go d.spoolStatusLoop(connCtx, hc.sc)

	// Agent capabilities, usage included.
	go d.capabilitiesLoop(connCtx)

	go d.factsLoop(connCtx)
	go d.portsLoop(connCtx)

	// Lightweight Hook + Passive Session Discovery (zero blind spots for externally SSH-launched agents).
	if d.discovery != nil {
		go d.discovery.Run(connCtx)
	}

	// Shells under hosted sessions, from the process tree (~1 s).
	go d.shellLoop(connCtx)
	// Every process attributed to its session (5 s while sessions run, 30 s idle).
	go d.loadLoop(connCtx)
}

// factsLoop refreshes and sends the machine facts every FactsInterval (keeps cached
// facts fresh without bloating heartbeats).
func (d *Daemon) factsLoop(connCtx context.Context) {
	fInt := d.FactsInterval
	if fInt <= 0 {
		fInt = 5 * time.Minute
	}
	ticker := time.NewTicker(fInt)
	defer ticker.Stop()
	for {
		select {
		case <-connCtx.Done():
			return
		case <-ticker.C:
			facts := d.refreshFacts(connCtx)
			if connCtx.Err() != nil {
				return
			}
			d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
		}
	}
}

// portsLoop sends the listening ports every portsEvery (and on request:
// worker.ports.request).
func (d *Daemon) portsLoop(connCtx context.Context) {
	ticker := time.NewTicker(portsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-connCtx.Done():
			return
		case <-ticker.C:
			d.sendPorts(connCtx, "")
		}
	}
}

// readLoop reads the hub's messages until the connection ends: binary frames go to
// handleHubFrame, envelopes to the spool or handleControlMessage.
func (d *Daemon) readLoop(hc *connSession) error {
	for {
		msgType, data, err := hc.conn.Read(hc.connCtx)
		if err != nil {
			hc.connCancel()
			if hc.dead.Load() {
				return fmt.Errorf("%w for %s", errLinkDead, hc.lv.Config().DeadAfter)
			}
			return err
		}
		hc.lv.Received()

		switch msgType {
		case websocket.MessageBinary:
			d.handleHubFrame(hc.connCtx, data)

		case websocket.MessageText:
			env, decErr := protocol.DecodeEnvelope(data)
			if decErr != nil {
				d.logger.Warn("invalid json frame from controller", "err", decErr)
				continue
			}
			d.observeHub(env.TS, time.Now())
			if env.Type == protocol.MsgBulkReady {
				if p, perr := protocol.DecodePayload[protocol.BulkReadyPayload](env); perr == nil {
					hc.bulk.setToken(p.Token)
				}
				continue
			}
			if env.Type == protocol.MsgBulkDial {
				go func() { _, _ = d.ensureBulk(hc.connCtx, hc) }()
				continue
			}
			if d.handleSpoolMessage(hc.sc, env) {
				continue
			}
			d.handleControlMessage(hc.daemonCtx, env)
		}
	}
}

// handleBulkFrame handles a frame of the bulk socket: a relayed transfer's chunk, or a
// frame a domain registered for (blob data, stream data).
func (d *Daemon) handleBulkFrame(bulkCtx context.Context, data []byte) {
	if protocol.IsTransferChunk(data) {
		d.handleTransferChunk(data)
		return
	}
	d.handlers.DispatchFrame(bulkCtx, data)
}

// handleHubFrame handles a binary frame of the control link: a frame a domain
// registered, or a terminal's stdin (a task's, else a sign-in's). Bulk frames travel on
// the bulk socket only: one sent here is dropped, so bulk data can never hold up the
// control link's reader.
func (d *Daemon) handleHubFrame(connCtx context.Context, data []byte) {
	if protocol.IsBulkFrame(data) {
		return
	}
	if d.handlers.DispatchFrame(connCtx, data) {
		return
	}
	ft, taskID, payload, decErr := protocol.DecodeFrame(data)
	if decErr != nil {
		d.logger.Warn("invalid binary frame from controller", "err", decErr)
		return
	}
	if ft == protocol.FramePtyStdin {
		if err := d.runner.WriteStdin(taskID, payload); err != nil {
			if d.login == nil || d.login.WriteStdin(taskID, payload) != nil {
				d.logger.Debug("write stdin failed", "task_id", taskID, "err", err)
			}
		}
	}
}
