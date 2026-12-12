package subscription

import (
	"context"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// login tracks one active agent sign-in flow so that events (including the sensitive
// sign-in URL and code) and any handover PTY are routed strictly to the requesting
// browser connection and never persisted or broadcast.
type login struct {
	loginID          string
	machine          string
	accountID        string
	provider         string
	subscriptionName string
	browser          Browser
	ptyID            string

	// Every sign-in's machine ships the credential it staged (credential.harvest.result)
	// before its done event, but the two can be handled in either order. The browser is
	// told done only once the credential is saved: whichever comes first waits here.
	//
	// harvest is how saving the shipped credential ended (nil until it has).
	harvest *harvestOutcome
	// done is the machine's done event, held until harvest is in, and doneTimer ends the
	// wait for a harvest that never comes (loginHarvestWait).
	done      *protocol.AgentLoginEvent
	doneTimer *time.Timer
}

// harvestOutcome is how saving a sign-in's shipped credential ended: failure is why it
// was not saved ("" when it was).
type harvestOutcome struct {
	failure string
}

// loginHarvestWait bounds how long a sign-in's done event waits for its machine's
// harvest. The machine ships the harvest just before done, so it only runs out when the
// harvest was lost (the stage was cancelled under the sign-in).
const loginHarvestWait = 30 * time.Second

// endLoginLocked forgets sign-in l, its handover PTY and its harvest wait. s.mu is held.
func (s *Service) endLoginLocked(l *login) {
	if s.logins[l.loginID] == l {
		delete(s.logins, l.loginID)
	}
	if l.ptyID != "" {
		delete(s.loginPtys, l.ptyID)
	}
	if l.doneTimer != nil {
		l.doneTimer.Stop()
		l.doneTimer = nil
	}
}

// finishedEvent is the event the browser gets for sign-in done event done once its
// harvest ended as h: done itself when the credential was saved, else an error saying
// why it was not.
func finishedEvent(done protocol.AgentLoginEvent, h harvestOutcome) protocol.AgentLoginEvent {
	if h.failure == "" {
		return done
	}
	done.Kind = protocol.LoginEventError
	done.Message = "Signed in, but Syre couldn't save the new sign-in: " + h.failure
	done.At = time.Now().UTC()
	return done
}

// settleHarvest records how saving sign-in l's credential ended and, when its done event
// is already held, finishes the sign-in. A sign-in that ended meanwhile is left alone.
func (s *Service) settleHarvest(l *login, h harvestOutcome) {
	s.mu.Lock()
	if s.logins[l.loginID] != l {
		s.mu.Unlock()
		return
	}
	l.harvest = &h
	if l.done == nil {
		s.mu.Unlock()
		return
	}
	ev := finishedEvent(*l.done, h)
	s.endLoginLocked(l)
	target := l.browser
	s.mu.Unlock()
	target.Send(protocol.MsgAgentLoginEvent, ev)
}

// harvestMissing fails sign-in l whose done event waited loginHarvestWait for a harvest
// that never came.
func (s *Service) harvestMissing(l *login) {
	s.mu.Lock()
	if s.logins[l.loginID] != l || l.harvest != nil || l.done == nil {
		s.mu.Unlock()
		return
	}
	ev := finishedEvent(*l.done, harvestOutcome{failure: "the machine never sent it."})
	s.endLoginLocked(l)
	target := l.browser
	s.mu.Unlock()
	target.Send(protocol.MsgAgentLoginEvent, ev)
}

// HandleLoginMessage relays agent.login.start/code/cancel/callback from browser b to
// the machine the sign-in runs on.
func (s *Service) HandleLoginMessage(ctx context.Context, b Browser, env protocol.Envelope) {
	switch env.Type {
	case protocol.MsgAgentLoginStart:
		p, err := protocol.DecodePayload[protocol.AgentLoginStart](env)
		if err != nil {
			return
		}
		s.startLogin(ctx, b, p)
	case protocol.MsgAgentLoginCode:
		p, err := protocol.DecodePayload[protocol.AgentLoginCode](env)
		if err != nil {
			return
		}
		s.submitLoginCode(b, p)
	case protocol.MsgAgentLoginCancel:
		p, err := protocol.DecodePayload[protocol.AgentLoginCancel](env)
		if err != nil {
			return
		}
		s.cancelLogin(b, p)
	case protocol.MsgAgentLoginCallback:
		p, err := protocol.DecodePayload[protocol.AgentLoginCallback](env)
		if err != nil {
			return
		}
		s.submitLoginCallback(b, p)
	}
}

// failLogin sends b an error event of the sign-in ev names.
func failLogin(b Browser, ev protocol.AgentLoginEvent) {
	ev.Kind = protocol.LoginEventError
	ev.At = time.Now().UTC()
	b.Send(protocol.MsgAgentLoginEvent, ev)
}

// startLogin starts a sign-in for b: it checks the request, picks the machine, records
// the sign-in as b's and asks the machine to start it.
func (s *Service) startLogin(ctx context.Context, b Browser, p protocol.AgentLoginStart) {
	l, ok := s.newLogin(b, p)
	if !ok {
		return
	}
	if l.machine, ok = s.loginMachine(ctx, b, l, strings.TrimSpace(p.WorkerID)); !ok {
		return
	}
	if !s.registerLogin(l) {
		// Another connection's login: taking its id would route its URL and code here.
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, AccountID: l.accountID, Message: "login_id is in use"})
		return
	}
	if s.links.Send(l.machine, protocol.MsgAgentLoginStart, protocol.AgentLoginStart{
		LoginID:          l.loginID,
		AccountID:        l.accountID,
		Provider:         l.provider,
		SubscriptionName: l.subscriptionName,
	}) != nil {
		s.mu.Lock()
		delete(s.logins, l.loginID)
		s.mu.Unlock()
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, WorkerID: l.machine, AccountID: l.accountID, Message: "worker outbound queue full"})
	}
}

// newLogin reads a sign-in request into a login of b's, or tells b why it cannot start.
// Every sign-in saves a subscription (a new one, or a signed-out one signed in again:
// the harvest replaces the bundle of the subscription with that name).
func (s *Service) newLogin(b Browser, p protocol.AgentLoginStart) (*login, bool) {
	l := &login{
		loginID:          strings.TrimSpace(p.LoginID),
		accountID:        strings.TrimSpace(p.AccountID),
		provider:         strings.ToLower(strings.TrimSpace(p.Provider)),
		subscriptionName: strings.TrimSpace(p.SubscriptionName),
		browser:          b,
	}
	if l.loginID == "" {
		l.loginID = ids.UUID()
	}
	if l.provider == "" || l.subscriptionName == "" {
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, Message: "provider and subscription_name are required"})
		return nil, false
	}
	if !isValidProvider(l.provider) {
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, Message: "unsupported provider: " + l.provider})
		return nil, false
	}
	if why := providers.SignInUnsupported(l.provider); why != "" {
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, AccountID: l.accountID, Message: why})
		return nil, false
	}
	return l, true
}

// loginMachine is the connected machine sign-in l runs on: the one ref names, else the
// first with the agent's CLI in keeper order. It tells b when there is none.
func (s *Service) loginMachine(ctx context.Context, b Browser, l *login, ref string) (string, bool) {
	if ref == "" {
		machine := s.loginMachineFor(ctx, l.provider)
		if machine == "" {
			failLogin(b, protocol.AgentLoginEvent{
				LoginID:   l.loginID,
				AccountID: l.accountID,
				Message:   "No connected machine has " + AgentName(l.provider) + " installed to sign in with.",
			})
			return "", false
		}
		return machine, true
	}
	machine := s.linkedMachine(ctx, ref)
	if machine == "" {
		failLogin(b, protocol.AgentLoginEvent{LoginID: l.loginID, WorkerID: ref, AccountID: l.accountID, Message: "worker is not connected"})
		return "", false
	}
	return machine, true
}

// registerLogin records l under its login id, unless another browser's sign-in holds
// that id.
func (s *Service) registerLogin(l *login) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev := s.logins[l.loginID]; prev != nil && prev.browser != l.browser {
		return false
	}
	s.logins[l.loginID] = l
	return true
}

// submitLoginCode passes the code b typed to its sign-in's machine.
func (s *Service) submitLoginCode(b Browser, p protocol.AgentLoginCode) {
	l, ok := s.findOwnedLogin(b, p.LoginID, p.WorkerID, p.AccountID)
	if !ok {
		return
	}
	_ = s.links.Send(l.machine, protocol.MsgAgentLoginCode, protocol.AgentLoginCode{ // best effort, as the browser's other relays
		LoginID:   l.loginID,
		AccountID: l.accountID,
		Code:      p.Code,
	})
}

// cancelLogin asks b's sign-in's machine to cancel it.
func (s *Service) cancelLogin(b Browser, p protocol.AgentLoginCancel) {
	l, ok := s.findOwnedLogin(b, p.LoginID, p.WorkerID, p.AccountID)
	if !ok {
		return
	}
	_ = s.links.Send(l.machine, protocol.MsgAgentLoginCancel, protocol.AgentLoginCancel{ // best effort
		LoginID:   l.loginID,
		AccountID: l.accountID,
	})
}

// submitLoginCallback passes the OAuth callback URL b pasted to its sign-in's machine.
func (s *Service) submitLoginCallback(b Browser, p protocol.AgentLoginCallback) {
	l, ok := s.findOwnedLogin(b, p.LoginID, p.WorkerID, "")
	if !ok {
		return
	}
	_ = s.links.Send(l.machine, protocol.MsgAgentLoginCallback, protocol.AgentLoginCallback{ // best effort
		LoginID:     l.loginID,
		CallbackURL: strings.TrimSpace(p.CallbackURL),
	})
}

// findOwnedLogin returns a copy of b's sign-in: the one loginID names, else the first
// matching accountID and machine (each when set). It reports false when b has none, or
// its machine is no longer connected.
func (s *Service) findOwnedLogin(b Browser, loginID, machine, accountID string) (login, bool) {
	s.mu.Lock()
	var found *login
	if loginID != "" {
		if l, ok := s.logins[loginID]; ok && l.browser == b {
			found = l
		}
	} else {
		for _, l := range s.logins {
			if l.browser != b {
				continue
			}
			if accountID != "" && l.accountID != accountID {
				continue
			}
			if machine != "" && l.machine != machine {
				continue
			}
			found = l
			break
		}
	}
	var cp login
	if found != nil {
		cp = *found
	}
	s.mu.Unlock()
	if found == nil || !s.links.Linked(cp.machine) {
		return login{}, false
	}
	return cp, true
}

// onLoginEvent relays a machine's sign-in event strictly to the requesting browser.
// URL and UserCode are never logged, stored, or broadcast.
func (s *Service) onLoginEvent(machine string, env protocol.Envelope) {
	ev, err := protocol.DecodePayload[protocol.AgentLoginEvent](env)
	if err != nil || ev.LoginID == "" {
		return
	}

	s.mu.Lock()
	l := s.logins[ev.LoginID]
	if l == nil || l.machine != machine {
		s.mu.Unlock()
		return
	}
	if ev.Kind == protocol.LoginEventHandover && ev.PtyID != "" {
		if l.ptyID != "" && l.ptyID != ev.PtyID {
			delete(s.loginPtys, l.ptyID)
		}
		l.ptyID = ev.PtyID
		s.loginPtys[ev.PtyID] = l
	}
	ev.WorkerID = machine
	switch ev.Kind {
	case protocol.LoginEventDone:
		if l.harvest == nil {
			if l.done == nil {
				l.done = &ev
				l.doneTimer = time.AfterFunc(s.harvestWait, func() { s.harvestMissing(l) })
			}
			s.mu.Unlock()
			return
		}
		ev = finishedEvent(ev, *l.harvest)
		s.endLoginLocked(l)
	case protocol.LoginEventError:
		s.endLoginLocked(l)
	case protocol.LoginEventURL, protocol.LoginEventUserCode, protocol.LoginEventNeedsCode, protocol.LoginEventHandover:
	}
	target := l.browser
	s.mu.Unlock()

	target.Send(protocol.MsgAgentLoginEvent, ev)
}

// BrowserGone cancels the sign-ins browser b owned, now that its connection closed, so
// their machines kill the sign-in PTYs.
func (s *Service) BrowserGone(b Browser) {
	type cancelReq struct {
		machine string
		req     protocol.AgentLoginCancel
	}
	var cancels []cancelReq
	s.mu.Lock()
	for _, l := range s.logins {
		if l.browser != b {
			continue
		}
		cancels = append(cancels, cancelReq{
			machine: l.machine,
			req:     protocol.AgentLoginCancel{LoginID: l.loginID, AccountID: l.accountID},
		})
		s.endLoginLocked(l)
	}
	s.mu.Unlock()

	for _, cr := range cancels {
		_ = s.links.Send(cr.machine, protocol.MsgAgentLoginCancel, cr.req) // a machine that is gone has no sign-in to cancel
	}
}

// cleanupMachineLogins fails the sign-ins running on a machine that disconnected.
func (s *Service) cleanupMachineLogins(machine string) {
	type notify struct {
		browser Browser
		ev      protocol.AgentLoginEvent
	}
	var notes []notify
	now := time.Now().UTC()
	s.mu.Lock()
	for _, l := range s.logins {
		if l.machine != machine {
			continue
		}
		notes = append(notes, notify{
			browser: l.browser,
			ev: protocol.AgentLoginEvent{
				LoginID:   l.loginID,
				WorkerID:  l.machine,
				AccountID: l.accountID,
				Kind:      protocol.LoginEventError,
				Message:   "worker disconnected",
				At:        now,
			},
		})
		s.endLoginLocked(l)
	}
	s.mu.Unlock()

	for _, n := range notes {
		n.browser.Send(protocol.MsgAgentLoginEvent, n.ev)
	}
}

// LoginPty reports whether ptyID is a sign-in's handover PTY, the machine it runs on,
// and whether browser b owns it (only the browser that started the sign-in may use it).
func (s *Service) LoginPty(b Browser, ptyID string) (machine string, isLogin, allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.loginPtys[ptyID]
	if !ok {
		return "", false, false
	}
	if l.browser != b {
		return "", true, false
	}
	return l.machine, true, true
}

// LoginPtyMachine is the machine a sign-in's handover PTY ptyID runs on.
func (s *Service) LoginPtyMachine(ptyID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.loginPtys[ptyID]
	if !ok {
		return "", false
	}
	return l.machine, true
}
