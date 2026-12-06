// Package chat runs agent chat sessions on syred: one long-lived engine process per
// chat, speaking the agent CLI's structured headless protocol (claude stream-json, ACP,
// codex app-server), normalized into protocol.AgentChatEvent. See docs/design/agent-chat.md.
package chat

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// gitBashAgentEnv resolves agent-specific Git Bash env overrides for chat spawns.
// Tests replace it to exercise Windows Git Bash injection on any host OS.
var gitBashAgentEnv = drivers.GitBashAgentEnv

// accountWithGitBash returns a copy of acct with Git Bash shell-tool env vars merged
// into acct.Env when useGitBash is true and the agent has a verified mechanism.
func accountWithGitBash(acct Account, agent string, useGitBash bool) Account {
	extra := gitBashAgentEnv(agent, useGitBash)
	if len(extra) == 0 {
		return acct
	}
	env := make(map[string]string, len(acct.Env)+len(extra))
	for k, v := range acct.Env {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	acct.Env = env
	return acct
}

// Account is a resolved agent account: which CLI binary to run and the environment that
// selects its subscription (e.g. CLAUDE_CONFIG_DIR + CLAUDE_CODE_OAUTH_TOKEN for a second
// Claude account). Env values may contain secrets and must never be logged or sent to the hub.
type Account struct {
	ID     string
	Agent  string
	Label  string
	Binary string            // resolved executable path
	Env    map[string]string // overrides applied on top of the daemon's environment
	// ArgsPrefix is prepended to every invocation (tests use it to pass fixed flags).
	ArgsPrefix []string
}

// Emit delivers one normalized event. Engines set Kind and payload fields; the session
// manager stamps ChatID, Seq and At.
type Emit func(protocol.AgentChatEvent)

// Engine knows how to talk to one agent CLI family.
type Engine interface {
	// Agent is the driver name this engine serves (claude, grok, ...). One engine type may
	// serve several agents (the ACP engine serves grok, agy, copilot, muse).
	Agent() string

	// Probe reports the account's capabilities without sending a model prompt: login
	// state, models with effort levels, approval modes, and usage when available.
	Probe(ctx context.Context, acct Account) protocol.AgentAccount

	// Open starts (or resumes, when opts.AgentSessionID is set) a session. The returned
	// Session must emit EventSessionReady once usable, or EventError (e.g. ErrKindAuth)
	// and fail. emit stays valid until Close returns.
	Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error)
}

// Session is one live engine process bound to a chat.
type Session interface {
	// Prompt starts a turn. It returns once the turn is accepted; progress, elicitations
	// and the final EventTurnEnd (or EventError) arrive through emit. Only one turn runs
	// at a time; a Prompt during a running turn returns an error.
	Prompt(ctx context.Context, p protocol.AgentChatPrompt) error

	// Respond answers a pending elicitation.
	Respond(ctx context.Context, r protocol.AgentChatRespond) error

	// Control changes model / effort / approval mode, or cancels the running turn.
	// Engines that can't change something live apply it to the next turn (by restarting
	// with the new flags and resuming the agent session) and say so via EventStatus Text.
	Control(ctx context.Context, c protocol.AgentChatControl) error

	// AgentSessionID is the CLI's own session id, for resuming after a restart.
	AgentSessionID() string

	// Close terminates the engine process (and its process group) and waits for it.
	Close() error
}

// Steerer is implemented by sessions that take a message while a turn runs, without
// interrupting it (protocol.EngineCanSteer): the agent sees it at its next model request,
// and the session emits EventSteerHeard (MessageID = p.SteerID) then. Steer returns an
// error when no turn runs or the agent refused it.
type Steerer interface {
	Steer(ctx context.Context, p protocol.AgentChatPrompt) error
}

// UsageRefresher is implemented by engines that can read an account's subscription
// windows on demand (Claude setup-token accounts, whose usage endpoint never answers).
type UsageRefresher interface {
	// RefreshUsage runs the probe and records the windows it reports. onlyIfStale skips it
	// when the account reported recently. ran says whether a probe actually ran.
	RefreshUsage(ctx context.Context, acct Account, onlyIfStale bool) (ran bool, err error)
}
