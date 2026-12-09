package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/login"
	"github.com/BryanSant/syre/internal/worker/shellenv"
	"github.com/coder/websocket"
)

// subscriptionStage tracks one in-flight isolated subscription sign-in on a worker.
type subscriptionStage struct {
	loginID          string
	accountID        string
	provider         string
	subscriptionName string
	stageDir         string
	acct             chat.Account
}

type subscriptionStageState struct {
	mu        sync.Mutex
	byAccount map[string]subscriptionStage
	byLogin   map[string]subscriptionStage
}

func (s *subscriptionStageState) put(st subscriptionStage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byAccount == nil {
		s.byAccount = map[string]subscriptionStage{}
		s.byLogin = map[string]subscriptionStage{}
	}
	s.byAccount[st.accountID] = st
	s.byLogin[st.loginID] = st
}

func (s *subscriptionStageState) getByAccount(accountID string) (subscriptionStage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.byAccount[accountID]
	return st, ok
}

func (s *subscriptionStageState) takeByLogin(loginID string) (subscriptionStage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.byLogin[loginID]
	if ok {
		delete(s.byLogin, loginID)
		delete(s.byAccount, st.accountID)
	}
	return st, ok
}

// Agent login wiring: hub messages -> login.Engine; events -> hub (live only, never
// spooled, logged or persisted).

func (d *Daemon) initLogin() {
	d.login = login.NewEngine(login.Options{
		// Every sign-in runs in a subscription sign-in stage (prepareSubscriptionOnboarding).
		ResolveAccount: func(accountID string) (chat.Account, error) {
			if st, ok := d.subscriptionStages.getByAccount(accountID); ok {
				return st.acct, nil
			}
			return chat.Account{}, fmt.Errorf("%w: %q", chat.ErrAccountNotFound, accountID)
		},
		ResolveLoginArgs: func(acct chat.Account, launch string) ([]string, bool) {
			if acct.Agent == "copilot" && (launch == "login" || launch == "device_code") && d.chat != nil {
				if eng, ok := d.chat.Engine("copilot"); ok {
					if tap, ok := eng.(chat.TerminalAuthProvider); ok {
						if args, ok := tap.TerminalAuthArgs(acct); ok {
							return chat.ForceDeviceCodeArgs(args), true
						}
					}
				}
			}
			return chat.LoginCommandArgs(acct.Agent, launch)
		},
		StartPty: func(ctx context.Context, spec login.LaunchSpec) (login.Pty, error) {
			return StartPty(ctx, PtyStartOptions{
				Binary: spec.Binary,
				Args:   spec.Args,
				Env:    spec.Env,
				Cols:   spec.Cols,
				Rows:   spec.Rows,
			})
		},
		StatusProbe: chat.CLIStatus,
		OnEvent: func(ev protocol.AgentLoginEvent) {
			if ev.Kind == protocol.LoginEventDone {
				if st, ok := d.subscriptionStages.takeByLogin(ev.LoginID); ok {
					d.harvestAndShipSubscriptionStage(st)
				}
			} else if ev.Kind == protocol.LoginEventError {
				if st, ok := d.subscriptionStages.takeByLogin(ev.LoginID); ok {
					d.removeLoginStage(st.stageDir)
				}
			}
			d.sendJSON(protocol.MsgAgentLoginEvent, ev)
		},
		OnPtyFrame: func(frameType byte, ptyID string, data []byte) {
			frame, err := protocol.EncodeFrame(frameType, ptyID, data)
			if err != nil {
				d.logger.Warn("dropping login PTY frame: encode failed", "pty_id", ptyID, "frame_type", frameType, "err", err)
				return
			}
			d.enqueue(outboundMsg{
				msgType:   websocket.MessageBinary,
				data:      frame,
				droppable: frameType == protocol.FramePtyData,
			})
		},
		Flows:  login.BuiltinFlows(),
		Logger: d.logger,
	})
}

func (d *Daemon) prepareSubscriptionOnboarding(p *protocol.AgentLoginStart) error {
	provName := strings.ToLower(strings.TrimSpace(p.Provider))
	prov, ok := providers.Get(provName)
	if !ok {
		return fmt.Errorf("unsupported credential provider %q", p.Provider)
	}
	baseDir := d.cfg.StateDir
	if strings.TrimSpace(baseDir) == "" {
		baseDir = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(baseDir, loginStagePattern)
	if err != nil {
		return fmt.Errorf("create onboarding staging dir: %w", err)
	}
	_ = os.Chmod(stageDir, 0o700) // MkdirTemp makes it 0700 already where modes apply
	envSlice, _, err := prov.PrepareSlot(stageDir, &protocol.CredentialBundle{}, providers.SlotOptions{PersistentDir: true})
	if err != nil {
		d.removeLoginStage(stageDir)
		return fmt.Errorf("prepare staging slot: %w", err)
	}
	envMap := map[string]string{}
	for _, kv := range envSlice {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	bin, ok := findAgentCLI(provName)
	if !ok {
		bin = provName
	}
	acctID := "subscription-stage-" + p.LoginID
	p.AccountID = acctID
	d.subscriptionStages.put(subscriptionStage{
		loginID:          p.LoginID,
		accountID:        acctID,
		provider:         provName,
		subscriptionName: strings.TrimSpace(p.SubscriptionName),
		stageDir:         stageDir,
		acct: chat.Account{
			ID:     acctID,
			Agent:  provName,
			Label:  strings.TrimSpace(p.SubscriptionName),
			Binary: bin,
			Env:    envMap,
		},
	})
	return nil
}

func (d *Daemon) harvestAndShipSubscriptionStage(st subscriptionStage) {
	defer d.removeLoginStage(st.stageDir)
	prov, ok := providers.Get(st.provider)
	if !ok {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			LoginID:          st.loginID,
			SubscriptionName: st.subscriptionName,
			Provider:         st.provider,
			Error:            "unsupported provider: " + st.provider,
		})
		return
	}
	bundle, exp, err := providers.HarvestStage(prov, st.stageDir)
	res := protocol.CredentialHarvestResult{
		LoginID:          st.loginID,
		SubscriptionName: st.subscriptionName,
		Provider:         st.provider,
	}
	if err != nil {
		res.Error = err.Error()
	} else if bundle != nil {
		res.Found = []protocol.HarvestedCredential{{
			AuthType:         protocol.SubscriptionAuthOAuthBundle,
			Bundle:           bundle,
			ExpiresAt:        exp,
			RefreshSupported: providers.CentralRefresh(st.provider),
		}}
	}
	d.sendJSON(protocol.MsgCredentialHarvestResult, res)
}

// replayLoopbackOAuthCallback validates that rawURL targets localhost/127.0.0.1 only
// (preventing SSRF) and executes a local GET so the waiting CLI completes its OAuth exchange.
func replayLoopbackOAuthCallback(ctx context.Context, rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid callback URL: %w", err)
	}
	if u.Scheme != "http" {
		return fmt.Errorf("callback URL must use http://, got %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" {
		return fmt.Errorf("callback URL host %q is not loopback", host)
	}
	port := u.Port()
	if port == "" {
		return fmt.Errorf("callback URL must include an explicit port")
	}
	target := &url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:" + port,
		Path:     u.Path,
		RawQuery: u.RawQuery,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close() // only the status is read
	if resp.StatusCode >= 400 {
		return fmt.Errorf("local callback listener returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// LoginEngine returns the agent login engine (for tests and flow registration).
func (d *Daemon) LoginEngine() *login.Engine { return d.login }

func (d *Daemon) handleLoginMessage(env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgCredentialHarvestRequest:
		req, err := protocol.DecodePayload[protocol.CredentialHarvestRequest](env)
		if err != nil {
			d.logger.Warn("decode credential.harvest.request failed", "err", err)
			return true
		}
		go d.handleCredentialHarvestRequest(req)
		return true
	case protocol.MsgAgentLoginCallback:
		p, err := protocol.DecodePayload[protocol.AgentLoginCallback](env)
		if err != nil {
			d.logger.Warn("decode agent.login.callback failed", "err", err)
			return true
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if err := replayLoopbackOAuthCallback(ctx, p.CallbackURL); err != nil {
				d.logger.Warn("oauth callback replay failed", "login_id", p.LoginID, "err", err)
				d.sendJSON(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
					LoginID: p.LoginID,
					Kind:    protocol.LoginEventError,
					Message: "callback relay failed: " + err.Error(),
					At:      time.Now().UTC(),
				})
			}
		}()
		return true
	}

	if d.login == nil {
		return false
	}
	switch env.Type {
	case protocol.MsgAgentLoginStart:
		p, err := protocol.DecodePayload[protocol.AgentLoginStart](env)
		if err != nil {
			d.logger.Warn("decode agent.login.start failed", "err", err)
			return true
		}
		if strings.TrimSpace(p.SubscriptionName) != "" && strings.TrimSpace(p.Provider) != "" {
			if err := d.prepareSubscriptionOnboarding(&p); err != nil {
				d.sendJSON(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
					LoginID: p.LoginID,
					Kind:    protocol.LoginEventError,
					Message: err.Error(),
					At:      time.Now().UTC(),
				})
				return true
			}
		}
		_, _ = d.login.Start(p) // Start reports its own failures to the browser as login events
		return true
	case protocol.MsgAgentLoginCode:
		p, err := protocol.DecodePayload[protocol.AgentLoginCode](env)
		if err != nil {
			d.logger.Warn("decode agent.login.code failed", "err", err)
			return true
		}
		if err := d.login.SubmitCode(p); err != nil {
			d.logger.Debug("agent.login.code rejected", "login_id", p.LoginID, "account_id", p.AccountID, "err", err)
		}
		return true
	case protocol.MsgAgentLoginCancel:
		p, err := protocol.DecodePayload[protocol.AgentLoginCancel](env)
		if err != nil {
			d.logger.Warn("decode agent.login.cancel failed", "err", err)
			return true
		}
		if st, ok := d.subscriptionStages.takeByLogin(p.LoginID); ok {
			d.removeLoginStage(st.stageDir)
		}
		d.login.Cancel(p)
		return true
	default:
		return false
	}
}

func (d *Daemon) handleCredentialHarvestRequest(req protocol.CredentialHarvestRequest) {
	provName := strings.ToLower(strings.TrimSpace(req.Provider))
	prov, ok := providers.Get(provName)
	if !ok {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			RequestID: req.RequestID,
			Provider:  provName,
			Error:     "unsupported provider: " + provName,
		})
		return
	}
	// A daemon that runs no agent CLI of the host (tests, the e2e suite) never reads the
	// host's sign-ins: they are the developer's.
	if agentDiscoveryDisabled() {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			RequestID: req.RequestID,
			Provider:  provName,
			Error:     DisableAgentDiscoveryEnv + " is set: this machine shares no sign-in of its own",
		})
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			RequestID: req.RequestID,
			Provider:  provName,
			Error:     "resolve home dir: " + err.Error(),
		})
		return
	}
	found := providers.Discover(prov, home, shellenv.Environ())
	res := protocol.CredentialHarvestResult{
		RequestID: req.RequestID,
		Provider:  provName,
		Found:     found,
	}
	if len(found) == 0 {
		res.Error = "no " + provName + " credentials found in " + home
	}
	d.sendJSON(protocol.MsgCredentialHarvestResult, res)
}

func (s *subscriptionStageState) takeAll() []subscriptionStage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]subscriptionStage, 0, len(s.byLogin))
	for _, st := range s.byLogin {
		out = append(out, st)
	}
	s.byAccount, s.byLogin = nil, nil
	return out
}

// loginStagePattern names a sign-in's staging directory (os.MkdirTemp pattern).
const loginStagePattern = ".syre-auth-login-*"

// shutdownLogin stops the sign-ins and removes their staging directories: a sign-in
// ended by shutdown sends no event, so nothing else would.
func (d *Daemon) shutdownLogin() {
	if d.login != nil {
		d.login.Shutdown()
	}
	for _, st := range d.subscriptionStages.takeAll() {
		d.removeLoginStage(st.stageDir)
	}
}

// sweepLoginStages removes the staging directories a syred that did not shut down
// cleanly left in the state directory. Run calls it before any sign-in can start.
func (d *Daemon) sweepLoginStages() {
	dir := strings.TrimSpace(d.cfg.StateDir)
	if dir == "" {
		return // stages went to the shared temp directory, where another syred may own them
	}
	stale, err := filepath.Glob(filepath.Join(dir, loginStagePattern))
	if err != nil {
		return // the pattern is constant and valid
	}
	for _, stage := range stale {
		d.removeLoginStage(stage)
	}
}

// removeLoginStage deletes a sign-in's staging directory. It can hold the new
// credentials, so one that stays is logged.
func (d *Daemon) removeLoginStage(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		d.logger.Warn("could not remove a sign-in staging directory; it may hold credentials", "dir", dir, "err", err)
	}
}
