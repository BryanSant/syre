package store

import (
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Questions (PRD §5.8b): every question an agent asks the user — ask_user calls, the
// agents' own question and permission prompts, and open requests — is a persistent hub
// object in one fleet-wide queue. It stays open until it is answered (reloads, side
// conversations and abandoned tool calls don't dismiss it).

// QuestionStatus is where a question is in its life (Question.Status).
type QuestionStatus string

const (
	QuestionOpen      QuestionStatus = "open"
	QuestionAnswered  QuestionStatus = "answered"
	QuestionDelegated QuestionStatus = "delegated" // waiting for the orchestrator to decide
	QuestionExpired   QuestionStatus = "expired"   // the agent no longer needs an answer (its prompt went away)
	QuestionCanceled  QuestionStatus = "canceled"  // the user stopped the turn, the chat was deleted, ...
	QuestionDismissed QuestionStatus = "dismissed" // user dismissed a heuristic prose question ("not waiting on me")
)

// Question kinds.
const (
	QuestionKindQuestion   = "question"   // a decision or information
	QuestionKindPermission = "permission" // a tool approval from the agent itself
)

// Question impact levels (docs/design/autopilot-plan.md §3.3).
const (
	QuestionImpactLow    = "low"
	QuestionImpactMedium = "medium"
	QuestionImpactHigh   = "high"
)

// Question reversibility levels (docs/design/autopilot-plan.md §3.2, §3.3).
const (
	QuestionReversibilityReversible    = "reversible"
	QuestionReversibilityHardToReverse = "hard_to_reverse"
)

// QuestionSource is how the hub learned of a question (Question.Source).
type QuestionSource string

const (
	QuestionSourceAskUser     QuestionSource = "ask_user"    // Syre's ask_user MCP tool (validated)
	QuestionSourceElicitation QuestionSource = "elicitation" // the agent's own prompt (permission, AskUserQuestion, ACP)
	QuestionSourceProse       QuestionSource = "prose"       // detected from the closing prose of a completed turn
	QuestionSourceObserved    QuestionSource = "observed"    // native blocking prompt reported by an observed session
)

// Answer delivery paths.
const (
	DeliveryTool   = "tool"   // returned to the agent's pending tool call
	DeliveryWorker = "worker" // forwarded to the agent's own pending prompt
	DeliveryNote   = "note"   // the tool call was abandoned: told before the agent's next turn
	DeliveryChat   = "chat"   // sent as a normal user turn in the chat (prose question)
)

// QuestionOption is one choice with what happens if the user picks it.
type QuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended,omitzero"`
	// Kind hints the UI for permission prompts.
	Kind protocol.OptionKind `json:"kind,omitempty"`
}

// QuestionRef is a reference found in a question (issue, PR, file, Syre sid),
// resolved into a card when possible.
type QuestionRef struct {
	Kind     string `json:"kind"` // issue | pr | file | task | chat | machine | question
	Ref      string `json:"ref"`  // as written: SYR-2Q0CH, #123, internal/x.go, t7qk3m
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
	Excerpt  string `json:"excerpt,omitempty"`
	URL      string `json:"url,omitempty"`
	Resolved bool   `json:"resolved"`
}

// QuestionAnswer is how a question was answered and delivered.
type QuestionAnswer struct {
	OptionID string `json:"option_id,omitempty"`
	// OptionIDs are the options picked of a question that takes any number of them (a
	// prose "multi"), in the question's order; OptionID is then empty and Label lists
	// their labels.
	OptionIDs []string `json:"option_ids,omitempty"`
	Label     string   `json:"label,omitempty"` // the option's label (empty for free text)
	Text      string   `json:"text,omitempty"`  // free text (or a note added to an option)
	// Summary of the side conversation, delivered with the answer.
	Summary string    `json:"summary,omitempty"`
	By      Cause     `json:"by"`
	At      time.Time `json:"at"`
	// Delivery is how it reached the agent (tool, worker, note); DeliveredAt is when.
	Delivery    string     `json:"delivery,omitempty"`
	DeliveredAt *time.Time `json:"delivered_at,omitzero"`
	// Correction is set when the answer replaced an earlier (delegated) one that the
	// agent had already received: it is delivered as a correction note.
	Correction bool `json:"correction,omitzero"`
	// Reverted is set when the user reverted the checkout to the decision checkpoint
	// before resuming with this answer.
	Reverted bool `json:"reverted,omitzero"`
	// Preparing is set while the side-conversation summary is being written; the answer
	// is delivered once it is ready.
	Preparing bool `json:"preparing,omitzero"`
}

// Delegation states.
const (
	DelegationPending    = "pending"    // waiting for the orchestrator
	DelegationDecided    = "decided"    // the orchestrator chose; held briefly so the user can override
	DelegationDelivered  = "delivered"  // sent to the agent
	DelegationOverridden = "overridden" // the user replaced the orchestrator's choice
	DelegationEscalated  = "escalated"  // the orchestrator escalated the question back to the human
	DelegationFailed     = "failed"     // no orchestrator could decide; back in the user's queue
	// DelegationWaiting: autopilot left the open question with the user (Stop says why).
	// With DeliverAt set it continues down its ladder then, unless held.
	DelegationWaiting = "waiting"
)

// AutopilotRule names the rule by which autopilot answered a question, or handed it to
// the orchestrator (QuestionDelegation.Rule; docs/design/autopilot-plan.md §3.5).
type AutopilotRule string

const (
	// AutopilotRuleRecommendation: an ask_user question answered with the option the
	// asking agent recommended.
	AutopilotRuleRecommendation AutopilotRule = "recommendation"
	// AutopilotRuleProseConfidentRecommendation: a prose question of routine stakes that
	// Syre read confidently, answered with the agent's own recommendation.
	AutopilotRuleProseConfidentRecommendation AutopilotRule = "prose_confident_recommendation"
	// AutopilotRuleOrchestrator: no recommendation autopilot may use (or the question is
	// routed to the orchestrator), so the orchestrator decides.
	AutopilotRuleOrchestrator AutopilotRule = "orchestrator"
	// AutopilotRuleNotReversibleTimeout: a not-reversible question nobody answered within
	// the not-reversible timeout, then handled as a routine one (Source says by whom).
	AutopilotRuleNotReversibleTimeout AutopilotRule = "not_reversible_timeout"
)

// AutopilotStop is why autopilot left a question with the user (QuestionDelegation.Stop).
type AutopilotStop string

const (
	// AutopilotStopNotReversible: an answer could not be taken back (an ask_user question
	// marked hard_to_reverse, a prose question of elevated stakes).
	AutopilotStopNotReversible AutopilotStop = "not_reversible"
	// AutopilotStopLoopCap: autopilot answered as many questions in a row in the session
	// as the loop cap allows, with no word from the user in between.
	AutopilotStopLoopCap AutopilotStop = "loop_cap"
)

// QuestionDelegation is the receipt of "Let the orchestrator decide" or an autopilot decision.
type QuestionDelegation struct {
	State         string    `json:"state"`
	RequestedAt   time.Time `json:"requested_at"`
	RequestedBy   Cause     `json:"requested_by"`
	Auto          bool      `json:"auto,omitzero"`            // by an auto-delegate or autonomy rule
	Source        string    `json:"source,omitempty"`         // "recommendation" | "orchestrator"
	AutonomyLevel string    `json:"autonomy_level,omitempty"` // "auto_override" | "full_autopilot"
	// Rule names the autopilot rule that answered the question or handed it to the
	// orchestrator ("" for a delegation a person asked for and for a permission countdown).
	Rule AutopilotRule `json:"rule,omitempty"`
	// Stop is why autopilot left the question with the user (State DelegationWaiting).
	Stop AutopilotStop `json:"stop,omitempty"`
	// HumanTurnAfter is set on an automatic answer once the user sent the session a
	// message after it: the loop cap's count of answers in a row ends there.
	HumanTurnAfter bool   `json:"human_turn_after,omitzero"`
	ChatID         string `json:"chat_id,omitempty"`
	// SentAt is when the question was handed to the orchestrator (a turn started).
	SentAt    *time.Time `json:"sent_at,omitzero"`
	OptionID  string     `json:"option_id,omitempty"`
	Label     string     `json:"label,omitempty"`
	Text      string     `json:"text,omitempty"`
	Rationale string     `json:"rationale,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitzero"`
	// DeliverAt is when a decided answer goes to the agent unless the user overrides it;
	// for a waiting question, when autopilot stops waiting for the user.
	DeliverAt *time.Time `json:"deliver_at,omitzero"`
	// HeldAt is set while the user holds/pauses the hub countdown timer; HeldRemainingMS
	// freezes the remaining milliseconds so resuming recomputes DeliverAt.
	HeldAt           *time.Time `json:"held_at,omitzero"`
	HeldRemainingMS  int64      `json:"held_remaining_ms,omitzero"`
	EscalationReason string     `json:"escalation_reason,omitempty"`
	Note             string     `json:"note,omitempty"`
}

// Thread answerers.
const (
	AnswererFork         = "fork"         // a read-only fork of the asking agent's session
	AnswererOrchestrator = "orchestrator" // the orchestrator's agent with a context pack
)

// QuestionThread is the side conversation ("Discuss in a side chat") attached to a question.
type QuestionThread struct {
	// ChatID is the hidden chat that answers (its events stay out of the chat list).
	ChatID   string `json:"chat_id"`
	Answerer string `json:"answerer"`
	// Agent/AccountID/WorkerID: where the answerer runs (shown in the UI).
	Agent     string `json:"agent,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
	// Status: working while the answerer is replying, idle otherwise, failed.
	Status string `json:"status"`
	// Note explains a fallback ("claude can't fork this session: …").
	Note string `json:"note,omitempty"`
	// Draft is the answer the answerer proposes ("Use this answer").
	Draft     *QuestionDraft `json:"draft,omitzero"`
	StartedAt time.Time      `json:"started_at"`
	// Discarded is set once the answerer chat was closed after the question ended.
	Discarded bool `json:"discarded,omitzero"`
}

// QuestionDraft is a proposed answer from the side conversation.
type QuestionDraft struct {
	OptionID string `json:"option_id,omitempty"`
	Label    string `json:"label,omitempty"`
	Text     string `json:"text,omitempty"`
}

// QuestionMessage is one message of a side conversation.
type QuestionMessage struct {
	QuestionID string    `json:"question_id"`
	Seq        int64     `json:"seq"`
	Role       string    `json:"role"` // user | answerer | system
	Text       string    `json:"text"`
	TurnID     string    `json:"turn_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// QuestionPermission is the normalized description of a permission prompt,
// stored on permission-kind questions so the UI never displays raw tool JSON.
type QuestionPermission struct {
	Action  protocol.PermissionAction `json:"action"`
	Summary string                    `json:"summary,omitempty"`
	Command string                    `json:"command,omitempty"`
	Paths   []string                  `json:"paths,omitempty"`
	URL     string                    `json:"url,omitempty"`
	Tool    string                    `json:"tool,omitempty"`
	Cwd     string                    `json:"cwd,omitempty"`
	Note    string                    `json:"note,omitempty"`
	Raw     string                    `json:"raw,omitempty"`
}

// Question is one question an agent asked the user.
type Question struct {
	ID       string `json:"id"`
	SID      string `json:"sid"`
	ChatID   string `json:"chat_id"`
	TaskID   string `json:"task_id,omitempty"`
	WorkerID string `json:"worker_id,omitempty"`
	Agent    string `json:"agent,omitempty"`
	// AccountID is the worker-local account of the asking session.
	AccountID string         `json:"account_id,omitempty"`
	Kind      string         `json:"kind"`
	Source    QuestionSource `json:"source"`
	// ElicitationID is the chat elicitation showing this question inline.
	ElicitationID string `json:"elicitation_id,omitempty"`
	// HardStop marks a permission prompt that tripped a safety valve (outside workspace
	// root, root deletion, sudo, protected-branch force push). Auto mode never auto-approves it.
	HardStop       bool                `json:"hard_stop,omitzero"`
	HardStopReason string              `json:"hard_stop_reason,omitempty"`
	Prompt         string              `json:"prompt"`
	Context        string              `json:"context,omitempty"`
	WhyNow         string              `json:"why_now,omitempty"`
	Permission     *QuestionPermission `json:"permission,omitzero"`
	Options        []QuestionOption    `json:"options,omitempty"`
	AllowText      bool                `json:"allow_text"`
	Recommendation string              `json:"recommendation,omitempty"` // the recommended option's id
	Rationale      string              `json:"rationale,omitempty"`
	Category       string              `json:"category,omitempty"`
	Impact         string              `json:"impact,omitempty"`        // "" (treated as "medium") | "low" | "medium" | "high"
	Reversibility  string              `json:"reversibility,omitempty"` // "" | "reversible" | "hard_to_reverse"
	// Blocks lists what waits on the answer (declared by the agent and derived).
	Blocks   []string       `json:"blocks,omitempty"`
	GroupKey string         `json:"group_key,omitempty"`
	Refs     []QuestionRef  `json:"refs,omitempty"`
	Status   QuestionStatus `json:"status"`
	// BlockedSince is when the agent first asked (re-asks keep it).
	BlockedSince time.Time  `json:"blocked_since"`
	SnoozedUntil *time.Time `json:"snoozed_until,omitzero"`
	// Abandoned: the agent's tool call ended without an answer; the answer is delivered
	// as a note before its next turn.
	Abandoned bool `json:"abandoned,omitzero"`
	// AskCount counts identical re-asks mapped to this card; Rejections counts
	// under-specified attempts rejected before it was accepted.
	AskCount          int                 `json:"ask_count"`
	Rejections        int                 `json:"rejections,omitzero"`
	Answer            *QuestionAnswer     `json:"answer,omitzero"`
	Delegation        *QuestionDelegation `json:"delegation,omitzero"`
	Thread            *QuestionThread     `json:"thread,omitzero"`
	CheckpointRef     string              `json:"checkpoint_ref,omitempty"`
	CheckpointSHA     string              `json:"checkpoint_sha,omitempty"`
	CheckpointWorkdir string              `json:"checkpoint_workdir,omitempty"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
	ClosedAt          *time.Time          `json:"closed_at,omitzero"`
}

// Pending reports whether the question still waits for a decision (open or delegated).
func (q Question) Pending() bool {
	return q.Status == QuestionOpen || q.Status == QuestionDelegated
}

// EffectiveImpact returns the normalized impact level, defaulting empty values to "medium".
func (q Question) EffectiveImpact() string {
	switch strings.ToLower(strings.TrimSpace(q.Impact)) {
	case QuestionImpactLow:
		return QuestionImpactLow
	case QuestionImpactHigh:
		return QuestionImpactHigh
	default:
		return QuestionImpactMedium
	}
}

// IsHardToReverse reports whether q is explicitly marked hard_to_reverse.
func (q Question) IsHardToReverse() bool {
	return strings.EqualFold(strings.TrimSpace(q.Reversibility), QuestionReversibilityHardToReverse)
}

// WaitsOnUser reports whether autopilot left open question q with the user
// (DelegationWaiting).
func (q Question) WaitsOnUser() bool {
	return q.Status == QuestionOpen && q.Delegation != nil && q.Delegation.State == DelegationWaiting
}

// QuestionFilter selects questions, newest first. Zero values mean no filter.
type QuestionFilter struct {
	// Statuses limits to these statuses ("" entries ignored).
	Statuses []QuestionStatus
	ChatID   string
	TaskID   string
	// UndeliveredOnly keeps answered questions whose answer has not reached the agent.
	UndeliveredOnly bool
	Since           time.Time
	Limit           int
}

// QuestionReject records an under-specified ask_user call that was sent back to the agent.
type QuestionReject struct {
	ID        int64     `json:"id"`
	ChatID    string    `json:"chat_id"`
	Agent     string    `json:"agent,omitempty"`
	Missing   string    `json:"missing"` // comma-separated fields
	CreatedAt time.Time `json:"created_at"`
}
