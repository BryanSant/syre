package controller

import (
	"context"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// loginSession tracks one active agent sign-in flow so that events (including the
// sensitive sign-in URL and code) and any handover PTY are routed strictly to the
// requesting browser WebSocket client and never persisted or broadcast.
type loginSession struct {
	loginID          string
	workerID         string
	accountID        string
	provider         string
	subscriptionName string
	client           *browserClient
	ptyID            string
}

// handleAgentLoginBrowserMessage relays agent.login.start/code/cancel from a browser
// WebSocket client to the target worker.
func (h *Hub) handleAgentLoginBrowserMessage(ctx context.Context, c *browserClient, env protocol.Envelope) {
	switch env.Type {
	case protocol.MsgAgentLoginStart:
		p, err := protocol.DecodePayload[protocol.AgentLoginStart](env)
		if err != nil {
			return
		}
		h.startAgentLogin(ctx, c, p)
	case protocol.MsgAgentLoginCode:
		p, err := protocol.DecodePayload[protocol.AgentLoginCode](env)
		if err != nil {
			return
		}
		h.submitAgentLoginCode(c, p)
	case protocol.MsgAgentLoginCancel:
		p, err := protocol.DecodePayload[protocol.AgentLoginCancel](env)
		if err != nil {
			return
		}
		h.cancelAgentLogin(c, p)
	case protocol.MsgAgentLoginCallback:
		p, err := protocol.DecodePayload[protocol.AgentLoginCallback](env)
		if err != nil {
			return
		}
		h.submitAgentLoginCallback(c, p)
	}
}

func (h *Hub) startAgentLogin(ctx context.Context, c *browserClient, p protocol.AgentLoginStart) {
	loginID := strings.TrimSpace(p.LoginID)
	if loginID == "" {
		loginID = ids.UUID()
	}
	accountID := strings.TrimSpace(p.AccountID)
	provider := strings.ToLower(strings.TrimSpace(p.Provider))
	subscriptionName := strings.TrimSpace(p.SubscriptionName)
	// Every sign-in saves a subscription (a new one, or a signed-out one signed in
	// again: the harvest replaces the bundle of the subscription with that name).
	if provider == "" || subscriptionName == "" {
		h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
			LoginID: loginID,
			Kind:    protocol.LoginEventError,
			Message: "provider and subscription_name are required",
			At:      time.Now().UTC(),
		})
		return
	}
	if !isValidSubscriptionProvider(provider) {
		h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
			LoginID: loginID,
			Kind:    protocol.LoginEventError,
			Message: "unsupported provider: " + provider,
			At:      time.Now().UTC(),
		})
		return
	}
	if why := providers.SignInUnsupported(provider); why != "" {
		h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
			LoginID:   loginID,
			AccountID: accountID,
			Kind:      protocol.LoginEventError,
			Message:   why,
			At:        time.Now().UTC(),
		})
		return
	}
	workerRef := strings.TrimSpace(p.WorkerID)
	var wc *workerConn
	if workerRef == "" {
		wc = h.loginWorkerFor(ctx, provider)
		if wc == nil {
			h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
				LoginID:   loginID,
				AccountID: accountID,
				Kind:      protocol.LoginEventError,
				Message:   "No connected machine has " + providerAgentName(provider) + " installed to sign in with.",
				At:        time.Now().UTC(),
			})
			return
		}
	} else {
		h.mu.RLock()
		wc = h.workers[workerRef]
		h.mu.RUnlock()
		if wc == nil {
			resolved := ids.Resolve(ctx, h.store, ids.Machine, workerRef)
			h.mu.RLock()
			wc = h.workers[resolved]
			h.mu.RUnlock()
		}
		if wc == nil {
			h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
				LoginID:   loginID,
				WorkerID:  workerRef,
				AccountID: accountID,
				Kind:      protocol.LoginEventError,
				Message:   "worker is not connected",
				At:        time.Now().UTC(),
			})
			return
		}
	}

	ls := &loginSession{
		loginID:          loginID,
		workerID:         wc.id,
		accountID:        accountID,
		provider:         provider,
		subscriptionName: subscriptionName,
		client:           c,
	}
	h.mu.Lock()
	if h.loginSessions == nil {
		h.loginSessions = map[string]*loginSession{}
	}
	if prev := h.loginSessions[loginID]; prev != nil && prev.client != c {
		// Another connection's login: taking its id would route its URL and code here.
		h.mu.Unlock()
		h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
			LoginID:   loginID,
			AccountID: accountID,
			Kind:      protocol.LoginEventError,
			Message:   "login_id is in use",
			At:        time.Now().UTC(),
		})
		return
	}
	h.loginSessions[loginID] = ls
	h.mu.Unlock()

	if !h.sendWorkerJSON(wc, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{
		LoginID:          loginID,
		AccountID:        accountID,
		Provider:         provider,
		SubscriptionName: subscriptionName,
	}) {
		h.mu.Lock()
		delete(h.loginSessions, loginID)
		h.mu.Unlock()
		h.sendBrowserJSON(c, protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
			LoginID:   loginID,
			WorkerID:  wc.id,
			AccountID: accountID,
			Kind:      protocol.LoginEventError,
			Message:   "worker outbound queue full",
			At:        time.Now().UTC(),
		})
	}
}

func (h *Hub) submitAgentLoginCode(c *browserClient, p protocol.AgentLoginCode) {
	ls, wc := h.findOwnedLogin(c, p.LoginID, p.WorkerID, p.AccountID)
	if ls == nil || wc == nil {
		return
	}
	h.sendWorkerJSON(wc, protocol.MsgAgentLoginCode, protocol.AgentLoginCode{
		LoginID:   ls.loginID,
		AccountID: ls.accountID,
		Code:      p.Code,
	})
}

func (h *Hub) cancelAgentLogin(c *browserClient, p protocol.AgentLoginCancel) {
	ls, wc := h.findOwnedLogin(c, p.LoginID, p.WorkerID, p.AccountID)
	if ls == nil || wc == nil {
		return
	}
	h.sendWorkerJSON(wc, protocol.MsgAgentLoginCancel, protocol.AgentLoginCancel{
		LoginID:   ls.loginID,
		AccountID: ls.accountID,
	})
}

func (h *Hub) submitAgentLoginCallback(c *browserClient, p protocol.AgentLoginCallback) {
	ls, wc := h.findOwnedLogin(c, p.LoginID, p.WorkerID, "")
	if ls == nil || wc == nil {
		return
	}
	h.sendWorkerJSON(wc, protocol.MsgAgentLoginCallback, protocol.AgentLoginCallback{
		LoginID:     ls.loginID,
		CallbackURL: strings.TrimSpace(p.CallbackURL),
	})
}

func (h *Hub) findOwnedLogin(c *browserClient, loginID, workerID, accountID string) (*loginSession, *workerConn) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if loginID != "" {
		if ls, ok := h.loginSessions[loginID]; ok && ls.client == c {
			return ls, h.workers[ls.workerID]
		}
		return nil, nil
	}
	for _, ls := range h.loginSessions {
		if ls.client != c {
			continue
		}
		if accountID != "" && ls.accountID != accountID {
			continue
		}
		if workerID != "" && ls.workerID != workerID {
			continue
		}
		return ls, h.workers[ls.workerID]
	}
	return nil, nil
}

// onAgentLoginEvent relays a worker's sign-in event strictly to the requesting browser
// client. URL and UserCode are never logged, stored, or broadcast.
func (h *Hub) onAgentLoginEvent(wc *workerConn, env protocol.Envelope) {
	ev, err := protocol.DecodePayload[protocol.AgentLoginEvent](env)
	if err != nil || ev.LoginID == "" {
		return
	}

	h.mu.Lock()
	ls := h.loginSessions[ev.LoginID]
	if ls == nil || ls.workerID != wc.id {
		h.mu.Unlock()
		return
	}
	if ev.Kind == protocol.LoginEventHandover && ev.PtyID != "" {
		if h.loginPtys == nil {
			h.loginPtys = map[string]*loginSession{}
		}
		if ls.ptyID != "" && ls.ptyID != ev.PtyID {
			delete(h.loginPtys, ls.ptyID)
		}
		ls.ptyID = ev.PtyID
		h.loginPtys[ev.PtyID] = ls
	}
	if ev.Kind == protocol.LoginEventDone || ev.Kind == protocol.LoginEventError {
		delete(h.loginSessions, ev.LoginID)
		if ls.ptyID != "" {
			delete(h.loginPtys, ls.ptyID)
		}
	}
	target := ls.client
	h.mu.Unlock()

	ev.WorkerID = wc.id
	h.sendBrowserJSON(target, protocol.MsgAgentLoginEvent, ev)
}

// cleanupClientLogins cancels any active agent login sessions owned by c when its
// WebSocket disconnects so the worker kills the PTY.
func (h *Hub) cleanupClientLogins(c *browserClient) {
	type cancelReq struct {
		wc  *workerConn
		req protocol.AgentLoginCancel
	}
	var cancels []cancelReq
	h.mu.Lock()
	for id, ls := range h.loginSessions {
		if ls.client != c {
			continue
		}
		if wc := h.workers[ls.workerID]; wc != nil {
			cancels = append(cancels, cancelReq{
				wc:  wc,
				req: protocol.AgentLoginCancel{LoginID: ls.loginID, AccountID: ls.accountID},
			})
		}
		if ls.ptyID != "" {
			delete(h.loginPtys, ls.ptyID)
		}
		delete(h.loginSessions, id)
	}
	h.mu.Unlock()

	for _, cr := range cancels {
		h.sendWorkerJSON(cr.wc, protocol.MsgAgentLoginCancel, cr.req)
	}
}

// cleanupWorkerLogins fails any active login sessions targeting a disconnected worker.
func (h *Hub) cleanupWorkerLogins(workerID string) {
	type notify struct {
		client *browserClient
		ev     protocol.AgentLoginEvent
	}
	var notes []notify
	now := time.Now().UTC()
	h.mu.Lock()
	for id, ls := range h.loginSessions {
		if ls.workerID != workerID {
			continue
		}
		notes = append(notes, notify{
			client: ls.client,
			ev: protocol.AgentLoginEvent{
				LoginID:   ls.loginID,
				WorkerID:  ls.workerID,
				AccountID: ls.accountID,
				Kind:      protocol.LoginEventError,
				Message:   "worker disconnected",
				At:        now,
			},
		})
		if ls.ptyID != "" {
			delete(h.loginPtys, ls.ptyID)
		}
		delete(h.loginSessions, id)
	}
	h.mu.Unlock()

	for _, n := range notes {
		h.sendBrowserJSON(n.client, protocol.MsgAgentLoginEvent, n.ev)
	}
}

// loginPtyWorkerLocked returns the workerConn for a handover login PTY if taskID is a
// login PTY. allowed is true only when c is the requesting browser session that owns it.
func (h *Hub) loginPtyWorkerLocked(c *browserClient, taskID string) (wc *workerConn, isLoginPty bool, allowed bool) {
	ls, ok := h.loginPtys[taskID]
	if !ok {
		return nil, false, false
	}
	if ls.client != c {
		return nil, true, false
	}
	return h.workers[ls.workerID], true, true
}
