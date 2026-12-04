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
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/login"
	"github.com/coder/websocket"
)

// vaultStage tracks one in-flight isolated Credential Vault onboarding session on a worker.
type vaultStage struct {
	loginID     string
	accountID   string
	provider    string
	profileName string
	stageDir    string
	acct        chat.Account
}

type vaultStageState struct {
	mu        sync.Mutex
	byAccount map[string]vaultStage
	byLogin   map[string]vaultStage
}

func (s *vaultStageState) put(st vaultStage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byAccount == nil {
		s.byAccount = map[string]vaultStage{}
		s.byLogin = map[string]vaultStage{}
	}
	s.byAccount[st.accountID] = st
	s.byLogin[st.loginID] = st
}

func (s *vaultStageState) getByAccount(accountID string) (vaultStage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.byAccount[accountID]
	return st, ok
}

func (s *vaultStageState) takeByLogin(loginID string) (vaultStage, bool) {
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
		ResolveAccount: func(accountID string) (chat.Account, error) {
			if st, ok := d.vaultStages.getByAccount(accountID); ok {
				return st.acct, nil
			}
			return d.accounts.Resolve("", accountID)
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
		ExpectedEmail: func(accountID string) string {
			if _, ok := d.vaultStages.getByAccount(accountID); ok {
				return ""
			}
			if d.caps != nil {
				return d.caps.KnownEmail(accountID)
			}
			return ""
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
		StatusProbe: func(ctx context.Context, acct chat.Account) protocol.AgentAccount {
			if _, ok := d.vaultStages.getByAccount(acct.ID); ok {
				return chat.CLIStatus(ctx, acct)
			}
			if d.caps != nil {
				if res, ok := d.caps.ProbeAccount(ctx, acct.ID); ok {
					return res
				}
			}
			return chat.CLIStatus(ctx, acct)
		},
		OnCapabilitiesRefresh: func(accountID string) {
			if _, ok := d.vaultStages.getByAccount(accountID); ok {
				return
			}
			d.pushCapabilities()
		},
		OnEvent: func(ev protocol.AgentLoginEvent) {
			if ev.Kind == protocol.LoginEventDone {
				if st, ok := d.vaultStages.takeByLogin(ev.LoginID); ok {
					d.harvestAndShipVaultStage(st)
				}
			} else if ev.Kind == protocol.LoginEventError {
				if st, ok := d.vaultStages.takeByLogin(ev.LoginID); ok {
					_ = os.RemoveAll(st.stageDir)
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

func (d *Daemon) prepareVaultOnboarding(p *protocol.AgentLoginStart) error {
	provName := strings.ToLower(strings.TrimSpace(p.Provider))
	prov, ok := providers.Get(provName)
	if !ok {
		return fmt.Errorf("unsupported credential provider %q", p.Provider)
	}
	baseDir := d.cfg.StateDir
	if strings.TrimSpace(baseDir) == "" {
		baseDir = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(baseDir, ".syre-auth-login-*")
	if err != nil {
		return fmt.Errorf("create onboarding staging dir: %w", err)
	}
	_ = os.Chmod(stageDir, 0o700)
	envSlice, _, err := prov.PrepareSlot(stageDir, &protocol.CredentialBundle{}, providers.SlotOptions{PersistentDir: true})
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return fmt.Errorf("prepare staging slot: %w", err)
	}
	envMap := map[string]string{}
	for _, kv := range envSlice {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	bin, ok := drivers.FindBinary(provName)
	if !ok {
		bin = provName
	}
	acctID := "vault-stage-" + p.LoginID
	p.AccountID = acctID
	d.vaultStages.put(vaultStage{
		loginID:     p.LoginID,
		accountID:   acctID,
		provider:    provName,
		profileName: strings.TrimSpace(p.ProfileName),
		stageDir:    stageDir,
		acct: chat.Account{
			ID:     acctID,
			Agent:  provName,
			Label:  strings.TrimSpace(p.ProfileName),
			Binary: bin,
			Env:    envMap,
		},
	})
	return nil
}

func (d *Daemon) harvestAndShipVaultStage(st vaultStage) {
	defer func() { _ = os.RemoveAll(st.stageDir) }()
	prov, ok := providers.Get(st.provider)
	if !ok {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			LoginID:     st.loginID,
			ProfileName: st.profileName,
			Provider:    st.provider,
			Error:       "unsupported provider: " + st.provider,
		})
		return
	}
	// Providers write into <stageDir>/<subdir>; try both stageDir/<provider> and stageDir.
	var (
		bundle *protocol.CredentialBundle
		exp    *time.Time
		err    error
	)
	for _, cand := range []string{filepath.Join(st.stageDir, st.provider), filepath.Join(st.stageDir, "xdg"), st.stageDir} {
		if b, e, hErr := prov.Harvest(cand); hErr == nil && b != nil {
			bundle, exp, err = b, e, nil
			break
		} else {
			err = hErr
		}
	}
	res := protocol.CredentialHarvestResult{
		LoginID:          st.loginID,
		ProfileName:      st.profileName,
		Provider:         st.provider,
		AuthType:         "oauth_bundle",
		Bundle:           bundle,
		ExpiresAt:        exp,
		RefreshSupported: st.provider == "claude" || st.provider == "codex",
	}
	if err != nil {
		res.Error = err.Error()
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
	_ = resp.Body.Close()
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
		if strings.TrimSpace(p.ProfileName) != "" && strings.TrimSpace(p.Provider) != "" {
			if err := d.prepareVaultOnboarding(&p); err != nil {
				d.sendJSON(protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{
					LoginID: p.LoginID,
					Kind:    protocol.LoginEventError,
					Message: err.Error(),
					At:      time.Now().UTC(),
				})
				return true
			}
		}
		_, _ = d.login.Start(p)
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
		if st, ok := d.vaultStages.takeByLogin(p.LoginID); ok {
			_ = os.RemoveAll(st.stageDir)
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
	home, err := os.UserHomeDir()
	if err != nil {
		d.sendJSON(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
			RequestID: req.RequestID,
			Provider:  provName,
			Error:     "resolve home dir: " + err.Error(),
		})
		return
	}
	bundle, exp, err := prov.Harvest(home)
	res := protocol.CredentialHarvestResult{
		RequestID:        req.RequestID,
		Provider:         provName,
		AuthType:         "oauth_bundle",
		Bundle:           bundle,
		ExpiresAt:        exp,
		RefreshSupported: provName == "claude" || provName == "codex",
	}
	if err != nil {
		res.Error = err.Error()
	}
	d.sendJSON(protocol.MsgCredentialHarvestResult, res)
}

func (d *Daemon) shutdownLogin() {
	if d.login != nil {
		d.login.Shutdown()
	}
}
