package worker

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/login"
	"github.com/coder/websocket"
)

// Agent login wiring: hub messages -> login.Engine; events -> hub (live only, never
// spooled, logged or persisted).

func (d *Daemon) initLogin() {
	d.login = login.NewEngine(login.Options{
		ResolveAccount: func(accountID string) (chat.Account, error) {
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
			if d.caps != nil {
				if res, ok := d.caps.ProbeAccount(ctx, acct.ID); ok {
					return res
				}
			}
			return chat.CLIStatus(ctx, acct)
		},
		OnCapabilitiesRefresh: func(_ string) {
			d.pushCapabilities()
		},
		OnEvent: func(ev protocol.AgentLoginEvent) {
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

// LoginEngine returns the agent login engine (for tests and flow registration).
func (d *Daemon) LoginEngine() *login.Engine { return d.login }

func (d *Daemon) handleLoginMessage(env protocol.Envelope) bool {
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
		d.login.Cancel(p)
		return true
	default:
		return false
	}
}

func (d *Daemon) shutdownLogin() {
	if d.login != nil {
		d.login.Shutdown()
	}
}
