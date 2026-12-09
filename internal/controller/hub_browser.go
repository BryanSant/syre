package controller

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

// ServeBrowserConn handles a single authenticated browser PWA WebSocket client.
// netConn is the connection conn runs on: closing it ends conn at once (hub shutdown).
func (h *Hub) ServeBrowserConn(ctx context.Context, conn *websocket.Conn, netConn io.Closer, user string) {
	release, ok := h.trackSocket(conn, netConn)
	if !ok {
		return
	}
	defer release()
	conn.SetReadLimit(2 * 1024 * 1024)
	var writerWG sync.WaitGroup
	defer writerWG.Wait()
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Hijacked WebSocket handlers outlive http.Server.Shutdown; tie them to the hub.
	defer context.AfterFunc(h.ctx, cancel)()

	client := &browserClient{
		user:     user,
		deviceID: identityFrom(ctx).DeviceID(),
		conn:     conn,
		sendCh:   make(chan wsFrame, 256), // Bounded queue for backpressure protection
		cancel:   cancel,
		ctx:      connCtx,
		subs:     make(map[string]bool),
		chatSubs: make(map[string]bool),
	}

	h.mu.Lock()
	_, revoked := h.revokedDevices[client.deviceID]
	if !revoked {
		h.clients[client] = struct{}{}
	}
	h.mu.Unlock()
	if revoked {
		_ = conn.Close(websocket.StatusPolicyViolation, "signed out") // dropping the link: a failed close handshake changes nothing
		return
	}

	defer func() {
		h.cleanupBrowserClient(client)
	}()

	// Writer goroutine
	writerWG.Go(func() {
		for {
			select {
			case <-connCtx.Done():
				return
			case f := <-client.sendCh:
				wCtx, wCancel := context.WithTimeout(connCtx, 10*time.Second)
				err := conn.Write(wCtx, f.msgType, f.data)
				wCancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	})

	// Read loop
	for {
		mt, data, err := conn.Read(connCtx)
		if err != nil {
			return
		}
		switch mt {
		case websocket.MessageBinary:
			ft, taskID, _, decErr := protocol.DecodeFrame(data)
			if decErr != nil || ft != protocol.FramePtyStdin {
				continue
			}
			h.forwardStdinToWorker(client, taskID, data)

		case websocket.MessageText:
			env, decErr := protocol.DecodeEnvelope(data)
			if decErr != nil {
				continue
			}
			h.handleBrowserMessage(ctx, client, env)
		}
	}
}

func (h *Hub) handleBrowserMessage(ctx context.Context, c *browserClient, env protocol.Envelope) {
	switch env.Type {
	case protocol.MsgPtySubscribe:
		p, err := protocol.DecodePayload[protocol.PtySubscribePayload](env)
		if err != nil || p.TaskID == "" {
			return
		}
		h.subscribeBrowserPty(c, p.TaskID)

	case protocol.MsgPtyUnsubscribe:
		p, err := protocol.DecodePayload[protocol.PtyUnsubscribePayload](env)
		if err != nil || p.TaskID == "" {
			return
		}
		h.unsubscribeBrowserPty(c, p.TaskID)

	case protocol.MsgPtyResize:
		p, err := protocol.DecodePayload[protocol.PtyResizePayload](env)
		if err != nil || p.TaskID == "" {
			return
		}
		h.mu.RLock()
		wc, isLogin, allowed := h.loginPtyWorkerLocked(c, p.TaskID)
		if !isLogin {
			wc = h.workerForTaskLocked(p.TaskID)
		}
		h.mu.RUnlock()
		if isLogin && !allowed {
			return
		}
		if wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgPtyResize, p)
		}

	case protocol.MsgAgentLoginStart, protocol.MsgAgentLoginCode, protocol.MsgAgentLoginCancel, protocol.MsgAgentLoginCallback:
		h.subscriptions.HandleLoginMessage(ctx, loginBrowser{h, c}, env)

	case protocol.MsgChatSend:
		h.handleChatSend(ctx, c, env)

	case msgChatRespond, msgChatControl, msgChatClose:
		h.handleAgentChatBrowserMessage(ctx, c, env)

	case msgPresence:
		p, err := protocol.DecodePayload[presencePayload](env)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.foreground = p.Visible && p.Focused
		c.mu.Unlock()

	case msgChatSubscribe, msgChatUnsubscribe:
		p, err := protocol.DecodePayload[chatSubscribePayload](env)
		if err != nil || p.SessionID == "" {
			return
		}
		if env.Type == msgChatSubscribe {
			h.subscribeChat(c, p.SessionID)
		} else {
			c.mu.Lock()
			delete(c.chatSubs, p.SessionID)
			c.mu.Unlock()
		}
	}
}

// Browser chat subscription messages. These are hub-local until they are added
// to internal/protocol; payload: {"session_id": "..."}.
const (
	msgChatSubscribe   = "chat.subscribe"
	msgChatUnsubscribe = "chat.unsubscribe"
)

type chatSubscribePayload struct {
	SessionID string `json:"session_id"`
}

// maxChatTurnsPerSession bounds the running plus waiting turns for one session.
const maxChatTurnsPerSession = 4

// chatSession serializes orchestrator turns for one chat session.
type chatSession struct {
	sem  chan struct{} // capacity 1: held by the running turn
	refs int           // running + waiting turns; guarded by Hub.mu
}

func (h *Hub) subscribeChat(c *browserClient, sessionID string) {
	c.mu.Lock()
	c.chatSubs[sessionID] = true
	c.mu.Unlock()
}

// startChatTurn runs one orchestrator turn on a tracked goroutine. The turn's
// context ends when the client disconnects, the hub shuts down, or
// ChatTurnTimeout elapses. Turns of the same session run one at a time, in
// arrival order; past maxChatTurnsPerSession the request is rejected.
func (h *Hub) startChatTurn(c *browserClient, orch *orchestrator.Service, p protocol.ChatSendPayload) {
	h.mu.Lock()
	cs := h.chatSessions[p.SessionID]
	if cs == nil {
		cs = &chatSession{sem: make(chan struct{}, 1)}
		h.chatSessions[p.SessionID] = cs
	}
	if cs.refs >= maxChatTurnsPerSession {
		h.mu.Unlock()
		h.sendBrowserJSON(c, protocol.MsgChatError, protocol.ChatErrorPayload{
			SessionID: p.SessionID,
			Error:     "too many pending messages for this chat session; wait for the current reply",
		})
		return
	}
	cs.refs++
	h.mu.Unlock()

	release := func() {
		h.mu.Lock()
		cs.refs--
		if cs.refs == 0 && h.chatSessions[p.SessionID] == cs {
			delete(h.chatSessions, p.SessionID)
		}
		h.mu.Unlock()
	}

	timeout := h.ChatTurnTimeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	started := h.goBackground(func(context.Context) {
		defer release()
		// c.ctx is canceled on client disconnect and on hub shutdown.
		turnCtx, cancel := context.WithTimeout(c.ctx, timeout)
		defer cancel()
		select {
		case cs.sem <- struct{}{}:
		case <-turnCtx.Done():
			return
		}
		defer func() { <-cs.sem }()
		if turnCtx.Err() != nil {
			return
		}

		err := orch.HandleUserMessage(turnCtx, p.SessionID, p.Content, orchestrator.StreamCallbacks{
			OnDelta: func(sid, delta string) {
				h.sendChatEvent(sid, protocol.MsgChatDelta, protocol.ChatDeltaPayload{SessionID: sid, Delta: delta})
			},
			OnTool: func(tp protocol.ChatToolPayload) {
				h.sendChatEvent(tp.SessionID, protocol.MsgChatTool, tp)
			},
			OnDone: func(sid string, msgID int64) {
				h.sendChatEvent(sid, protocol.MsgChatDone, protocol.ChatDonePayload{SessionID: sid, MessageID: msgID})
			},
			OnError: func(sid, errMsg string) {
				h.sendChatEvent(sid, protocol.MsgChatError, protocol.ChatErrorPayload{SessionID: sid, Error: errMsg})
			},
			OnUsage: func(sum store.UsageSummary) {
				h.broadcastJSON(protocol.MsgUsageUpdate, sum)
			},
		})
		if err != nil && errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
			h.sendChatEvent(p.SessionID, protocol.MsgChatError, protocol.ChatErrorPayload{
				SessionID: p.SessionID,
				Error:     "orchestrator turn timed out",
			})
		}
	})
	if !started {
		release()
	}
}

// sendChatEvent delivers a chat frame only to clients subscribed to sessionID.
func (h *Hub) sendChatEvent(sessionID, msgType string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return
	}
	frame := wsFrame{msgType: websocket.MessageText, data: raw}
	h.mu.RLock()
	targets := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		c.mu.Lock()
		if c.chatSubs[sessionID] {
			targets = append(targets, c)
		}
		c.mu.Unlock()
	}
	h.mu.RUnlock()
	for _, c := range targets {
		h.sendBrowser(c, frame)
	}
}

func (h *Hub) subscribeBrowserPty(c *browserClient, taskID string) {
	h.mu.Lock()
	wc, isLogin, allowed := h.loginPtyWorkerLocked(c, taskID)
	if isLogin && !allowed {
		h.mu.Unlock()
		return
	}
	if !isLogin {
		wc = h.workerForTaskLocked(taskID)
	}
	subs, ok := h.ptySubs[taskID]
	if !ok {
		subs = make(map[*browserClient]bool)
		h.ptySubs[taskID] = subs
	}
	subs[c] = true // Request fresh snapshot delivery for this client
	h.mu.Unlock()

	c.mu.Lock()
	c.subs[taskID] = true
	c.mu.Unlock()

	if wc != nil {
		// Always ask worker for pty.subscribe so the newly attached client gets a snapshot.
		h.sendWorkerJSON(wc, protocol.MsgPtySubscribe, protocol.PtySubscribePayload{TaskID: taskID})
	}
}

func (h *Hub) unsubscribeBrowserPty(c *browserClient, taskID string) {
	c.mu.Lock()
	delete(c.subs, taskID)
	c.mu.Unlock()

	var notifyWorker *workerConn
	h.mu.Lock()
	if subs, ok := h.ptySubs[taskID]; ok {
		delete(subs, c)
		if len(subs) == 0 {
			delete(h.ptySubs, taskID)
			if wc, isLogin, allowed := h.loginPtyWorkerLocked(c, taskID); isLogin {
				if allowed {
					notifyWorker = wc
				}
			} else {
				notifyWorker = h.workerForTaskLocked(taskID)
			}
		}
	}
	h.mu.Unlock()

	// Ref-count transition 1 -> 0: stop worker streaming!
	if notifyWorker != nil {
		h.sendWorkerJSON(notifyWorker, protocol.MsgPtyUnsubscribe, protocol.PtyUnsubscribePayload{TaskID: taskID})
	}
}

// DisconnectDevice closes every browser socket opened with a device's credential (the
// device was revoked). Returns how many were closed.
func (h *Hub) DisconnectDevice(deviceID string) int {
	if deviceID == "" {
		return 0
	}
	h.mu.Lock()
	if h.revokedDevices == nil {
		h.revokedDevices = map[string]struct{}{}
	}
	h.revokedDevices[deviceID] = struct{}{}
	var victims []*browserClient
	for c := range h.clients {
		if c.deviceID == deviceID {
			victims = append(victims, c)
		}
	}
	h.mu.Unlock()
	for _, c := range victims {
		c := c
		if !h.goBackground(func(context.Context) {
			_ = c.conn.Close(websocket.StatusPolicyViolation, "signed out") // dropping the link: a failed close handshake changes nothing
			c.cancel()
		}) {
			c.cancel()
		}
	}
	return len(victims)
}

func (h *Hub) cleanupBrowserClient(c *browserClient) {
	c.mu.Lock()
	subIDs := make([]string, 0, len(c.subs))
	for tid := range c.subs {
		subIDs = append(subIDs, tid)
	}
	c.subs = make(map[string]bool)
	c.mu.Unlock()

	for _, tid := range subIDs {
		h.unsubscribeBrowserPty(c, tid)
	}
	h.subscriptions.BrowserGone(loginBrowser{h, c})

	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *Hub) forwardStdinToWorker(c *browserClient, taskID string, rawFrame []byte) {
	h.mu.RLock()
	wc, isLogin, allowed := h.loginPtyWorkerLocked(c, taskID)
	if !isLogin {
		wc = h.workerForTaskLocked(taskID)
	}
	h.mu.RUnlock()
	if isLogin && !allowed {
		return
	}
	if wc == nil {
		return
	}
	buf := make([]byte, len(rawFrame))
	copy(buf, rawFrame)
	select {
	case wc.sendCh <- wsFrame{msgType: websocket.MessageBinary, data: buf}:
	default:
	}
}

func (h *Hub) sendBrowser(c *browserClient, frame wsFrame) {
	select {
	case c.sendCh <- frame:
	default:
		// Backpressure protection: drop slow browser consumer rather than stalling workers.
		h.logger.Warn("dropping slow browser websocket consumer", "user", c.user)
		c.cancel()
	}
}

func (h *Hub) sendBrowserJSON(c *browserClient, msgType string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return
	}
	h.sendBrowser(c, wsFrame{msgType: websocket.MessageText, data: raw})
}

func (h *Hub) broadcastJSON(msgType string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return
	}
	frame := wsFrame{msgType: websocket.MessageText, data: raw}
	h.mu.RLock()
	clients := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	for _, c := range clients {
		h.sendBrowser(c, frame)
	}
}

func (h *Hub) broadcastFleetUpdate(kind protocol.FleetKind, item any) {
	p := protocol.FleetUpdatePayload{Kind: kind}
	switch kind {
	case protocol.FleetKindWorker:
		p.Worker = h.withWakeLock(item)
	case protocol.FleetKindTask:
		p.Task = item
		if t, ok := item.(store.Task); ok {
			h.taskStatusActivity(t)
		}
	case protocol.FleetKindEvent:
		p.Event = item
	case protocol.FleetKindAudit:
		p.Audit = item
	case protocol.FleetKindAgentAccounts:
		p.Accounts = item
	case protocol.FleetKindSubscriptions:
		p.Subscriptions = item
	case protocol.FleetKindAgentProfiles:
		p.AgentProfiles = item
	case protocol.FleetKindChatSession:
		p.ChatSession = item
	case protocol.FleetKindProject:
		p.Project = item
	case protocol.FleetKindRepo:
		p.Repo = item
	case protocol.FleetKindIssue:
		p.Issue = item
		if h.trackers != nil {
			h.trackers.Kick()
		}
		if tk, ok := item.(store.Issue); ok && question.IsSettledIssueStatus(tk.Status) {
			h.questions.ExpireSettledIssueQuestions(h.ctx, tk)
		}
	case protocol.FleetKindIssueEdge, protocol.FleetKindIssueEdgeDeleted:
		p.IssueEdge = item
	case protocol.FleetKindFleetEvent:
		p.FleetEvent = item
	case protocol.FleetKindHold:
		p.Hold = item
	case protocol.FleetKindRequest:
		p.Request = item
	case protocol.FleetKindOverride:
		p.Override = item
	case protocol.FleetKindVeto:
		p.Veto = item
	case protocol.FleetKindPause:
		p.Pause = item
	case protocol.FleetKindQuestion:
		p.Question = item
	case protocol.FleetKindActivity:
		p.Activity = item
	case protocol.FleetKindReview:
		p.Review = item
	case protocol.FleetKindDevice:
		p.Device = item
	case protocol.FleetKindShellReminder:
		p.ShellReminder = item
	case protocol.FleetKindAutopilot:
		p.Autopilot = item
	case protocol.FleetKindDirective:
		p.Directive = item
	case protocol.FleetKindPolicyProposal:
		p.PolicyProposal = item
	case protocol.FleetKindMachineLabels:
		if u, ok := item.(machineLabelsUpdate); ok {
			p.WorkerID, p.Labels = u.WorkerID, u.Labels
		}
	case protocol.FleetKindMachineGroups:
		p.MachineGroups = item
	case protocol.FleetKindChatScope, protocol.FleetKindIssueScope:
		p.ChatScope = item
	case protocol.FleetKindPerson:
		p.Person = item
	case protocol.FleetKindStall:
		p.Stall = item
	case protocol.FleetKindObservedAdopt:
		p.ObservedAdopt = item
	case protocol.FleetKindPipelineRun:
		p.PipelineRun = item
	case protocol.FleetKindDeploy:
		p.Deploy = item
	case protocol.FleetKindEnvironment:
		p.Environment = item
	case protocol.FleetKindRelease:
		p.Release = item
	case protocol.FleetKindIncident:
		p.Incident = item
	case protocol.FleetKindRunbook:
		p.Runbook = item
	case protocol.FleetKindMaintenance:
		p.Maintenance = item
	case protocol.FleetKindDeployHead:
		p.DeployHead = item
	case protocol.FleetKindAlertSource:
		p.AlertSource = item
	case protocol.FleetKindRegistryPush:
		p.RegistryPush = item
	case protocol.FleetKindTurnSnapshot:
		p.TurnSnapshot = item
	case protocol.FleetKindReviewRound:
		p.ReviewRound = item
	case protocol.FleetKindReviewComment:
		p.ReviewComment = item
	case protocol.FleetKindReviewGuide:
		p.ReviewGuide = item
	case protocol.FleetKindEpicMerge:
		p.EpicMerge = item
	case protocol.FleetKindEpicSync:
		p.EpicSync = item
	case protocol.FleetKindEpicFinal:
		p.EpicFinal = item
	case protocol.FleetKindIssueDeleted, protocol.FleetKindWorkerDeleted, protocol.FleetKindProjectDeleted, protocol.FleetKindRepoDeleted, protocol.FleetKindChatSessionDeleted, protocol.FleetKindDeviceRevoked, protocol.FleetKindStallDeleted:
		if id, ok := item.(string); ok {
			p.DeletedID = id
		}
	}
	h.broadcastJSON(protocol.MsgFleetUpdate, p)
	if kind == protocol.FleetKindIssue || kind == protocol.FleetKindIssueDeleted || kind == protocol.FleetKindProjectDeleted {
		h.broadcastAutopilotUpdate(context.Background())
	}
}
