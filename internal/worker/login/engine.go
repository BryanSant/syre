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
	// StartPty spawns the login process inside a PTY.
	StartPty func(ctx context.Context, spec LaunchSpec) (Pty, error)
	// StatusProbe runs the authoritative login status check for acct.
	// Success is always decided by this probe, never by screen text.
	StatusProbe func(ctx context.Context, acct chat.Account) protocol.AgentAccount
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
	// ExitGrace is how long a CLI whose screen says it signed in gets to end by itself
	// before it is stopped (default 10 s): it prints that before it has finished saving
	// the sign-in, and a CLI stopped in between leaves files its own status command
	// cannot read.
	ExitGrace time.Duration
	// ProbeRetries and ProbeGap: a status probe that cannot tell (unknown) is asked
	// again this many times, this far apart (default 3 times, 2 s).
	ProbeRetries int
	ProbeGap     time.Duration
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
	if opts.ExitGrace <= 0 {
		opts.ExitGrace = 10 * time.Second
	}
	if opts.ProbeRetries <= 0 {
		opts.ProbeRetries = 3
	}
	if opts.ProbeGap <= 0 {
		opts.ProbeGap = 2 * time.Second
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
	s.stop("canceled")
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
	engine    *Engine
	loginID   string
	accountID string
	acct      chat.Account

	ctx    context.Context
	cancel context.CancelFunc

	stopMu     sync.Mutex
	stopReason string

	ptyMu sync.Mutex
	pty   Pty
	ptyID string

	// flowKind is the selected flow's kind, stamped on every event emitted after
	// selection. Set and read only on the drive goroutine.
	flowKind protocol.LoginFlowKind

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

func (s *session) emitEvent(kind protocol.LoginEventKind, mutate func(*protocol.AgentLoginEvent)) {
	ev := protocol.AgentLoginEvent{
		LoginID:   s.loginID,
		AccountID: s.accountID,
		Kind:      kind,
		Flow:      s.flowKind,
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

	candidates := s.engine.candidateFlows(s.ctx, s.acct)
	launchArgs, ok := s.resolveLaunchArgs(candidates)
	if !ok {
		return
	}

	shim := s.newShim()
	if shim != nil {
		defer shim.Close()
	}

	p, ok := s.startLoginPty(launchArgs, shim)
	if !ok {
		return
	}

	s.ptyMu.Lock()
	s.pty = p
	s.ptyMu.Unlock()

	s.screen = NewScreen(int(s.engine.opts.Cols), int(s.engine.opts.Rows))
	defer s.screen.Close()

	var auxWG sync.WaitGroup
	s.startPumps(p, shim, &auxWG)
	defer func() {
		s.killPty()
		s.screen.Close()
		auxWG.Wait()
	}()

	s.drive(candidates)
}

// resolveLaunchArgs resolves the login command's arguments for the first
// candidate flow's launch entry (or "login"); on failure it emits an error event.
func (s *session) resolveLaunchArgs(candidates []*CompiledFlow) ([]string, bool) {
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
		return nil, false
	}
	return launchArgs, true
}

// newShim creates the BROWSER shim unless it is disabled; it returns nil when
// disabled or when creating it failed (which is logged).
func (s *session) newShim() *browserShim {
	if s.engine.opts.DisableShim {
		return nil
	}
	shim, err := newBrowserShim()
	if err != nil {
		s.engine.opts.Logger.Warn("failed to create BROWSER shim", "login_id", s.loginID, "err", err)
		return nil
	}
	return shim
}

// startLoginPty starts the login command in a PTY; on failure it emits an error event.
func (s *session) startLoginPty(launchArgs []string, shim *browserShim) (Pty, bool) {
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
		return nil, false
	}
	return p, true
}

// startPumps starts the goroutines that forward VT query responses to the PTY,
// watch the BROWSER shim, and pump PTY output into the screen, all tracked by auxWG.
func (s *session) startPumps(p Pty, shim *browserShim, auxWG *sync.WaitGroup) {
	// Forward VT query responses (such as DSR cursor position) back to the PTY.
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
		s.pumpPty(p)
	}()
}

// pumpPty copies PTY output into the VT screen, signals screenCh, and forwards
// chunks to the requesting session during handover, until the PTY read fails.
func (s *session) pumpPty(p Pty) {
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
}

// drive selects a flow and runs it, then finishes, hands over, or reports the
// stop; with no matching flow it hands over immediately.
func (s *session) drive(candidates []*CompiledFlow) {
	// Select a flow (or hand over immediately if no flows are registered).
	flow, reason := s.selectFlow(candidates)
	if flow == nil {
		if s.ctx.Err() != nil {
			s.emitCanceledOrTimedOut()
			return
		}
		if s.isPtyDone() {
			s.finishWithProbe()
			return
		}
		s.runHandover(reason)
		return
	}

	s.flowKind = flow.Kind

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
		s.emitCanceledOrTimedOut()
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

// flowRun is the state of one declarative login flow while session.runFlow drives it.
type flowRun struct {
	s                *session
	flow             *CompiledFlow
	stateName        string
	waitAfterSeq     uint64
	lastShimURL      string
	emittedURL       string
	emittedCode      string
	emittedNeedsCode bool
}

func (s *session) runFlow(flow *CompiledFlow) (flowOutcome, string) {
	r := &flowRun{s: s, flow: flow, stateName: flow.InitialState}
	for {
		st, ok := flow.states[r.stateName]
		if !ok {
			return outcomeHandover, "invalid login flow state; terminal ready for interactive sign-in"
		}

		stepTimer := time.NewTimer(st.timeout)

		var (
			outcome flowOutcome
			reason  string
			done    bool
		)
		if st.waitForCode {
			outcome, reason, done = r.codeState(st, stepTimer)
		} else {
			outcome, reason, done = r.screenState(st, stepTimer)
		}
		if done {
			return outcome, reason
		}
	}
}

// emitURL emits a login URL event once per distinct non-empty URL.
func (r *flowRun) emitURL(u string) {
	if u == "" || u == r.emittedURL {
		return
	}
	r.emittedURL = u
	r.s.emitEvent(protocol.LoginEventURL, func(ev *protocol.AgentLoginEvent) {
		ev.URL = u
	})
}

// emitCode emits a user-code event once per distinct non-empty code.
func (r *flowRun) emitCode(c string) {
	if c == "" || c == r.emittedCode {
		return
	}
	r.emittedCode = c
	r.s.emitEvent(protocol.LoginEventUserCode, func(ev *protocol.AgentLoginEvent) {
		ev.UserCode = c
	})
}

// emitNeedsCode emits the needs-code event at most once per flow.
func (r *flowRun) emitNeedsCode() {
	if r.emittedNeedsCode {
		return
	}
	r.emittedNeedsCode = true
	r.s.emitEvent(protocol.LoginEventNeedsCode, func(ev *protocol.AgentLoginEvent) {
		ev.NeedsCode = true
	})
}

// acceptShimURL records a URL handed to the BROWSER shim (filtered through the
// flow's URL extractor, if any) and emits it.
func (r *flowRun) acceptShimURL(u string) {
	u = strings.TrimSpace(u)
	if u == "" {
		return
	}
	if r.flow.urlRe != nil {
		u = cleanURL(extractMatch(r.flow.urlRe, u))
		if u == "" {
			return
		}
	}
	r.lastShimURL = u
	r.emitURL(u)
}

// emitFor emits every event a matched transition declares.
func (r *flowRun) emitFor(tr compiledTransition) {
	for _, e := range tr.emit {
		switch e {
		case "url":
			r.emitURL(r.s.screen.ExtractURL(r.flow.urlRe, r.lastShimURL))
		case "code":
			r.emitCode(r.s.screen.ExtractUserCode(r.flow.userCodeRe))
		case "needs_code":
			r.emitNeedsCode()
		}
	}
}

// codeState runs a wait_for_code state: it waits for the user's code, sends it,
// and either ends the flow (done) or moves to the state's next state.
func (r *flowRun) codeState(st compiledState, stepTimer *time.Timer) (flowOutcome, string, bool) {
	s := r.s
	// Wait for the user to submit a code via agent.login.code.
	var gotCode string
	waiting := true
	for waiting {
		select {
		case <-s.ctx.Done():
			stepTimer.Stop()
			return outcomeStopped, "", true
		case <-s.ptyDone:
			stepTimer.Stop()
			return outcomeDone, "", true
		case u := <-s.shimURLCh:
			r.acceptShimURL(u)
		case code := <-s.codeCh:
			gotCode = code
			waiting = false
		case <-stepTimer.C:
			return outcomeHandover, "timed out waiting for authorization code; terminal ready for interactive sign-in", true
		}
	}
	stepTimer.Stop()

	if err := s.writeTokens(st.send, gotCode); err != nil {
		return outcomeHandover, "failed to send code to login terminal; terminal ready for interactive sign-in", true
	}
	if st.done {
		return outcomeDone, "", true
	}
	r.stateName = st.next
	return 0, "", false
}

// screenState runs a normal state: it evaluates the state's transitions against
// the rendered VT screen until one matches (moving on or ending the flow), the
// PTY exits, the session stops, or the step times out; done reports the flow ended.
func (r *flowRun) screenState(st compiledState, stepTimer *time.Timer) (flowOutcome, string, bool) {
	s := r.s
	for {
		if outcome, reason, done := r.awaitNewOutput(stepTimer); done {
			return outcome, reason, true
		}
		r.waitAfterSeq = 0
		text := s.screen.Text()
		for _, tr := range st.transitions {
			if !tr.match.MatchString(text) {
				continue
			}
			return r.takeTransition(tr, stepTimer)
		}
		if r.flow.needsCodeRe != nil && !r.emittedNeedsCode && r.flow.needsCodeRe.MatchString(text) {
			r.emitNeedsCode()
		}

		select {
		case <-s.ctx.Done():
			stepTimer.Stop()
			return outcomeStopped, "", true
		case <-s.ptyDone:
			// One final check of the screen before concluding the PTY exited.
			text = s.screen.Text()
			for _, tr := range st.transitions {
				if tr.match.MatchString(text) {
					r.emitFor(tr)
					break
				}
			}
			stepTimer.Stop()
			return outcomeDone, "", true
		case u := <-s.shimURLCh:
			r.acceptShimURL(u)
		case <-s.screenCh:
		case <-stepTimer.C:
			return outcomeHandover, fmt.Sprintf("login step %q timed out; terminal ready for interactive sign-in", r.stateName), true
		}
	}
}

// awaitNewOutput blocks, after a self-transition, until the screen has changed
// since the keys were sent; done reports that the flow ended while waiting.
func (r *flowRun) awaitNewOutput(stepTimer *time.Timer) (flowOutcome, string, bool) {
	s := r.s
	for r.waitAfterSeq > 0 && s.screen.Version() <= r.waitAfterSeq {
		select {
		case <-s.ctx.Done():
			stepTimer.Stop()
			return outcomeStopped, "", true
		case <-s.ptyDone:
			stepTimer.Stop()
			return outcomeDone, "", true
		case u := <-s.shimURLCh:
			r.acceptShimURL(u)
		case <-s.screenCh:
		case <-stepTimer.C:
			return outcomeHandover, fmt.Sprintf("login step %q timed out; terminal ready for interactive sign-in", r.stateName), true
		}
	}
	return 0, "", false
}

// takeTransition performs a matched transition's emits and keys, then ends the
// flow (done) or moves to the transition's next state.
func (r *flowRun) takeTransition(tr compiledTransition, stepTimer *time.Timer) (flowOutcome, string, bool) {
	s := r.s
	r.emitFor(tr)
	beforeWriteSeq := s.screen.Version()
	if err := s.writeTokens(tr.send, ""); err != nil {
		stepTimer.Stop()
		return outcomeHandover, "failed to send keys to login terminal; terminal ready for interactive sign-in", true
	}
	stepTimer.Stop()
	if tr.handover {
		return outcomeHandover, "login flow requested interactive handover", true
	}
	if tr.done {
		return outcomeDone, "", true
	}
	// On a self-transition, wait for new PTY output after sending keys so
	// the engine never busy-loops on the unchanged screen.
	if tr.next == r.stateName {
		r.waitAfterSeq = beforeWriteSeq
	}
	r.stateName = tr.next
	return 0, "", false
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
			s.emitCanceledOrTimedOut()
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

// finishWithProbe decides sign-in success solely via the authoritative login status probe.
func (s *session) finishWithProbe() {
	// The CLI ends by itself once it has saved the sign-in; one still running after
	// ExitGrace is stopped, so it releases any lock or keychain state before the probe.
	select {
	case <-s.ptyDone:
	case <-s.ctx.Done():
	case <-time.After(s.engine.opts.ExitGrace):
	}
	s.killPty()

	res := s.probeStatus()
	if res.Auth.State == protocol.AuthOK || res.Auth.State == protocol.AuthExpiring {
		s.engine.opts.Logger.Info("agent login succeeded", "login_id", s.loginID, "account_id", s.accountID)
		s.emitEvent(protocol.LoginEventDone, nil)
		return
	}

	s.engine.opts.Logger.Info("agent login did not verify via status probe", "login_id", s.loginID, "account_id", s.accountID, "auth_state", res.Auth.State)
	s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
		ev.Message = signInUnverified(s.acct.Label, res.Auth.State)
	})
}

// probeStatus runs the status probe, again while it cannot tell: a CLI's status command
// right after a sign-in can still be reading files the sign-in is finishing.
func (s *session) probeStatus() protocol.AgentAccount {
	var res protocol.AgentAccount
	for try := 0; ; try++ {
		probeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res = s.engine.opts.StatusProbe(probeCtx, s.acct)
		cancel()
		if res.Auth.State != protocol.AuthUnknown || try >= s.engine.opts.ProbeRetries {
			return res
		}
		select {
		case <-s.ctx.Done():
			return res
		case <-time.After(s.engine.opts.ProbeGap):
		}
	}
}

// signInUnverified says, for a person, that the CLI's own status check does not show
// the sign-in.
func signInUnverified(label string, state protocol.AuthState) string {
	if label == "" {
		label = "the agent"
	}
	switch state {
	case protocol.AuthLoggedOut:
		return "The sign-in did not complete: " + label + " still reports it is signed out."
	case protocol.AuthUnknown:
		return "The sign-in could not be checked: " + label + "'s status command gave no answer. Try again."
	case protocol.AuthOK, protocol.AuthExpiring:
	}
	return "The sign-in did not complete."
}

func (s *session) emitCanceledOrTimedOut() {
	reason := s.getStopReason()
	switch reason {
	case "superseded":
		s.emitEvent(protocol.LoginEventError, func(ev *protocol.AgentLoginEvent) {
			ev.Message = "sign-in superseded by a newer request"
		})
	case "canceled":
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
