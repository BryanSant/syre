package protocol

import (
	"context"
	"strings"
	"time"
)

// Agent chat: chatting with a subscription-backed agent CLI (claude, codex, grok, agy,
// copilot, muse) through its structured headless protocol, never a TTY:
//
//   - claude: `-p --input-format stream-json --output-format stream-json` (persistent)
//   - grok, agy, copilot, muse: Agent Client Protocol (ACP) over stdio (persistent)
//   - codex: `codex app-server` JSON-RPC (persistent)
//
// syred owns one engine process per chat session, normalizes everything the CLI emits
// into AgentChatEvent, and routes elicitations (permission requests, questions) to the
// user. See docs/design/agent-chat.md.

// Hub <-> worker messages.
const (
	// MsgAgentChatOpen (hub->worker) opens or resumes an engine session. Idempotent per ChatID.
	MsgAgentChatOpen = "agent.chat.open"
	// MsgAgentChatPrompt (hub->worker) sends one user turn.
	MsgAgentChatPrompt = "agent.chat.prompt"
	// MsgAgentChatRespond (hub->worker) answers a pending elicitation.
	MsgAgentChatRespond = "agent.chat.respond"
	// MsgAgentChatControl (hub->worker) changes model/effort/approval mode or cancels the turn.
	MsgAgentChatControl = "agent.chat.control"
	// MsgAgentChatClose (hub->worker) ends the engine process (the chat can be resumed later).
	MsgAgentChatClose = "agent.chat.close"
	// MsgAgentChatEvent (worker->hub) carries one normalized event.
	MsgAgentChatEvent = "agent.chat.event"

	// MsgAgentCapabilities (worker->hub) reports the capabilities of every subscription the
	// worker keeps (protocol.CredentialKeep).
	MsgAgentCapabilities = "agent.capabilities"
	// MsgAgentCapabilitiesRefresh (hub->worker) asks for a fresh probe (optionally one account).
	MsgAgentCapabilitiesRefresh = "agent.capabilities.refresh"
	// MsgAgentUsageObserved (worker->hub) reports usage a chat or run saw for a
	// subscription this worker does not keep (AgentUsageShared).
	MsgAgentUsageObserved = "agent.usage.observed"
	// MsgAgentUsageShared (hub->worker) passes that usage on to the subscription's keeper
	// (AgentUsageShared).
	MsgAgentUsageShared = "agent.usage.shared"

	// MsgAgentChatHistoryRequest (worker->hub) asks for a chat's raw-tail replay
	// (docs/design/snapshots.md, "Raw-tail replay"): the agent's own session could not
	// be resumed, so syred started a new one, which has none of the conversation. The
	// first prompt it sends that session carries the replay. A machine may only ask for
	// a chat assigned to it.
	MsgAgentChatHistoryRequest = "agent.chat.history.request"
	// MsgAgentChatHistoryResult (hub->worker) answers it (same RequestID).
	MsgAgentChatHistoryResult = "agent.chat.history.result"
)

// AgentChatHistoryRequest asks for chat ChatID's conversation for the prompt of turn
// TurnID: that turn is left out (its prompt goes with the request's own).
type AgentChatHistoryRequest struct {
	ChatID    string `json:"chat_id"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id,omitempty"`
}

// AgentChatHistoryResult is the replay: Text the <syre-session-history> block to put
// before the prompt ("" when the chat has no earlier conversation, or the turn's prompt
// already carries one), Turns the turns in it and Omitted the older ones left out. Error
// says why there is none (the chat is unknown or not this machine's, the hub could not
// read it).
type AgentChatHistoryResult struct {
	RequestID string `json:"request_id"`
	ChatID    string `json:"chat_id"`
	Text      string `json:"text,omitempty"`
	Turns     int    `json:"turns,omitzero"`
	Omitted   int    `json:"omitted,omitzero"`
	Error     string `json:"error,omitempty"`
}

// ChatHistoryFunc fetches a chat's raw-tail replay for the prompt of turn turnID (""
// when there is nothing to replay). An engine calls it when the agent session it has is
// new although the chat is not (AgentChatOpen.EngineHistory).
type ChatHistoryFunc func(ctx context.Context, turnID string) (string, error)

// AgentChatOpen opens (or re-attaches to) an engine session for ChatID.
type AgentChatOpen struct {
	ChatID          string           `json:"chat_id"`
	Agent           string           `json:"agent"`      // driver name: claude, codex, grok, agy, copilot, muse, mock
	AccountID       string           `json:"account_id"` // the subscription's id
	CredentialLease *CredentialLease `json:"credential_lease,omitempty"`
	AgentSetup      *AgentSetupSpec  `json:"agent_setup,omitempty"`
	Cwd             string           `json:"cwd"`
	Model           string           `json:"model,omitempty"`
	Effort          string           `json:"effort,omitempty"`
	ApprovalMode    ApprovalMode     `json:"approval_mode,omitempty"`
	// AgentSessionID resumes the CLI's own session (claude session_id, ACP sessionId,
	// codex thread id) when the engine process was restarted.
	AgentSessionID string `json:"agent_session_id,omitempty"`
	// SystemPrompt is appended to the agent's own system prompt (e.g. orchestrator role).
	SystemPrompt string `json:"system_prompt,omitempty"`
	// FleetTools marks an Orchestrator chat, the control plane: syred's memory watchdog
	// never sheds it (guard.PriorityControl).
	FleetTools bool `json:"fleet_tools,omitzero"`
	// MCPServers are extra MCP servers exposed to the agent (e.g. Syre fleet tools and
	// ask_user, served by the hub with a per-chat bearer token and relayed by syred).
	MCPServers []AgentMCPServer `json:"mcp_servers,omitempty"`
	// Skills are agent skills syred installs for this chat (the orchestrator's scheduler
	// skill, SYR-BPFVN): written idempotently into syred's Syre plugin folder and handed
	// to the agent the way it loads skills (internal/worker/chat/skills.go).
	Skills []AgentSkill `json:"skills,omitempty"`
	// SkillPluginDir is filled by syred once Skills are installed: the Syre plugin folder
	// (.claude-plugin/plugin.json, skills/<name>/SKILL.md). The hub does not send it.
	SkillPluginDir string `json:"-"`
	// ForkFrom marks a fork: when AgentSessionID is empty it starts this chat as a fork of another
	// session of the same account: a copy of that conversation that runs independently
	// (claude --resume X --fork-session, codex thread/fork, ACP session/fork). Used for
	// read-only side conversations about a question; the original stays undisturbed.
	ForkFrom string `json:"fork_from,omitempty"`
	// UseGitBash asks Windows chat engines to configure their shell tool to use
	// Git Bash when Git Bash is installed on the worker.
	UseGitBash bool `json:"use_git_bash,omitzero"`
	// IssueSID and Bindings identify an issue-backed chat whose per-repo checkouts
	// (<root>/.syre/checkouts/<issue sid>/<repo>) are provisioned (and prepared:
	// .syre/checkout.toml) by syred before opening the engine. The chat cwd is the
	// issue's directory, the parent of those checkouts.
	IssueSID string            `json:"issue_sid,omitempty"`
	Bindings []TaskRepoBinding `json:"bindings,omitempty"`
	// VerifyCmd is the issue's own verify_cmd. When an issue chat's turn ends OK syred
	// runs the issue gate: this command first (in the checkout when the issue has one
	// binding, else in the issue workdir), then each binding's pipeline gate steps
	// (TaskRepoBinding.Pipeline, else .syre/pipeline.toml at the checkout's base
	// commit). Every step must pass; with neither there is no gate.
	VerifyCmd string `json:"verify_cmd,omitempty"`
	// VerifyTimeoutSeconds bounds the whole gate run (0 uses syred's default 20m).
	VerifyTimeoutSeconds int `json:"verify_timeout_seconds,omitzero"`
	// AutoApproveWorkdir instructs syred (for ACP and tool-prompting engines) to
	// automatically approve permission requests whose targets stay inside the issue
	// workdir and are not obviously destructive, escalating everything else to awaiting_decision.
	AutoApproveWorkdir bool `json:"auto_approve_workdir,omitzero"`
	// Container opts the chat's engine into hermetic_container: the issue's project
	// names an image or Containerfile (SYR-4HJ5Q).
	Container *ContainerSpec `json:"container,omitzero"`
	// Snapshots, when set, makes syred snapshot the chat's checkouts as each turn starts
	// and ends (protocol/snapshot.go; nil: no snapshots).
	Snapshots *TurnSnapshotSpec `json:"snapshots,omitzero"`
	// EngineCheckouts is filled by syred after provisioning, for in-process engines.
	// The hub does not send it.
	EngineCheckouts []TaskCheckout `json:"-"`
	// EngineWorkspaceRoots is filled by syred before opening the engine with the
	// machine-local workspace root boundaries resolved for this session's Cwd
	// (SYR-QMZXW). The hub does not send it.
	EngineWorkspaceRoots []string `json:"-"`
	// EngineHistory is filled by syred before opening the engine: the chat's raw-tail
	// replay from the hub, which an engine puts before the first prompt of an agent
	// session it had to start anew because the chat's own could not be resumed. The hub
	// does not send it.
	EngineHistory ChatHistoryFunc `json:"-"`
}

// AgentSkill is one agent skill: Name is its folder (lower-case letters, digits and
// dashes) and Content its whole SKILL.md, frontmatter included.
type AgentSkill struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// AgentMCPServer is a Streamable HTTP MCP server handed to the agent.
type AgentMCPServer struct {
	Name string `json:"name"`
	// URL is the server's URL. With Relay it is a path on the hub (MCPChatPathPrefix +
	// chat id) that syred rewrites to its loopback relay before the agent sees it.
	URL     string            `json:"url"`
	Relay   bool              `json:"relay,omitzero"`
	Headers map[string]string `json:"headers,omitempty"` // e.g. Authorization; never logged
	// ToolTimeoutSeconds is how long the agent's MCP client should wait for one tool
	// call (ask_user blocks until the user answers). 0 = the agent's default.
	ToolTimeoutSeconds int `json:"tool_timeout_seconds,omitzero"`
}

// AgentChatPrompt is one user turn.
type AgentChatPrompt struct {
	ChatID      string   `json:"chat_id"`
	TurnID      string   `json:"turn_id"`
	Text        string   `json:"text"`
	Attachments []string `json:"attachments,omitempty"` // worker-local file paths
	// Steer delivers Text into the running turn TurnID without interrupting it (engines
	// with EngineCanSteer); SteerID names it in the EventSteerHeard that follows once the
	// agent saw it. A steer that finds no running turn starts one, as a plain prompt.
	Steer   bool   `json:"steer,omitzero"`
	SteerID string `json:"steer_id,omitempty"`
	// TurnSeq numbers the turn in its chat (1, 2, ...; the hub's count), naming its
	// snapshots. 0: the turn takes none.
	TurnSeq int `json:"turn_seq,omitzero"`
}

// AgentChatRespond answers an elicitation raised by an EventElicitation.
type AgentChatRespond struct {
	ChatID        string `json:"chat_id"`
	ElicitationID string `json:"elicitation_id"`
	// OptionID is the chosen AgentElicitationOption.ID (e.g. "allow_once", "reject").
	OptionID string `json:"option_id,omitempty"`
	// Text is a free-form answer for question elicitations.
	Text string `json:"text,omitempty"`
}

// AgentChatControl adjusts a live session. Empty fields are left unchanged.
type AgentChatControl struct {
	ChatID       string       `json:"chat_id"`
	Cancel       bool         `json:"cancel,omitzero"` // interrupt the in-flight turn
	Model        string       `json:"model,omitempty"`
	Effort       string       `json:"effort,omitempty"`
	ApprovalMode ApprovalMode `json:"approval_mode,omitempty"`
}

// AgentChatClose ends the engine process for ChatID.
type AgentChatClose struct {
	ChatID string `json:"chat_id"`
	// Discard also deletes what the engine stored for this chat's agent session (a
	// side-conversation fork that is no longer needed), when the agent supports it.
	Discard bool `json:"discard,omitzero"`
	// Forget drops everything the machine keeps for the chat (it was deleted on the
	// hub); unlike Discard, the engine's stored session stays.
	Forget bool `json:"forget,omitzero"`
	// CancelTurn requests a graceful stop: cancel any in-flight turn, wait up to
	// GraceS (default 10, max 300) for it to finish, then close/kill the session.
	CancelTurn bool `json:"cancel_turn,omitzero"`
	GraceS     int  `json:"grace_s,omitzero"`
}

// ChatEventKind is what an AgentChatEvent says.
type ChatEventKind string

const (
	EventSessionReady  ChatEventKind = "session_ready" // engine up; AgentSessionID, Models/Modes may be set
	EventStatus        ChatEventKind = "status"        // Status changed (see ChatStatus*)
	EventMessageDelta  ChatEventKind = "message_delta" // streamed assistant text chunk
	EventMessage       ChatEventKind = "message"       // complete assistant message (replaces deltas of the same MessageID)
	EventThoughtDelta  ChatEventKind = "thought_delta" // streamed reasoning/thinking text
	EventToolCall      ChatEventKind = "tool_call"     // tool call started or updated (same ToolCall.ID)
	EventPlan          ChatEventKind = "plan"          // agent plan / todo list
	EventElicitation   ChatEventKind = "elicitation"   // the agent needs the user: permission or question
	EventElicitationOK ChatEventKind = "elicitation_resolved"
	EventUsage         ChatEventKind = "usage"      // token usage for the turn
	EventRateLimit     ChatEventKind = "rate_limit" // subscription window state (from the CLI's own stream)
	EventTurnEnd       ChatEventKind = "turn_end"   // the turn finished (StopReason)
	// EventSubagent reports a sub-agent's lifecycle from the agent's own task events
	// (Subagent): started (with its title, and whether it runs in the background, i.e.
	// may outlive its Task call and the turn), progress, done. Live activity only: the
	// chat manager keeps it out of the transcript.
	EventSubagent ChatEventKind = "subagent"
	// EventJob reports a background job's lifecycle as the agent's own records tell it
	// (Job): a background shell or a sub-agent started, got its agent-side id or output
	// file, or finished. Observed sessions only; never part of the transcript.
	EventJob   ChatEventKind = "job"
	EventError ChatEventKind = "error" // classified failure (Error)
	// EventUserMessage is a prompt the user typed (Text, MessageID): an observed
	// session's from its records, a managed chat's recorded by the hub (Text, TurnID).
	// EventTitle is the session title the agent derived (Text); only observed sessions
	// carry it, as a managed chat's title is the chat's.
	EventUserMessage ChatEventKind = "user_message"
	EventTitle       ChatEventKind = "title"
	// EventSyreNote is what Syre itself told the agent (Text, TurnID; Pulse when it is a
	// board pulse). It goes with a user's prompt (after that turn's EventUserMessage),
	// into a running turn (a steered note), or it is the whole prompt of a turn Syre
	// started (a board pulse or a fleet-event note to an idle Orchestrator): that one has
	// StartsTurn set and its turn has no EventUserMessage. The transcript shows a note as a
	// collapsed divider, never as a user's message.
	EventSyreNote ChatEventKind = "syre_note"
	// EventNotice is something the user should know about the chat that is neither the
	// agent's words nor a failure (Text), e.g. a side conversation that had to restart
	// from the asking session. The transcript shows it as a muted line.
	EventNotice ChatEventKind = "notice"
	// EventSteerHeard says the agent saw a message delivered into its running turn
	// (AgentChatPrompt.Steer): MessageID is the steer's SteerID.
	EventSteerHeard ChatEventKind = "steer_heard"
	// EventMachineSwitched records the hub moving an idle chat to another machine in place
	// (MachineSwitch, Text a one-line summary): its checkouts restored there from the
	// hub's shadow repos, and its agent session moved along or replayed.
	EventMachineSwitched ChatEventKind = "machine_switched"
	// EventContinued says the agent carried an observed session on in another of its
	// sessions (ContinuedIn): claude moving a conversation to a background session ends
	// the old transcript with a continued-in record. What the old session started and
	// had not finished is the new one's from then on. Observed sessions only; never part
	// of the transcript.
	EventContinued ChatEventKind = "continued"
)

// SwitchSession is how a chat's agent conversation followed it to another machine.
type SwitchSession string

const (
	// SwitchSessionNative: the agent's own session file moved, and the chat resumes it.
	SwitchSessionNative SwitchSession = "native"
	// SwitchSessionReplay: a new agent session, whose first prompt carries a raw-tail
	// replay of the chat's conversation.
	SwitchSessionReplay SwitchSession = "replay"
	// SwitchSessionNone: the chat had no conversation to carry.
	SwitchSessionNone SwitchSession = "none"
)

// MachineSwitch is an EventMachineSwitched's detail.
type MachineSwitch struct {
	From      string        `json:"from"`
	To        string        `json:"to"`
	FromName  string        `json:"from_name,omitempty"`
	ToName    string        `json:"to_name,omitempty"`
	Session   SwitchSession `json:"session"`
	Cwd       string        `json:"cwd,omitempty"`
	AccountID string        `json:"account_id,omitempty"`
	Model     string        `json:"model,omitempty"`
	// FromOffline: the old machine was not linked, so the checkouts are the hub's latest
	// stored turn's; Repos are the repos restored.
	FromOffline bool     `json:"from_offline,omitzero"`
	Repos       []string `json:"repos,omitempty"`
	// ReplayTurns and ReplayOmitted say what a replay carries: the turns kept and the
	// older ones left out.
	ReplayTurns   int `json:"replay_turns,omitzero"`
	ReplayOmitted int `json:"replay_omitted,omitzero"`
}

// ChatStatus is where an agent chat is (the chat window's "working / awaiting decision /
// done / failed" pill): AgentChatEvent.Status and the stored chat's status.
type ChatStatus string

const (
	ChatStatusStarting         ChatStatus = "starting"          // engine process launching / authenticating
	ChatStatusReady            ChatStatus = "ready"             // a new chat that has not taken its first message
	ChatStatusIdle             ChatStatus = "idle"              // ready for the user's next message
	ChatStatusWorking          ChatStatus = "working"           // a turn is in flight
	ChatStatusAwaitingDecision ChatStatus = "awaiting_decision" // blocked on an elicitation or decision
	ChatStatusDone             ChatStatus = "done"              // last turn ended normally
	ChatStatusDormant          ChatStatus = "dormant"           // detached (/clear, New chat): out of the Work Pipeline, in history, revives on the next message
	ChatStatusFailed           ChatStatus = "failed"            // last turn failed (see Error)
	ChatStatusCanceled         ChatStatus = "canceled"          // last turn was canceled by the user
	ChatStatusSuspended        ChatStatus = "suspended"         // its engine's process tree is frozen (control.go)
	ChatStatusReleased         ChatStatus = "released"          // Syre closed its engine so another client can open it
)

// Busy reports whether a chat with this status runs a turn or is about to: it is
// working, awaiting a decision or starting.
func (s ChatStatus) Busy() bool {
	switch s {
	case ChatStatusWorking, ChatStatusAwaitingDecision, ChatStatusStarting:
		return true
	case ChatStatusReady, ChatStatusIdle, ChatStatusDone, ChatStatusDormant,
		ChatStatusFailed, ChatStatusCanceled, ChatStatusSuspended, ChatStatusReleased, "":
	}
	return false
}

// Idle reports whether a chat can take a new turn now. A dormant chat is not idle: the
// user detached it, so only their own next message revives it, never a delivery, pulse
// or answer note.
func (s ChatStatus) Idle() bool {
	switch s {
	case "", ChatStatusReady, ChatStatusIdle, ChatStatusDone, ChatStatusFailed, ChatStatusCanceled:
		return true
	case ChatStatusStarting, ChatStatusWorking, ChatStatusAwaitingDecision,
		ChatStatusDormant, ChatStatusSuspended, ChatStatusReleased:
	}
	return false
}

// AgentChatEvent is the single normalized event stream for every agent CLI.
type AgentChatEvent struct {
	ChatID string        `json:"chat_id"`
	TurnID string        `json:"turn_id,omitempty"`
	Seq    int64         `json:"seq"` // per-chat, monotonically increasing (worker-assigned)
	Kind   ChatEventKind `json:"kind"`
	At     time.Time     `json:"at"`
	// EndedAt is the UTC end time for an event that spans a range (e.g. a coalesced
	// thought or message stream). Zero for instantaneous events.
	EndedAt *time.Time `json:"ended_at,omitzero"`
	// DurationMS is the monotonic elapsed milliseconds for a completed span (e.g. a
	// turn_end, error, or elicitation_resolved), computed on the worker so NTP steps
	// cannot skew it.
	DurationMS *int64 `json:"duration_ms,omitzero"`
	// WaitDurationMS is the monotonic milliseconds spent waiting on user elicitations
	// during the turn (on turn_end/error), so UIs can split working vs. waiting time.
	WaitDurationMS *int64 `json:"wait_duration_ms,omitzero"`

	Status ChatStatus `json:"status,omitempty"`
	// ParentToolCallID marks an event of a sub-agent: the parent's tool call that
	// started it (claude's parent_tool_use_id). Empty for the main agent.
	ParentToolCallID string `json:"parent_tool_call_id,omitempty"`
	AgentSessionID   string `json:"agent_session_id,omitempty"`
	MessageID        string `json:"message_id,omitempty"`
	Text             string `json:"text,omitempty"`

	ToolCall    *AgentToolCall    `json:"tool_call,omitzero"`
	Attachments []string          `json:"attachments,omitempty"`
	Images      []AgentImage      `json:"images,omitempty"`
	Subagent    *AgentSubagent    `json:"subagent,omitzero"`
	Job         *AgentJob         `json:"job,omitzero"`
	Plan        []AgentPlanItem   `json:"plan,omitempty"`
	Elicitation *AgentElicitation `json:"elicitation,omitzero"`
	Usage       *AgentTokenUsage  `json:"usage,omitzero"`
	RateLimit   *AgentRateLimit   `json:"rate_limit,omitzero"`
	Error       *AgentChatError   `json:"error,omitzero"`
	Switch      *MachineSwitch    `json:"switch,omitzero"`
	// Pulse is the board pulse an EventSyreNote carries, when it is one.
	Pulse *BoardPulse `json:"pulse,omitzero"`
	// StartsTurn marks the EventSyreNote that begins a turn Syre started (see BeginsTurn).
	StartsTurn bool `json:"starts_turn,omitzero"`
	// ContinuedIn is the agent's id of the session an EventContinued's carries on in.
	ContinuedIn string `json:"continued_in,omitempty"`
	// PendingCall is the tool call an observed session's awaiting_decision status waits
	// for approval of (an EventStatus read from the session's records); nil otherwise.
	PendingCall *ObservedPendingCall `json:"pending_call,omitzero"`

	// StopReason says why a turn ended (on turn_end).
	StopReason StopReason `json:"stop_reason,omitempty"`

	// Session details on session_ready (current model/mode as the agent reports them).
	Model        string       `json:"model,omitempty"`
	Effort       string       `json:"effort,omitempty"`
	ApprovalMode ApprovalMode `json:"approval_mode,omitempty"`
	// Workdir and Checkouts are populated on session_ready for issue-backed chats
	// after syred provisions per-binding checkouts.
	Workdir   string         `json:"workdir,omitempty"`
	Checkouts []TaskCheckout `json:"checkouts,omitempty"`
	// Digest is populated on turn_end, error, and elicitation events for issue-backed chats.
	Digest *RunDigest `json:"digest,omitzero"`
}

// BeginsTurn reports whether ev is the prompt that starts a turn: a user's message, or
// the note of a turn Syre started itself. Whatever follows turns (the stall clock, a
// transcript's blocks, a walk back to the turn's start) asks this, not the kind; what
// wants the words a person typed matches EventUserMessage alone.
func (ev AgentChatEvent) BeginsTurn() bool {
	return ev.Kind == EventUserMessage || ev.Kind == EventSyreNote && ev.StartsTurn
}

// ToolCallKind is what a tool call does (AgentToolCall.Kind), the ACP tool kinds Syre
// shows: the transcript picks the card's icon by it and the guards their rules. "" when
// the agent did not say.
type ToolCallKind string

const (
	ToolRead    ToolCallKind = "read"    // read files
	ToolEdit    ToolCallKind = "edit"    // create, edit, move or delete files
	ToolExecute ToolCallKind = "execute" // run a shell command
	ToolSearch  ToolCallKind = "search"  // search files or the web
	ToolFetch   ToolCallKind = "fetch"   // fetch a URL
	ToolThink   ToolCallKind = "think"   // plan, reason, or run a sub-agent
	ToolOther   ToolCallKind = "other"   // anything else (MCP tools)
)

// ToolCallStatus is where a tool call is (AgentToolCall.Status). "" when the agent did
// not say.
type ToolCallStatus string

const (
	ToolPending   ToolCallStatus = "pending"   // announced, not started (or awaiting permission)
	ToolRunning   ToolCallStatus = "running"   // started
	ToolCompleted ToolCallStatus = "completed" // finished
	ToolFailed    ToolCallStatus = "failed"    // finished with an error
)

// StopReason is why a turn ended (AgentChatEvent.StopReason on turn_end).
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"   // the agent finished its reply
	StopMaxTokens StopReason = "max_tokens" // the reply hit the output limit
	StopMaxTurns  StopReason = "max_turns"  // the agent hit its limit of model requests for one turn
	StopRefusal   StopReason = "refusal"    // the model declined
	StopCanceled  StopReason = "canceled"   // the user (or Syre) canceled the turn
	StopError     StopReason = "error"      // the turn failed (an EventError says why)
	// StopInferredIdle: syred ended an observed session's turn itself, because its agent
	// clearly stopped working without recording an end (docs/design/activity.md,
	// "Inferred idle").
	StopInferredIdle StopReason = "inferred_idle"
)

// AgentLinkKind classifies a resource or artifact produced by a tool call (AgentLink.Kind).
type AgentLinkKind string

const (
	LinkArtifact AgentLinkKind = "artifact" // hosted interactive artifact URL (e.g. claude.ai/artifact/...)
	LinkFile     AgentLinkKind = "file"     // local session artifact file on the session's machine (e.g. agy brain .md, claude plan .md)
	LinkExternal AgentLinkKind = "external" // any other external resource URL
)

// AgentLink is a remote URL or local artifact file created or updated by a tool call.
// Exactly one of URL (for LinkArtifact/LinkExternal) or Path (for LinkFile) is set.
type AgentLink struct {
	URL   string        `json:"url,omitempty"`
	Path  string        `json:"path,omitempty"`
	Title string        `json:"title,omitempty"`
	Kind  AgentLinkKind `json:"kind,omitempty"`
	// ID identifies the resource across updates (e.g. an artifact slug or cleaned path),
	// so UIs can deduplicate links when the same resource is updated in a session.
	ID string `json:"id,omitempty"`
}

// AgentToolCall is a tool invocation shown as a card in the transcript.
type AgentToolCall struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"` // e.g. Bash, Edit, read_file
	Kind       ToolCallKind   `json:"kind,omitempty"`
	Title      string         `json:"title,omitempty"` // human summary, e.g. "Run: go test ./..."
	Status     ToolCallStatus `json:"status,omitempty"`
	Input      string         `json:"input,omitempty"`  // truncated JSON/text
	Output     string         `json:"output,omitempty"` // truncated text
	ExitCode   *int           `json:"exit_code,omitzero"`
	Paths      []string       `json:"paths,omitempty"`
	Images     []AgentImage   `json:"images,omitempty"`
	Links      []AgentLink    `json:"links,omitempty"`
	StartedAt  *time.Time     `json:"started_at,omitzero"`
	EndedAt    *time.Time     `json:"ended_at,omitzero"`
	DurationMS *int64         `json:"duration_ms,omitzero"`
	// HasDetail: the hub (or, for an observed session, its machine) holds the call's
	// full input or file snapshots, served by the tool call's detail route (SYR-3K9GB).
	HasDetail bool `json:"has_detail,omitzero"`

	// FullInput, FullInputTruncated and Files travel worker -> hub only: the hub keeps
	// them out of chat_events and browsers, stores them as the call's detail and sets
	// HasDetail. FullInput is an edit-kind call's whole redacted input when Input is cut
	// (up to ToolFullInputMax; past it the head, FullInputTruncated).
	FullInput          string          `json:"full_input,omitempty"`
	FullInputTruncated bool            `json:"full_input_truncated,omitzero"`
	Files              []AgentToolFile `json:"files,omitempty"`
}

// Tool detail limits (SYR-3K9GB, SYR-4BX4X).
const (
	// ToolFullInputMax bounds AgentToolCall.FullInput.
	ToolFullInputMax = 2 << 20
	// ToolSnapshotMax bounds each side of an AgentToolFile.
	ToolSnapshotMax = 1 << 20
	// ToolFileReadMax bounds a file read for the viewer (FSReadResult).
	ToolFileReadMax = 2 << 20
	// ChatImageMax bounds an image read or cached for chat thumbnails (SYR-5FQ0H).
	ChatImageMax = 5 << 20
)

// AgentImage is a reference to an image an agent read or returned (SYR-5FQ0H).
// Browsers fetch it through GET /api/{chats,tasks}/{id}/image using ID (an inline
// image stored by the hub) or Path (a file on the session's machine). Data travels
// worker -> hub only: the hub strips it before storing or broadcasting the event.
type AgentImage struct {
	ID        string `json:"id,omitempty"`
	Path      string `json:"path,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Name      string `json:"name,omitempty"`
	Size      int64  `json:"size,omitzero"`
	TooLarge  bool   `json:"too_large,omitzero"`
	Data      []byte `json:"data,omitempty"`
}

// StripImageData returns a copy of imgs without Data, and the images that carried Data.
func StripImageData(imgs []AgentImage) (stripped []AgentImage, inline []AgentImage) {
	if len(imgs) == 0 {
		return imgs, nil
	}
	hasData := false
	for _, img := range imgs {
		if len(img.Data) > 0 {
			hasData = true
			break
		}
	}
	if !hasData {
		return imgs, nil
	}
	stripped = make([]AgentImage, len(imgs))
	for i, img := range imgs {
		if len(img.Data) > 0 {
			inline = append(inline, img)
			img.Data = nil
		}
		stripped[i] = img
	}
	return stripped, inline
}

// AgentToolFile is one file an edit-kind call changed, as it was before and after the
// call (SYR-4BX4X). HasBefore false: the before state is unknown (the viewer falls back
// to the call's own fragments). Created: the file did not exist before (Before is "").
// Truncated: a side was over ToolSnapshotMax and is left out. Binary: the file looks
// binary; no content is kept.
type AgentToolFile struct {
	Path      string `json:"path"`
	Before    string `json:"before,omitempty"`
	After     string `json:"after,omitempty"`
	HasBefore bool   `json:"has_before"`
	HasAfter  bool   `json:"has_after"`
	Created   bool   `json:"created"`
	Truncated bool   `json:"truncated"`
	Binary    bool   `json:"binary"`
}

// StripDetail returns tc without the worker-only detail fields, and whether it had any.
func (tc *AgentToolCall) StripDetail() (*AgentToolCall, bool) {
	if tc == nil || (tc.FullInput == "" && len(tc.Files) == 0 && !tc.FullInputTruncated) {
		return tc, false
	}
	cp := *tc
	cp.FullInput, cp.FullInputTruncated, cp.Files = "", false, nil
	return &cp, true
}

// SubagentStatus is where a sub-agent is (AgentSubagent.Status).
type SubagentStatus string

const (
	SubagentRunning SubagentStatus = "running"
	SubagentDone    SubagentStatus = "done"
)

// AgentSubagent is one sub-agent's lifecycle event (EventSubagent).
type AgentSubagent struct {
	// ID is the parent's tool call id that started it.
	ID     string         `json:"id"`
	Title  string         `json:"title,omitempty"`
	Status SubagentStatus `json:"status"`
	// Label is what it does now ("Running List files…"), when the agent says.
	Label string `json:"label,omitempty"`
	// TaskID is the agent's own id for the sub-agent (claude's task/agent id, codex's
	// thread id, copilot's agent id), used to locate its transcript for JobDetail.
	TaskID string `json:"task_id,omitempty"`
	// AgentType is the sub-agent's type ("general-purpose", "Explore").
	AgentType string `json:"agent_type,omitempty"`
	// Background: it runs on after its Task call returns (and after the turn).
	Background bool `json:"background,omitzero"`
}

// AgentJob is one step of a background job's life (EventJob). Fields the step doesn't
// know are empty; a consumer merges steps by ToolCallID, else by TaskID.
type AgentJob struct {
	// ToolCallID is the tool call that started it; TaskID the agent's id for it
	// (claude's background task id or agent id).
	ToolCallID string  `json:"tool_call_id,omitempty"`
	TaskID     string  `json:"task_id,omitempty"`
	Kind       JobKind `json:"kind,omitempty"` // on start
	Title      string  `json:"title,omitempty"`
	Command    string  `json:"command,omitempty"`
	AgentType  string  `json:"agent_type,omitempty"`
	Background bool    `json:"background,omitzero"`
	// Status is JobRunning on start, a finished state (JobDone, JobFailed, JobKilled)
	// at the end, "" for a step that only adds ids.
	Status   JobState `json:"status,omitempty"`
	ExitCode *int     `json:"exit_code,omitempty"`
	// OutputFile is where a background shell's output goes (on the agent's machine).
	OutputFile string `json:"output_file,omitempty"`
	// PID is the shell's process when the agent says (grok 2.0): the process tree's shell
	// with that pid is this job's, whatever its command line looks like.
	PID int `json:"pid,omitzero"`
}

// PlanItemStatus is where a plan entry is (AgentPlanItem.Status).
type PlanItemStatus string

const (
	PlanPending    PlanItemStatus = "pending"
	PlanInProgress PlanItemStatus = "in_progress"
	PlanCompleted  PlanItemStatus = "completed"
)

// AgentPlanItem is one entry of the agent's plan / todo list.
type AgentPlanItem struct {
	Text   string         `json:"text"`
	Status PlanItemStatus `json:"status,omitempty"`
}

// ElicitationKind is what an elicitation asks of the user (AgentElicitation.Kind).
type ElicitationKind string

const (
	ElicitPermission ElicitationKind = "permission" // approve a tool call / edit / command
	ElicitQuestion   ElicitationKind = "question"   // the agent asks the user a question (choices and/or free text)
)

// PermissionAction is what a permission prompt would let the agent do
// (AgentPermission.Action).
type PermissionAction string

const (
	PermissionActionRun   PermissionAction = "run"   // execute a shell command
	PermissionActionEdit  PermissionAction = "edit"  // create, edit, or delete files
	PermissionActionRead  PermissionAction = "read"  // read files or search
	PermissionActionFetch PermissionAction = "fetch" // network or URL fetch
	PermissionActionOther PermissionAction = "other" // MCP tool or other capability
)

// OptionKind hints the UI what an elicitation's option does
// (AgentElicitationOption.Kind); "" for an option of no known kind.
type OptionKind string

const (
	OptionAllowOnce    OptionKind = "allow_once"
	OptionAllowAlways  OptionKind = "allow_always"
	OptionRejectOnce   OptionKind = "reject_once"
	OptionRejectAlways OptionKind = "reject_always"
	OptionChoice       OptionKind = "choice" // one answer of a question
)

// AgentPermission is the normalized, user-facing description of a permission prompt,
// populated consistently across all agent adapters so the UI never displays raw tool JSON.
type AgentPermission struct {
	Action  PermissionAction `json:"action"`
	Summary string           `json:"summary,omitempty"`
	Command string           `json:"command,omitempty"`
	Paths   []string         `json:"paths,omitempty"`
	URL     string           `json:"url,omitempty"`
	Tool    string           `json:"tool,omitempty"`
	Cwd     string           `json:"cwd,omitempty"`
	Note    string           `json:"note,omitempty"`
	Raw     string           `json:"raw,omitempty"`
}

// AgentElicitation is a request for the user's decision or input.
type AgentElicitation struct {
	ID         string                   `json:"id"`
	Kind       ElicitationKind          `json:"kind"`
	Title      string                   `json:"title"`
	Detail     string                   `json:"detail,omitempty"`
	Permission *AgentPermission         `json:"permission,omitzero"`
	ToolCall   *AgentToolCall           `json:"tool_call,omitzero"`
	Options    []AgentElicitationOption `json:"options,omitempty"`
	// AllowText means a free-form answer is accepted (questions).
	AllowText bool `json:"allow_text,omitzero"`
	// QuestionID links the hub's question object (q…), set by the hub.
	QuestionID string `json:"question_id,omitempty"`
	// HardStop marks a permission elicitation that tripped a safety valve (path
	// outside the resolved workspace root, destructive operation on a workspace root,
	// sudo/privilege escalation, or force-push to a protected branch). Auto-mode
	// countdown timers must never auto-approve HardStop elicitations (SYR-QMZXW).
	HardStop       bool   `json:"hard_stop,omitzero"`
	HardStopReason string `json:"hard_stop_reason,omitempty"`
}

// AgentElicitationOption is one choice.
type AgentElicitationOption struct {
	ID    string     `json:"id"`
	Label string     `json:"label"`
	Kind  OptionKind `json:"kind,omitempty"`
	// Consequence says what happens if the user picks it; Recommended marks the
	// asker's recommendation (ask_user questions).
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended,omitzero"`
}

// AgentTokenUsage is token accounting for a turn (when the CLI reports it).
// Canonical invariant across all engines and observers:
//   - InputTokens is uncached input tokens (excluding CacheReadTokens and CacheCreateTokens).
//   - OutputTokens is output tokens (including reasoning/thinking tokens where reported).
//   - CacheReadTokens / CacheCreateTokens are prompt-cache reads and writes.
//
// Total input tokens for a turn = InputTokens + CacheReadTokens + CacheCreateTokens.
type AgentTokenUsage struct {
	InputTokens       int64   `json:"input_tokens,omitzero"`
	OutputTokens      int64   `json:"output_tokens,omitzero"`
	CacheReadTokens   int64   `json:"cache_read_tokens,omitzero"`
	CacheCreateTokens int64   `json:"cache_create_tokens,omitzero"`
	CostUSD           float64 `json:"cost_usd,omitzero"` // API-equivalent cost, informational
}

// AgentRateLimit is one subscription window as reported by the CLI or a usage probe.
// AgentCredits is a prepaid credit balance on top of the usage windows.
type AgentCredits struct {
	Balance string `json:"balance,omitempty"`
	// Currency is "USD" when Balance is dollars ("12.34", xAI prepaid); empty for credits.
	Currency  string `json:"currency,omitempty"`
	Unlimited bool   `json:"unlimited,omitzero"`
}

// RateLimitState is how much of a window is left (AgentRateLimit.State); "" when the
// vendor does not say.
type RateLimitState string

const (
	RateLimitOK        RateLimitState = "ok"
	RateLimitWarning   RateLimitState = "warning"   // approaching the limit
	RateLimitExhausted RateLimitState = "exhausted" // requests rejected until ResetsAt
)

type AgentRateLimit struct {
	Window string `json:"window"` // five_hour, seven_day, seven_day_opus, monthly, daily, ...
	// Label is the vendor's name for a bucket ("Gemini Models", "Other Models"); the
	// UI shows it in place of the window's own name. WindowMinutes is the window's
	// length when the vendor gives it.
	Label         string         `json:"label,omitempty"`
	WindowMinutes int            `json:"window_minutes,omitzero"`
	UsedPercent   float64        `json:"used_percent,omitzero"` // 0-100
	ResetsAt      *time.Time     `json:"resets_at,omitzero"`
	State         RateLimitState `json:"state,omitempty"`
	// ObservedAt is when the numbers were read (a fetch, or a session's in-stream
	// report), so a stale snapshot says how old it is (SYR-BA6HV).
	ObservedAt *time.Time `json:"observed_at,omitzero"`
	// BillingURL links to the vendor's credit top-up page, set only on a
	// RateLimitWindowCredits window (BYOK / API-key credits that ran out).
	BillingURL string `json:"billing_url,omitempty"`
}

// RateLimitWindowCredits is the Window of prepaid API credits (a BYOK account's balance):
// exhausted, it has no ResetsAt and stays so until someone tops it up at BillingURL.
const RateLimitWindowCredits = "credits"

// ErrorKind classifies a failure: AgentChatError.Kind and RunDigest.Failure.Category
// (the attempt's failure category).
type ErrorKind string

const (
	ErrKindAuth        ErrorKind = "auth"        // not logged in / token expired: re-login needed
	ErrKindUsageLimit  ErrorKind = "usage_limit" // subscription window exhausted: wait until ResetsAt
	ErrKindRateLimit   ErrorKind = "rate_limit"  // transient throttling: retry shortly
	ErrKindExit        ErrorKind = "exit"        // engine process exited unexpectedly (ExitCode, Stderr)
	ErrKindNotFound    ErrorKind = "not_installed"
	ErrKindModel       ErrorKind = "model"   // unknown/unavailable model
	ErrKindTimeout     ErrorKind = "timeout" // a command or request timed out
	ErrKindProtocol    ErrorKind = "protocol"
	ErrKindOther       ErrorKind = "other"
	ErrKindOOM         ErrorKind = "oom"          // out of memory (SIGKILL/137, Windows job memory)
	ErrKindDiskFull    ErrorKind = "disk_full"    // ENOSPC / out of disk space
	ErrKindMissingTool ErrorKind = "missing_tool" // command not found / exit 127
	ErrKindVerify      ErrorKind = "verify"       // verification command failed (reserved)
	ErrKindAgentError  ErrorKind = "agent_error"  // generic agent/task failure
	ErrKindCanceled    ErrorKind = "canceled"     // task was canceled
	ErrKindLost        ErrorKind = "lost"         // worker disappeared; the attempt was requeued or failed
	ErrKindConflict    ErrorKind = "conflict"     // git merge conflict while stacking blocker branches
	// ErrKindStalled: the hub ended the attempt because the session made no progress
	// through the whole stall ladder (docs/design/stall-handling.md).
	ErrKindStalled ErrorKind = "stalled"
	// ErrKindMemoryPressureShed: the machine's guardrails shed the session to keep the
	// host alive (docs/design/guardrails.md). Not a failure of the work: the hub
	// requeues it without spending a retry. Distinct from oom, which is the job itself
	// running out of memory.
	ErrKindMemoryPressureShed ErrorKind = "memory_pressure_shed"
	// ErrKindMigration is the category of an attempt whose migration to another machine
	// failed (internal/sessionmove).
	ErrKindMigration ErrorKind = "migration"
	// ErrKindPrepare: preparing a checkout from the repo's .syre/checkout.toml failed (its
	// prepare script, a linked file, or the file itself); the agent never started. A
	// retry fails the same way until the repo or the machine is fixed.
	ErrKindPrepare ErrorKind = "prepare"
	// FailureHostMemoryFull is the attempt category for a shed whose session held
	// little of the memory in use (ShedEvidence.Bystander): the machine was full for
	// other reasons. Requeued like any shed, but not counted toward escalation.
	FailureHostMemoryFull ErrorKind = "host_memory_full"
)

// AgentChatError explains why a turn or session failed, with what the user can do.
type AgentChatError struct {
	Kind     ErrorKind  `json:"kind"`
	Message  string     `json:"message"`
	ExitCode *int       `json:"exit_code,omitzero"`
	Stderr   string     `json:"stderr,omitempty"`   // tail, secrets redacted
	ResetsAt *time.Time `json:"resets_at,omitzero"` // usage_limit
	Window   string     `json:"window,omitempty"`   // usage_limit: five_hour, seven_day, monthly, credits...
	// BillingURL links to the provider's credit top-up page, set only with Window
	// RateLimitWindowCredits.
	BillingURL string `json:"billing_url,omitempty"`
	// Retryable means sending the message again may succeed (transient errors).
	Retryable bool `json:"retryable,omitzero"`
	// Shed is set with ErrKindMemoryPressureShed.
	Shed *ShedEvidence `json:"shed,omitzero"`
}

// ShedSession is the kind of session the guardrails supervise, and may shed.
type ShedSession string

const (
	ShedSessionTask   ShedSession = "task"   // a PTY task's agent
	ShedSessionChat   ShedSession = "chat"   // a chat's agent engine
	ShedSessionVerify ShedSession = "verify" // an issue chat's verification command
)

// ShedReason is why the guardrails shed a session.
type ShedReason string

const (
	ShedBelowReserve ShedReason = "host_memory_below_reserve"
	ShedCritical     ShedReason = "kernel_memory_pressure_critical"
	ShedPoolStall    ShedReason = "worker_pool_memory_stall"
	ShedSwapGrowth   ShedReason = "swap_growth"
	ShedCommitLow    ShedReason = "commit_limit_low" // Windows: near the commit limit
)

// ShedEvidence describes a session the guardrails shed under memory pressure.
type ShedEvidence struct {
	// Session is what was shed: a chat's engine or its verification command.
	Session     ShedSession `json:"session"`
	Reason      ShedReason  `json:"reason"`
	RSSMB       uint64      `json:"rss_mb,omitzero"`
	HostAvailMB uint64      `json:"host_avail_mb,omitzero"`
	ReserveMB   uint64      `json:"reserve_mb,omitzero"`
	// ActiveSessions counts the managed sessions running at the shed, this one included.
	ActiveSessions int `json:"active_sessions,omitzero"`
	// HostUsedMB is the host's memory in use at the shed.
	HostUsedMB uint64 `json:"host_used_mb,omitzero"`
	// Bystander: the shed session held little of the memory in use, so the machine
	// was full for other reasons. The hub doesn't count it toward escalation.
	Bystander bool `json:"bystander,omitzero"`
}

// --- Capabilities ---------------------------------------------------------------------

// AgentUsageShared is usage a chat or run on one machine saw for a subscription another
// machine keeps. The hub passes it to the keeper, which takes it as a rider (its own
// poll moves out) so the subscription's numbers stay current.
type AgentUsageShared struct {
	AccountID  string           `json:"account_id"`
	Usage      []AgentRateLimit `json:"usage"`
	FromWorker string           `json:"from_worker,omitempty"`
}

// AgentCapabilitiesReport lists every subscription a worker keeps.
type AgentCapabilitiesReport struct {
	Accounts []AgentAccount `json:"accounts"`
}

// AuthState is an account's login state (AgentAuthStatus.State).
type AuthState string

const (
	AuthOK        AuthState = "ok"
	AuthLoggedOut AuthState = "logged_out"
	AuthExpiring  AuthState = "expiring" // valid but expires soon
	AuthUnknown   AuthState = "unknown"
)

// AuthMethod is how an account signs in (AgentAuthStatus.Method); "" when unknown.
type AuthMethod string

const (
	AuthOAuth          AuthMethod = "oauth"            // a subscription login in the browser
	AuthLongLivedToken AuthMethod = "long_lived_token" // a long-lived token (claude setup-token)
	AuthAPIKey         AuthMethod = "api_key"          // an API key: pay per token
)

// ModelsSource is where an account's model list came from (AgentAccount.ModelsSource).
type ModelsSource string

const (
	ModelsDiscovered ModelsSource = "discovered" // the CLI listed them
	ModelsFallback   ModelsSource = "fallback"   // Syre's built-in list: the CLI could not say
)

// AgentAccount is one subscription (or API key) of one agent CLI, usable on every
// machine that has the CLI installed.
type AgentAccount struct {
	ID        string `json:"id"`         // the subscription's id
	Agent     string `json:"agent"`      // driver name
	Label     string `json:"label"`      // the profile's name
	IsDefault bool   `json:"is_default"` // the agent's first subscription
	Version   string `json:"version,omitempty"`

	Auth            AgentAuthStatus     `json:"auth"`
	Plan            string              `json:"plan,omitempty"` // e.g. max, pro, team (when known)
	Models          []AgentModel        `json:"models,omitempty"`
	ModelsSource    ModelsSource        `json:"models_source,omitempty"`
	DefaultModel    string              `json:"default_model,omitempty"`
	Approvals       []AgentApprovalMode `json:"approval_modes,omitempty"`
	DefaultApproval ApprovalMode        `json:"default_approval_mode,omitempty"`
	Usage           []AgentRateLimit    `json:"usage,omitempty"`
	// Credits is the plan's prepaid balance, when it has one (codex: credits.balance).
	Credits *AgentCredits `json:"credits,omitzero"`
	// UsageNote explains missing usage (e.g. "Not signed in to Grok").
	UsageNote string    `json:"usage_note,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	// ChatSupported is false when this agent has no structured headless protocol.
	ChatSupported bool `json:"chat_supported"`
	// Fork is true when the engine can fork a session (AgentChatOpen.ForkFrom): a copy
	// of the conversation that runs independently of the original.
	Fork bool `json:"fork,omitzero"`
}

// AgentAuthStatus is an account's login state.
type AgentAuthStatus struct {
	State     AuthState  `json:"state"`
	Method    AuthMethod `json:"method,omitempty"`
	Email     string     `json:"email,omitempty"` // shown to the owner only; may be empty
	ExpiresAt *time.Time `json:"expires_at,omitzero"`
	Detail    string     `json:"detail,omitempty"`
}

// AgentModel is one selectable model with its effort levels.
type AgentModel struct {
	ID            string        `json:"id"`
	DisplayName   string        `json:"display_name"`
	Description   string        `json:"description,omitempty"`
	IsDefault     bool          `json:"is_default,omitzero"`
	Efforts       []AgentEffort `json:"efforts,omitempty"`
	DefaultEffort string        `json:"default_effort,omitempty"`
	ContextTokens int64         `json:"context_tokens,omitzero"`
}

// AgentEffort is one reasoning-effort level of a model.
type AgentEffort struct {
	ID    string `json:"id"`              // value passed to the CLI
	Label string `json:"label"`           // "Medium"
	Short string `json:"short,omitempty"` // "Med"
}

// ApprovalIcon is the icon the web app shows for an approval mode (AgentApprovalMode.Icon).
type ApprovalIcon string

const (
	ApprovalIconEye         ApprovalIcon = "eye"          // plan
	ApprovalIconShield      ApprovalIcon = "shield"       // ask
	ApprovalIconShieldCheck ApprovalIcon = "shield-check" // auto
	ApprovalIconShieldAlert ApprovalIcon = "shield-alert" // full access
)

// AgentApprovalMode is one of the agent's own approval/permission modes.
type AgentApprovalMode struct {
	ID          ApprovalMode `json:"id"`
	Label       string       `json:"label"`
	Description string       `json:"description,omitempty"`
	// Risk orders modes for sandbox caps and UI color: 1 read-only/plan, 2 asks,
	// 3 auto/approve-for-me (default), 4 full access (never asks).
	Risk int          `json:"risk"`
	Icon ApprovalIcon `json:"icon,omitempty"`
	// Disabled, when set, explains why the mode can't be used on this worker (e.g.
	// syred runs with --sandbox, which refuses full-access modes).
	Disabled string `json:"disabled,omitempty"`
}

// ApprovalMode is one of Syre's canonical approval modes, shared across every engine.
// Auto is always the default; Plan and Ask are never the default.
type ApprovalMode string

const (
	ApprovalModePlan       ApprovalMode = "plan"
	ApprovalModeAsk        ApprovalMode = "ask"
	ApprovalModeAuto       ApprovalMode = "auto"
	ApprovalModeFullAccess ApprovalMode = "full-access"
)

// KnownApprovalMode parses a canonical approval mode ID (case and surrounding space
// ignored). Returns ("", false) for unrecognized values.
func KnownApprovalMode(id string) (ApprovalMode, bool) {
	switch ApprovalMode(strings.ToLower(strings.TrimSpace(id))) {
	case ApprovalModePlan:
		return ApprovalModePlan, true
	case ApprovalModeAsk:
		return ApprovalModeAsk, true
	case ApprovalModeAuto:
		return ApprovalModeAuto, true
	case ApprovalModeFullAccess:
		return ApprovalModeFullAccess, true
	default:
		return "", false
	}
}

// CanonicalApprovalMode is id's canonical mode, or "" (the account's default) for an
// empty or unknown one: what the hub keeps from a request.
func CanonicalApprovalMode(id ApprovalMode) ApprovalMode {
	m, _ := KnownApprovalMode(string(id))
	return m
}

// NormalizeApprovalMode maps id into one of the four canonical modes, defaulting to
// ApprovalModeAuto (an empty or unknown mode).
func NormalizeApprovalMode(id ApprovalMode) ApprovalMode {
	if m, ok := KnownApprovalMode(string(id)); ok {
		return m
	}
	return ApprovalModeAuto
}

// IsFullAccessApproval reports whether id represents Full access mode.
func IsFullAccessApproval(id ApprovalMode) bool {
	return NormalizeApprovalMode(id) == ApprovalModeFullAccess
}

// SandboxMaxRisk is the highest approval-mode risk a --sandbox worker allows.
const SandboxMaxRisk = 3

// SandboxDisabledReason is the AgentApprovalMode.Disabled text on sandboxed workers.
const SandboxDisabledReason = "This machine runs syred in sandbox mode, which refuses full-access modes."

// Observed session transcripts (SYR-XHAHC). The hub asks a daemon for an observed
// session's transcript when a browser opens its tab (MsgObservedTranscript, answered
// with the same message type and envelope id); with Watch the daemon then streams the
// session's new events (MsgObservedEvents) until the watch lapses. The hub relays them
// to browsers and keeps transcripts in memory only, for a short while (never stored).
const (
	MsgObservedTranscript = "observed.transcript"
	MsgObservedEvents     = "observed.events"
)

// ObservedTranscriptRequest asks for an observed session's transcript. Watch starts (or
// renews) streaming its new events; a watch lapses ObservedWatchTTL after its last renewal.
type ObservedTranscriptRequest struct {
	ExternalID string `json:"external_id"`
	Watch      bool   `json:"watch,omitzero"`
}

// ObservedWatchTTL is how long a watch lasts without renewal.
const ObservedWatchTTL = 5 * time.Minute

// ObservedTranscript is an observed session's transcript as the agent's own store holds
// it, as normalized events (Seq from 1 in file order; TurnID per prompt). Truncated: only
// the latest events are included. Available false: the daemon can't read it (Reason).
type ObservedTranscript struct {
	ExternalID string           `json:"external_id"`
	Available  bool             `json:"available"`
	Reason     string           `json:"reason,omitempty"`
	Truncated  bool             `json:"truncated,omitzero"`
	Events     []AgentChatEvent `json:"events,omitempty"`
}

// MsgObservedToolDetail (hub -> worker, answered with the same type and id) reads one
// tool call's full input from an observed session's own file (SYR-3K9GB): the relayed
// transcript leaves it out (AgentToolCall.HasDetail marks the calls that have one).
const MsgObservedToolDetail = "observed.tool_detail"

// ObservedToolDetailRequest names an observed session and one of its tool calls.
type ObservedToolDetailRequest struct {
	ExternalID string `json:"external_id"`
	CallID     string `json:"call_id"`
}

// ObservedToolDetail is that call's full input; Found false when there is none (Reason).
type ObservedToolDetail struct {
	Found          bool   `json:"found"`
	Reason         string `json:"reason,omitempty"`
	Input          string `json:"input,omitempty"`
	InputTruncated bool   `json:"input_truncated,omitzero"`
}

// ObservedEvents are an observed session's new events (daemon to hub, hub to browsers;
// TaskID is filled in by the hub).
type ObservedEvents struct {
	ExternalID string           `json:"external_id"`
	TaskID     string           `json:"task_id,omitempty"`
	Events     []AgentChatEvent `json:"events"`
	// Reset is true when the observed row switched to a new conversation (/clear,
	// /resume): cached and open-tab transcripts clear prior events before applying Events.
	Reset bool `json:"reset,omitempty"`
}

// Observed session Adopt & Chat Release (SYR-JN03G, SYR-HY0DX).
const (
	// MsgObservedAdopt (hub -> worker, answered with the same type and id) inspects an
	// observed session's live process/lock state and, when allowed (not live, or ForceStop
	// on a standalone CLI PID), stops the process, waits for lock release and marks the
	// session managed so Syre can resume it as an Agent Chat.
	MsgObservedAdopt = "observed.adopt"
	// MsgAgentChatRelease (hub -> worker, answered with the same type and id) closes a
	// managed chat's headless engine (waiting for process exit and lock release), unmarks
	// its agent session id from the observed ManagedSet, and returns CLI resume hints.
	MsgAgentChatRelease = "agent.chat.release"
)

// ObservedAdoptRequest inspects or adopts an observed session on a worker.
type ObservedAdoptRequest struct {
	ExternalID string `json:"external_id"`
	Agent      string `json:"agent,omitempty"`
	// ForceStop asks the daemon to terminate a live standalone CLI PID and wait for
	// exit + lock release. When false, a live process/lock returns OK=false with Live=true.
	ForceStop bool `json:"force_stop,omitzero"`
	// StopGraceS bounds waiting for the CLI process to exit (default 5s).
	StopGraceS int `json:"stop_grace_s,omitzero"`
}

// ObservedAdoptResult reports live state and/or completion of an observed adopt step.
type ObservedAdoptResult struct {
	OK         bool   `json:"ok"`
	ExternalID string `json:"external_id"`
	// SessionID is the conversation the observed row shows now (the agent's session id):
	// the one a chat that adopts it resumes. A row is keyed by its first conversation,
	// so after a /clear the two differ.
	SessionID  string     `json:"session_id,omitempty"`
	Agent      string     `json:"agent,omitempty"`
	Account    string     `json:"account,omitempty"`
	Cwd        string     `json:"cwd,omitempty"`
	Model      string     `json:"model,omitempty"`
	Client     string     `json:"client,omitempty"`
	Live       bool       `json:"live,omitzero"`
	PID        int        `json:"pid,omitzero"`
	Status     ChatStatus `json:"status,omitempty"`
	ActiveJobs int        `json:"active_jobs,omitzero"`
	LockHeld   bool       `json:"lock_held,omitzero"`
	CanStop    bool       `json:"can_stop,omitzero"`
	StoppedPID int        `json:"stopped_pid,omitzero"`
	Reason     string     `json:"reason,omitempty"`
}

// AgentChatReleaseRequest asks a worker to close a chat's engine, release its locks,
// unmark it from observed ManagedSet, and return CLI resume hints.
type AgentChatReleaseRequest struct {
	ChatID         string `json:"chat_id"`
	Agent          string `json:"agent,omitempty"`
	AccountID      string `json:"account_id,omitempty"`
	AgentSessionID string `json:"agent_session_id,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	CancelTurn     bool   `json:"cancel_turn,omitzero"`
	GraceS         int    `json:"grace_s,omitzero"`
	// HintOnly builds the CLI resume hint without closing any running engine (used to
	// render the Released banner after a page reload).
	HintOnly bool `json:"hint_only,omitzero"`
}

// AgentChatReleaseResult carries the release outcome and generic/CLI resume hints.
type AgentChatReleaseResult struct {
	OK         bool              `json:"ok"`
	Error      string            `json:"error,omitempty"`
	SessionID  string            `json:"session_id,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	CLICommand string            `json:"cli_command,omitempty"`
	Env        map[string]string `json:"env,omitempty"` // non-secret account profile env only
}
