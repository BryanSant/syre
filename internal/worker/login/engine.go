package login

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/google/uuid"
)

// Pty is the minimal pseudo-terminal interface required by the login engine.
// Production uses worker.StartPty; unit tests supply an in-memory fake PTY.
type Pty interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows uint16) error
	Terminate() error
	Wait() (int, error)
	Close() error
}

// LaunchSpec describes the process to spawn inside a PTY.
type LaunchSpec struct {
	Binary string
	Args   []string
	Env    []string
	Cols   uint16
	Rows   uint16
}

// Options configures a login Engine.
type Options struct {
	// ResolveAccount resolves an account_id into its runnable chat.Account.
	ResolveAccount func(accountID string) (chat.Account, error)
	// LoginArgs resolves (agent, launch) to fixed CLI args from Syre's agent table.
	// Defaults to chat.LoginCommandArgs.
	LoginArgs func(agent, launch string) ([]string, bool)
	// ResolveLoginArgs, when set, resolves (acct, launch) to fixed CLI args before
	// falling back to LoginArgs. Used e.g. for Copilot's ACP terminal-auth args.
	ResolveLoginArgs func(acct chat.Account, launch string) ([]string, bool)
	// ExpectedEmail, when set, returns the previously known email for an account
	// (empty if unknown). If non-empty and the post-login StatusProbe reports a
	// different email, sign-in fails with an identity mismatch error.
	ExpectedEmail func(accountID string) string
	// StartPty spawns the login process inside a PTY.
	StartPty func(ctx context.Context, spec LaunchSpec) (Pty, error)
	// StatusProbe runs the authoritative login status check for acct.
	// Success is always decided by this probe, never by screen text.
	StatusProbe func(ctx context.Context, acct chat.Account) protocol.AgentAccount
	// OnCapabilitiesRefresh is called immediately after StatusProbe so the worker
	// pushes updated capabilities to the hub.
	OnCapabilitiesRefresh func(accountID string)
	// Version returns `<agent> --version` output for version_range matching.
	// Defaults to running `<binary> --version` with a 5 s cap.
	Version func(ctx context.Context, acct chat.Account) string
	// OnEvent receives every AgentLoginEvent for delivery to the requesting session.
	OnEvent func(ev protocol.AgentLoginEvent)
	// OnPtyFrame delivers live PTY frames during handover (never written to scrollback).
	OnPtyFrame func(frameType byte, ptyID string, data []byte)
	// Flows is the initial list of compiled declarative login flows, tried in order.
	Flows []*CompiledFlow
	// SessionTimeout bounds one login attempt (default 10 minutes).
	SessionTimeout time.Duration
	// SelectTimeout bounds screen_pattern matching when selecting among flows (default 5 s).
	SelectTimeout time.Duration
	// Cols and Rows set the initial PTY and VT size (default 1000x40).
	Cols uint16
	Rows uint16
	// DisableShim skips creating the on-disk BROWSER shim (for unit tests).
	DisableShim bool
	// Logger logs lifecycle metadata only; URLs and codes are never logged.
	Logger *slog.Logger
}

// Engine runs declarative PTY sign-in flows for agent accounts.
type Engine struct {
	opts Options

	mu        sync.Mutex
	flows     []*CompiledFlow
	byAccount map[string]*session // at most one pending login per account
	byLoginID map[string]*session
	byPtyID   map[string]*session
	wg        sync.WaitGroup
}

// NewEngine creates a login engine with opts.
func NewEngine(opts Options) *Engine {
	if opts.LoginArgs == nil {
		opts.LoginArgs = chat.LoginCommandArgs
	}
	if opts.Version == nil {
		opts.Version = defaultAgentVersion
	}
	if opts.SessionTimeout <= 0 {
		opts.SessionTimeout = DefaultSessionTimeout
	}
	if opts.SelectTimeout <= 0 {
		opts.SelectTimeout = 5 * time.Second
	}
	if opts.Cols == 0 {
		opts.Cols = DefaultCols
	}
	if opts.Rows == 0 {
		opts.Rows = DefaultRows
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	flows := make([]*CompiledFlow, len(opts.Flows))
	copy(flows, opts.Flows)
	return &Engine{
		opts:      opts,
		flows:     flows,
		byAccount: map[string]*session{},
		byLoginID: map[string]*session{},
		byPtyID:   map[string]*session{},
	}
}

// RegisterFlow appends a validated declarative flow to the engine.
func (e *Engine) RegisterFlow(f *CompiledFlow) {
	if f == nil {
		return
	}
	e.mu.Lock()
	e.flows = append(e.flows, f)
	e.mu.Unlock()
}

// Start launches a login flow for req.AccountID. Any existing pending login for the
// same account is superseded and its PTY is killed.
func (e *Engine) Start(req protocol.AgentLoginStart) (string, error) {
	accountID := strings.TrimSpace(req.AccountID)
	loginID := strings.TrimSpace(req.LoginID)
	if loginID == "" {
		loginID = uuid.NewString()
	}
	if accountID == "" {
		e.emit(protocol.AgentLoginEvent{
			LoginID: loginID,
			Kind:    protocol.LoginEventError,
			Message: "account_id is required",
			At:      time.Now().UTC(),
		})
		return loginID, errors.New("account_id is required")
	}
	if e.opts.ResolveAccount == nil || e.opts.StartPty == nil || e.opts.StatusProbe == nil {
		e.emit(protocol.AgentLoginEvent{
			LoginID:   loginID,
			AccountID: accountID,
			Kind:      protocol.LoginEventError,
			Message:   "login engine is not configured",
			At:        time.Now().UTC(),
		})
		return loginID, errors.New("login engine is not configured")
	}

	acct, err := e.opts.ResolveAccount(accountID)
	if err != nil {
		e.emit(protocol.AgentLoginEvent{
			LoginID:   loginID,
			AccountID: accountID,
			Kind:      protocol.LoginEventError,
			Message:   err.Error(),
			At:        time.Now().UTC(),
		})
		return loginID, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), e.opts.SessionTimeout)
	s := &session{
		engine:    e,
		loginID:   loginID,
		accountID: accountID,
		acct:      acct,
		ctx:       ctx,
		cancel:    cancel,
		codeCh:    make(chan string, 1),
		shimURLCh: make(chan string, 4),
		screenCh:  make(chan struct{}, 1),
		ptyDone:   make(chan struct{}),
	}

	var prev *session
	e.mu.Lock()
	if old, ok := e.byAccount[accountID]; ok {
		prev = old
		delete(e.byAccount, accountID)
		delete(e.byLoginID, old.loginID)
		if old.ptyID != "" {
			delete(e.byPtyID, old.ptyID)
		}
	}
	e.byAccount[accountID] = s
	e.byLoginID[loginID] = s
	e.mu.Unlock()

	if prev != nil {
		prev.stop("superseded")
	}

	e.opts.Logger.Info("agent login started", "login_id", loginID, "account_id", accountID, "agent", acct.Agent)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		s.run()
	}()
	return loginID, nil
}

// SubmitCode delivers a user-pasted authorization code to the matching login session.
// The code is never logged.
func (e *Engine) SubmitCode(req protocol.AgentLoginCode) error {
	s := e.findSession(req.LoginID, req.AccountID)
	if s == nil {
		return errors.New("no active login session")
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		return errors.New("code is required")
	}
	if err := validUserCode(code); err != nil {
		return err
	}
	select {
	case s.codeCh <- code:
		return nil
	default:
		// Replace any unread queued code.
		select {
		case <-s.codeCh:
		default:
		}
		select {
		case s.codeCh <- code:
			return nil
		default:
			return errors.New("login session is not accepting a code")
		}
	}
}

// Cancel stops the matching login session and kills its PTY.
func (e *Engine) Cancel(req protocol.AgentLoginCancel) bool {
	s := e.findSession(req.LoginID, req.AccountID)
	if s == nil {
		return false
	}
	e.removeSession(s)
	s.stop("cancelled")
	return true
}

// SubscribePty attaches a live handover PTY stream. It returns false if ptyID is not
// an active handover PTY.
func (e *Engine) SubscribePty(ptyID string) bool {
	e.mu.Lock()
	s := e.byPtyID[ptyID]
	e.mu.Unlock()
	if s == nil {
		return false
	}
	s.subscribed.Store(true)
	if e.opts.OnPtyFrame != nil && s.screen != nil {
		// Send the current VT render as an initial snapshot directly to the requesting
		// session (never written to scrollback or disk).
		snap := s.screen.Render()
		if snap != "" {
			e.opts.OnPtyFrame(protocol.FramePtySnapshot, ptyID, []byte(snap))
		}
	}
	return true
}

// UnsubscribePty detaches from a handover PTY stream.
func (e *Engine) UnsubscribePty(ptyID string) {
	e.mu.Lock()
	s := e.byPtyID[ptyID]
	e.mu.Unlock()
	if s != nil {
		s.subscribed.Store(false)
	}
}

// WriteStdin forwards user keystrokes to a handover PTY.
func (e *Engine) WriteStdin(ptyID string, data []byte) error {
	e.mu.Lock()
	s := e.byPtyID[ptyID]
	e.mu.Unlock()
	if s == nil {
		return errors.New("login PTY not found")
	}
	s.ptyMu.Lock()
	p := s.pty
	s.ptyMu.Unlock()
	if p == nil {
		return errors.New("login PTY closed")
	}
	_, err := p.Write(data)
	return err
}

// ResizePty resizes a handover PTY and its VT emulator.
func (e *Engine) ResizePty(ptyID string, cols, rows uint16) error {
	e.mu.Lock()
	s := e.byPtyID[ptyID]
	e.mu.Unlock()
	if s == nil {
		return errors.New("login PTY not found")
	}
	if s.screen != nil && cols > 0 && rows > 0 {
		s.screen.Resize(int(cols), int(rows))
	}
	s.ptyMu.Lock()
	p := s.pty
	s.ptyMu.Unlock()
	if p == nil {
		return errors.New("login PTY closed")
	}
	return p.Resize(cols, rows)
}

// Shutdown cancels every active login session, kills their PTYs, and waits for cleanup.
func (e *Engine) Shutdown() {
	e.mu.Lock()
	all := make([]*session, 0, len(e.byLoginID))
	for _, s := range e.byLoginID {
		all = append(all, s)
	}
	e.byAccount = map[string]*session{}
	e.byLoginID = map[string]*session{}
	e.byPtyID = map[string]*session{}
	e.mu.Unlock()

	for _, s := range all {
		s.stop("shutdown")
	}
	e.wg.Wait()
}

// ActiveCount returns the number of currently active login sessions (for tests).
func (e *Engine) ActiveCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.byLoginID)
}

func (e *Engine) findSession(loginID, accountID string) *session {
	e.mu.Lock()
	defer e.mu.Unlock()
	if loginID != "" {
		if s, ok := e.byLoginID[loginID]; ok {
			return s
		}
	}
	if accountID != "" {
		if s, ok := e.byAccount[accountID]; ok {
			return s
		}
	}
	return nil
}

func (e *Engine) removeSession(s *session) {
	e.mu.Lock()
	if e.byAccount[s.accountID] == s {
		delete(e.byAccount, s.accountID)
	}
	if e.byLoginID[s.loginID] == s {
		delete(e.byLoginID, s.loginID)
	}
	if s.ptyID != "" && e.byPtyID[s.ptyID] == s {
		delete(e.byPtyID, s.ptyID)
	}
	e.mu.Unlock()
}

func (e *Engine) emit(ev protocol.AgentLoginEvent) {
	if e.opts.OnEvent != nil {
		e.opts.OnEvent(ev)
	}
}

func (e *Engine) candidateFlows(ctx context.Context, acct chat.Account) []*CompiledFlow {
	e.mu.Lock()
	var agentFlows []*CompiledFlow
	needVersion := false
	for _, f := range e.flows {
		if f.Agent == acct.Agent {
			agentFlows = append(agentFlows, f)
			if len(f.versionRange) > 0 {
				needVersion = true
			}
		}
	}
	e.mu.Unlock()

	var ver string
	if needVersion {
		ver = e.opts.Version(ctx, acct)
	}
	var out []*CompiledFlow
	for _, f := range agentFlows {
		if f.MatchesVersion(ver) {
			out = append(out, f)
		}
	}
	return out
}

// --- per-login session ------------------------------------------------------------

type session struct {
	engine        *Engine
	loginID       string
	accountID     string
	acct          chat.Account
	expectedEmail string

	ctx    context.Context
	cancel context.CancelFunc

	stopMu     sync.Mutex
	stopReason string

	ptyMu sync.Mutex
	pty   Pty
	ptyID string

	screen     *Screen
	handover   atomic.Bool
	subscribed atomic.Bool

	codeCh    chan string
	shimURLCh chan string
	screenCh  chan struct{}
	ptyDone   chan struct{}
}

func (s *session) stop(reason string) {
	s.stopMu.Lock()
	if s.stopReason == "" {
		s.stopReason = reason
	}
	s.stopMu.Unlock()
	s.cancel()
	s.killPty()
}

func (s *session) getStopReason() string {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	return s.stopReason
}

func (s *session) killPty() {
	s.ptyMu.Lock()
	p := s.pty
	s.ptyMu.Unlock()
	if p != nil {
		_ = p.Terminate()
		_ = p.Close()
	}
}

func (s *session) emitEvent(kind string, mutate func(*protocol.AgentLoginEvent)) {
	ev := protocol.AgentLoginEvent{
		LoginID:   s.loginID,
		AccountID: s.accountID,
		Kind:      kind,
		At:        time.Now().UTC(),
	}
	if mutate != nil {
		mutate(&ev)
	}
	s.engine.emit(ev)
}

func (s *session) run() {
	defer func() {
		s.cancel()
		s.killPty()
		s.engine.removeSession(s)
	}()

	if s.engine.opts.ExpectedEmail != nil {
		s.expectedEmail = strings.TrimSpace(s.engine.opts.ExpectedEmail(s.accountID))
	}

	candidates := s.engine.candidateFlows(s.ctx, s.acct)
	launchName := "login"
	if len(candidates) > 0 {
		launchName = candidates[0].Launch
	}
	var (
		launchArgs []string
		ok         bool
	)
	if s.engine.opts.ResolveLoginArgs != nil {
		launchArgs, ok = s.engine.opts.ResolveLoginArgs(s.acct, launchName)
	}
	if !ok {
		launchArgs, ok = s.engine.opts.LoginArgs(s.acct.Agent, launchName)
	}
	if !ok {
		s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
			ev.Message = fmt.Sprintf("no login command registered for agent %q (%q)", s.acct.Agent, launchName)
		})
		return
	}

	var shim *browserShim
	if !s.engine.opts.DisableShim {
		var err error
		shim, err = newBrowserShim()
		if err != nil {
			s.engine.opts.Logger.Warn("failed to create BROWSER shim", "login_id", s.loginID, "err", err)
		} else {
			defer shim.Close()
		}
	}

	baseEnv := chat.AccountEnviron(os.Environ(), s.acct)
	env := buildLoginEnv(baseEnv, shim.Path())
	fullArgs := append(append([]string(nil), s.acct.ArgsPrefix...), launchArgs...)

	p, err := s.engine.opts.StartPty(s.ctx, LaunchSpec{
		Binary: s.acct.Binary,
		Args:   fullArgs,
		Env:    env,
		Cols:   s.engine.opts.Cols,
		Rows:   s.engine.opts.Rows,
	})
	if err != nil {
		s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
			ev.Message = "failed to start login process: " + err.Error()
		})
		return
	}

	s.ptyMu.Lock()
	s.pty = p
	s.ptyMu.Unlock()

	s.screen = NewScreen(int(s.engine.opts.Cols), int(s.engine.opts.Rows))
	defer s.screen.Close()

	// Forward VT query responses (such as DSR cursor position) back to the PTY.
	var auxWG sync.WaitGroup
	auxWG.Add(1)
	go func() {
		defer auxWG.Done()
		buf := make([]byte, 256)
		for {
			n, rerr := s.screen.Read(buf)
			if n > 0 {
				_, _ = p.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Watch the BROWSER shim for any URLs handed to it.
	if shim != nil {
		auxWG.Add(1)
		go func() {
			defer auxWG.Done()
			shim.Watch(s.ctx, s.shimURLCh)
		}()
	}

	// Pump PTY output into the VT screen (and to the requesting session during handover).
	auxWG.Add(1)
	go func() {
		defer auxWG.Done()
		defer close(s.ptyDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := p.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				_, _ = s.screen.Write(chunk)
				select {
				case s.screenCh <- struct{}{}:
				default:
				}
				if s.handover.Load() && s.subscribed.Load() && s.engine.opts.OnPtyFrame != nil {
					s.engine.opts.OnPtyFrame(protocol.FramePtyData, s.ptyID, chunk)
				}
			}
			if rerr != nil {
				_, _ = p.Wait()
				return
			}
		}
	}()
	defer func() {
		s.killPty()
		_ = s.screen.Close()
		auxWG.Wait()
	}()

	// Select a flow (or hand over immediately if no flows are registered).
	flow, reason := s.selectFlow(candidates)
	if flow == nil {
		if s.ctx.Err() != nil {
			s.emitCancelledOrTimedOut()
			return
		}
		if s.isPtyDone() {
			s.finishWithProbe()
			return
		}
		s.runHandover(reason)
		return
	}

	// Execute the declarative state machine.
	outcome, handoverReason := s.runFlow(flow)
	switch outcome {
	case outcomeDone:
		s.finishWithProbe()
	case outcomeHandover:
		if s.isPtyDone() {
			s.finishWithProbe()
			return
		}
		s.runHandover(handoverReason)
	case outcomeStopped:
		s.emitCancelledOrTimedOut()
	}
}

type flowOutcome int

const (
	outcomeDone flowOutcome = iota
	outcomeHandover
	outcomeStopped
)

func (s *session) isPtyDone() bool {
	select {
	case <-s.ptyDone:
		return true
	default:
		return false
	}
}

// selectFlow picks the first candidate flow whose screen_pattern matches the rendered screen.
func (s *session) selectFlow(candidates []*CompiledFlow) (*CompiledFlow, string) {
	if len(candidates) == 0 {
		return nil, "no automated login flow for this agent; terminal ready for interactive sign-in"
	}
	if candidates[0].screenPattern == nil {
		return candidates[0], ""
	}

	timer := time.NewTimer(s.engine.opts.SelectTimeout)
	defer timer.Stop()

	for {
		text := s.screen.Text()
		for _, cf := range candidates {
			if cf.screenPattern != nil && cf.MatchesScreen(text) {
				return cf, ""
			}
		}
		select {
		case <-s.ctx.Done():
			return nil, ""
		case <-s.ptyDone:
			// Check one final time in case output arrived right before exit.
			text = s.screen.Text()
			for _, cf := range candidates {
				if cf.screenPattern != nil && cf.MatchesScreen(text) {
					return cf, ""
				}
			}
			return nil, ""
		case <-s.screenCh:
		case <-timer.C:
			// Fall back to the first candidate without a screen_pattern, if any.
			for _, cf := range candidates {
				if cf.screenPattern == nil {
					return cf, ""
				}
			}
			return nil, "unrecognized login screen; terminal ready for interactive sign-in"
		}
	}
}

func (s *session) runFlow(flow *CompiledFlow) (flowOutcome, string) {
	stateName := flow.InitialState
	var waitAfterSeq uint64
	var (
		lastShimURL      string
		emittedURL       string
		emittedCode      string
		emittedNeedsCode bool
	)

	emitURL := func(u string) {
		if u == "" || u == emittedURL {
			return
		}
		emittedURL = u
		s.emitEvent(protocol.LoginEventURL, func(ev *protocol.AgentLoginEvent) {
			ev.URL = u
		})
	}
	emitCode := func(c string) {
		if c == "" || c == emittedCode {
			return
		}
		emittedCode = c
		s.emitEvent(protocol.LoginEventUserCode, func(ev *protocol.AgentLoginEvent) {
			ev.UserCode = c
		})
	}
	emitNeedsCode := func() {
		if emittedNeedsCode {
			return
		}
		emittedNeedsCode = true
		s.emitEvent(protocol.LoginEventNeedsCode, func(ev *protocol.AgentLoginEvent) {
			ev.NeedsCode = true
		})
	}
	acceptShimURL := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if flow.urlRe != nil {
			u = cleanURL(extractMatch(flow.urlRe, u))
			if u == "" {
				return
			}
		}
		lastShimURL = u
		emitURL(u)
	}

	for {
		st, ok := flow.states[stateName]
		if !ok {
			return outcomeHandover, "invalid login flow state; terminal ready for interactive sign-in"
		}

		stepTimer := time.NewTimer(st.timeout)

		if st.waitForCode {
			// Wait for the user to submit a code via agent.login.code.
			var gotCode string
			waiting := true
			for waiting {
				select {
				case <-s.ctx.Done():
					stepTimer.Stop()
					return outcomeStopped, ""
				case <-s.ptyDone:
					stepTimer.Stop()
					return outcomeDone, ""
				case u := <-s.shimURLCh:
					acceptShimURL(u)
				case code := <-s.codeCh:
					gotCode = code
					waiting = false
				case <-stepTimer.C:
					return outcomeHandover, "timed out waiting for authorization code; terminal ready for interactive sign-in"
				}
			}
			stepTimer.Stop()

			if err := s.writeTokens(st.send, gotCode); err != nil {
				return outcomeHandover, "failed to send code to login terminal; terminal ready for interactive sign-in"
			}
			if st.done {
				return outcomeDone, ""
			}
			stateName = st.next
			continue
		}

		// Normal state: evaluate transitions against rendered VT screen.
		matched := false
		for !matched {
			for waitAfterSeq > 0 && s.screen.Version() <= waitAfterSeq {
				select {
				case <-s.ctx.Done():
					stepTimer.Stop()
					return outcomeStopped, ""
				case <-s.ptyDone:
					stepTimer.Stop()
					return outcomeDone, ""
				case u := <-s.shimURLCh:
					acceptShimURL(u)
				case <-s.screenCh:
				case <-stepTimer.C:
					return outcomeHandover, fmt.Sprintf("login step %q timed out; terminal ready for interactive sign-in", stateName)
				}
			}
			waitAfterSeq = 0
			text := s.screen.Text()
			for _, tr := range st.transitions {
				if !tr.match.MatchString(text) {
					continue
				}
				for _, e := range tr.emit {
					switch e {
					case "url":
						emitURL(s.screen.ExtractURL(flow.urlRe, lastShimURL))
					case "code":
						emitCode(s.screen.ExtractUserCode(flow.userCodeRe))
					case "needs_code":
						emitNeedsCode()
					}
				}
				beforeWriteSeq := s.screen.Version()
				if err := s.writeTokens(tr.send, ""); err != nil {
					stepTimer.Stop()
					return outcomeHandover, "failed to send keys to login terminal; terminal ready for interactive sign-in"
				}
				stepTimer.Stop()
				if tr.handover {
					return outcomeHandover, "login flow requested interactive handover"
				}
				if tr.done {
					return outcomeDone, ""
				}
				// On a self-transition, wait for new PTY output after sending keys so
				// the engine never busy-loops on the unchanged screen.
				if tr.next == stateName {
					waitAfterSeq = beforeWriteSeq
				}
				stateName = tr.next
				matched = true
				break
			}
			if matched {
				break
			}
			if flow.needsCodeRe != nil && !emittedNeedsCode && flow.needsCodeRe.MatchString(text) {
				emitNeedsCode()
			}

			select {
			case <-s.ctx.Done():
				stepTimer.Stop()
				return outcomeStopped, ""
			case <-s.ptyDone:
				// One final check of the screen before concluding the PTY exited.
				text = s.screen.Text()
				for _, tr := range st.transitions {
					if tr.match.MatchString(text) {
						for _, e := range tr.emit {
							switch e {
							case "url":
								emitURL(s.screen.ExtractURL(flow.urlRe, lastShimURL))
							case "code":
								emitCode(s.screen.ExtractUserCode(flow.userCodeRe))
							case "needs_code":
								emitNeedsCode()
							}
						}
						break
					}
				}
				stepTimer.Stop()
				return outcomeDone, ""
			case u := <-s.shimURLCh:
				acceptShimURL(u)
			case <-s.screenCh:
			case <-stepTimer.C:
				return outcomeHandover, fmt.Sprintf("login step %q timed out; terminal ready for interactive sign-in", stateName)
			}
		}
	}
}

func (s *session) writeTokens(tokens []sendToken, userCode string) error {
	s.ptyMu.Lock()
	p := s.pty
	s.ptyMu.Unlock()
	if p == nil {
		return errors.New("PTY closed")
	}
	for _, tok := range tokens {
		var data []byte
		if tok.isUserCode {
			data = []byte(userCode)
		} else {
			data = tok.bytes
		}
		if len(data) == 0 {
			continue
		}
		if _, err := p.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// runHandover exposes the live PTY to the requesting session until the process exits
// or the login session is cancelled or times out.
func (s *session) runHandover(reason string) {
	ptyID := uuid.NewString()
	s.engine.mu.Lock()
	s.ptyID = ptyID
	s.engine.byPtyID[ptyID] = s
	s.engine.mu.Unlock()
	s.handover.Store(true)

	s.engine.opts.Logger.Info("agent login handed over to interactive PTY", "login_id", s.loginID, "account_id", s.accountID, "pty_id", ptyID)

	s.emitEvent(protocol.LoginEventHandover, func(ev *protocol.AgentLoginEvent) {
		ev.PtyID = ptyID
		ev.Message = reason
	})

	for {
		select {
		case <-s.ctx.Done():
			s.emitCancelledOrTimedOut()
			return
		case <-s.ptyDone:
			s.finishWithProbe()
			return
		case u := <-s.shimURLCh:
			// Surface URLs caught by BROWSER shim even during handover.
			s.emitEvent(protocol.LoginEventURL, func(ev *protocol.AgentLoginEvent) {
				ev.URL = u
			})
		}
	}
}

// finishWithProbe decides sign-in success solely via the authoritative login status probe
// and immediately triggers a capabilities refresh.
func (s *session) finishWithProbe() {
	// Stop the login PTY before probing so the CLI releases any lock/keychain state.
	s.killPty()

	probeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res := s.engine.opts.StatusProbe(probeCtx, s.acct)
	if s.engine.opts.OnCapabilitiesRefresh != nil {
		s.engine.opts.OnCapabilitiesRefresh(s.accountID)
	}

	if res.Auth.State == protocol.AuthOK || res.Auth.State == protocol.AuthExpiring {
		if s.expectedEmail != "" && res.Auth.Email != "" && !strings.EqualFold(s.expectedEmail, res.Auth.Email) {
			s.engine.opts.Logger.Warn("agent login signed in as unexpected identity", "login_id", s.loginID, "account_id", s.accountID)
			s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
				ev.Message = fmt.Sprintf("signed in as %s, expected %s for account %s", res.Auth.Email, s.expectedEmail, s.accountID)
			})
			return
		}
		s.engine.opts.Logger.Info("agent login succeeded", "login_id", s.loginID, "account_id", s.accountID)
		s.emitEvent(protocol.LoginEventDone, nil)
		return
	}

	s.engine.opts.Logger.Info("agent login did not verify via status probe", "login_id", s.loginID, "account_id", s.accountID, "auth_state", res.Auth.State)
	s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
		ev.Message = "sign-in did not complete: login status probe reports " + string(res.Auth.State)
	})
}

func (s *session) emitCancelledOrTimedOut() {
	reason := s.getStopReason()
	switch reason {
	case "superseded":
		s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
			ev.Message = "sign-in superseded by a newer request"
		})
	case "cancelled":
		s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
			ev.Message = "sign-in cancelled"
		})
	case "shutdown":
		// Worker shutting down; no event needed.
	default:
		if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
			s.engine.opts.Logger.Info("agent login timed out", "login_id", s.loginID, "account_id", s.accountID)
			s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
				ev.Message = "sign-in timed out"
			})
		}
	}
}

// defaultAgentVersion runs `<binary> --version` with a 5 s cap to support version_range
// flow selection. Output is parsed only, never logged.
func defaultAgentVersion(ctx context.Context, acct chat.Account) string {
	if acct.Binary == "" {
		return ""
	}
	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append(append([]string(nil), acct.ArgsPrefix...), "--version")
	cmd := executil.CommandContext(vctx, acct.Binary, args...)
	cmd.Env = chat.AccountEnviron(os.Environ(), acct)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	_ = cmd.Run()
	return strings.TrimSpace(buf.String())
}

// maxUserCodeLen bounds a pasted code; Claude's paste codes (code#state) are the longest.
const maxUserCodeLen = 2048

// validUserCode refuses a code that could do more than fill in the code field: control
// characters (Enter, Esc, Ctrl-C...) would submit or steer the agent's own prompt.
func validUserCode(code string) error {
	if len(code) > maxUserCodeLen {
		return errors.New("code is too long")
	}
	for _, r := range code {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return errors.New("code contains control characters")
		}
	}
	return nil
}
