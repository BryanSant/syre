package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/KanArtist/ka/pkg/kaspec"
)

var (
	// ErrInvalidWork is returned when a work-model record fails validation
	// (invalid kind, status, priority, hierarchy nesting, missing required fields, etc.).
	ErrInvalidWork = errors.New("invalid work item")
	// ErrCycle is returned when adding a blocked_by edge or changing a parent would create a cycle.
	ErrCycle = errors.New("dependency cycle detected")
	// ErrDuplicate is returned when a unique constraint (e.g. repo remote_url per project) is violated.
	ErrDuplicate = errors.New("duplicate record")
)

// Ticket kinds (ka vocabulary: containers initiative/epic + work ticket kinds).
const (
	TicketKindInitiative = kaspec.KindInitiative
	TicketKindEpic       = kaspec.KindEpic
	TicketKindFeature    = "feature"
	TicketKindBug        = "bug"
	TicketKindChore      = "chore"
	TicketKindSpike      = "spike"
)

var TicketKinds = []string{
	TicketKindInitiative,
	TicketKindEpic,
	TicketKindFeature,
	TicketKindBug,
	TicketKindChore,
	TicketKindSpike,
}

// Ticket statuses (docs/design/work.md).
const (
	TicketStatusBacklog  = "backlog"
	TicketStatusReady    = "ready"
	TicketStatusRunning  = "running"
	TicketStatusAwaitingDecision = "awaiting_decision"
	TicketStatusReview   = "review"
	TicketStatusDone     = "done"
	TicketStatusFailed   = "failed"
	TicketStatusCanceled = "canceled"
)

// Attempt statuses stored on attempts.status. An empty status means the attempt
// is still open (a turn has been dispatched and has not finished).
const (
	AttemptReview    = "review"
	AttemptAwaitingDecision = "awaiting_decision"
	AttemptFailed    = "failed"
	AttemptCompleted = "completed"
	AttemptCanceled  = "canceled"
)

// ValidAttemptStatus reports whether s may be stored on an attempt row.
// The empty string is the open (in-flight) status.
func ValidAttemptStatus(s string) bool {
	switch s {
	case "", AttemptReview, AttemptAwaitingDecision, AttemptFailed, AttemptCompleted, AttemptCanceled:
		return true
	default:
		return false
	}
}

var TicketStatuses = []string{
	TicketStatusBacklog,
	TicketStatusReady,
	TicketStatusRunning,
	TicketStatusAwaitingDecision,
	TicketStatusReview,
	TicketStatusDone,
	TicketStatusFailed,
	TicketStatusCanceled,
}

// TicketPriorities reuses ka's fixed priority vocabulary (P0..P3).
var TicketPriorities = kaspec.Priorities

// AcceptanceItem reuses kaspec.AcceptanceItem ({Text, Done}).
type AcceptanceItem = kaspec.AcceptanceItem

// ValidTicketKind reports whether k is a valid ticket kind.
func ValidTicketKind(k string) bool {
	return slices.Contains(TicketKinds, k)
}

// ValidTicketStatus reports whether s is a valid ticket status.
func ValidTicketStatus(s string) bool {
	return slices.Contains(TicketStatuses, s)
}

// ValidTicketPriority reports whether p is a valid ka priority (P0..P3).
func ValidTicketPriority(p string) bool {
	return slices.Contains(TicketPriorities, p)
}

// IsContainerKind reports whether k is a container kind (initiative or epic).
func IsContainerKind(k string) bool {
	return kaspec.IsContainerKind(k)
}

// ValidateTicketHierarchy checks ka's parent/child kind rules:
//   - initiative cannot have a parent;
//   - epic may have no parent or an initiative parent;
//   - other tickets may have an initiative, epic, or another ticket as parent.
func ValidateTicketHierarchy(childKind, parentKind string) error {
	if parentKind == "" {
		return nil
	}
	if msg := kaspec.HierarchyProblem(childKind, parentKind); msg != "" {
		return fmt.Errorf("%w: %s", ErrInvalidWork, msg)
	}
	return nil
}

// Ticket orphan policies: what happens when a ticket's lease expires (machine lost).
const (
	TicketOrphanPolicyRequeue = "requeue"
	TicketOrphanPolicyFail    = "fail"
)

// DefaultTicketLeaseTTL is the default duration of a ticket lease (docs/design/work.md).
const DefaultTicketLeaseTTL = 10 * time.Minute

// ValidTicketOrphanPolicy reports whether p is a valid ticket orphan policy.
func ValidTicketOrphanPolicy(p string) bool {
	return p == TicketOrphanPolicyRequeue || p == TicketOrphanPolicyFail
}

// Autonomy approval modes for ticket chats (project default, per-ticket override).
const (
	AutonomyApprovalAutonomous = "autonomous"
	AutonomyApprovalAsk        = "ask"
)

// ValidAutonomyApprovalMode reports whether m is empty (unset) or a valid approval_mode.
func ValidAutonomyApprovalMode(m string) bool {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "", AutonomyApprovalAutonomous, AutonomyApprovalAsk:
		return true
	default:
		return false
	}
}

// Question autonomy levels (global default and per-project/ticket override):
//   - manual (Level 0, default): always halt and ask the user.
//   - auto_override (Level 1): auto-answer and hold for DelegationGraceSeconds so the user can override.
//   - full_autopilot (Level 2): commit immediately with zero grace wait and never show in Needs You.
const (
	QuestionAutonomyManual        = "manual"
	QuestionAutonomyAutoOverride  = "auto_override"
	QuestionAutonomyFullAutopilot = "full_autopilot"
)

// NormalizeQuestionAutonomy canonicalizes a question autonomy level (including numeric
// shorthands "0"/"1"/"2"). Empty string means unset/inherit.
func NormalizeQuestionAutonomy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return ""
	case "0", QuestionAutonomyManual:
		return QuestionAutonomyManual
	case "1", QuestionAutonomyAutoOverride:
		return QuestionAutonomyAutoOverride
	case "2", QuestionAutonomyFullAutopilot:
		return QuestionAutonomyFullAutopilot
	default:
		return strings.ToLower(strings.TrimSpace(s))
	}
}

// ValidQuestionAutonomy reports whether s is empty (inherit) or a valid question autonomy level.
func ValidQuestionAutonomy(s string) bool {
	switch NormalizeQuestionAutonomy(s) {
	case "", QuestionAutonomyManual, QuestionAutonomyAutoOverride, QuestionAutonomyFullAutopilot:
		return true
	default:
		return false
	}
}

// Scheduling dispatch granularity (fleet default, overridable per project; SYR-RMP1P):
//   - initiative: prioritize tickets belonging to initiatives already in progress
//   - epic (default): prioritize tickets belonging to epics already in progress
//   - ticket: dispatch highest-priority ready tickets globally regardless of grouping
const (
	DispatchUnitInitiative = "initiative"
	DispatchUnitEpic       = "epic"
	DispatchUnitTicket     = "ticket"
)

// NormalizeDispatchUnit canonicalizes a dispatch_unit value. Empty string means unset/inherit.
func NormalizeDispatchUnit(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// ValidDispatchUnit reports whether s is a valid non-empty dispatch_unit value.
func ValidDispatchUnit(s string) bool {
	switch NormalizeDispatchUnit(s) {
	case DispatchUnitInitiative, DispatchUnitEpic, DispatchUnitTicket:
		return true
	default:
		return false
	}
}

// AutonomyPolicy holds project defaults and per-ticket overrides for Autopilot.
// Pointer fields allow per-ticket overrides to distinguish unset from explicit false/0.
type AutonomyPolicy struct {
	RetryLimit         *int   `json:"retry_limit,omitzero"`
	CrossReview        *bool  `json:"cross_review,omitzero"`
	EscalateOnBlocker  *bool  `json:"escalate_on_blocker,omitzero"`
	ExpandScope        *bool  `json:"expand_scope,omitzero"`
	OptimisticChaining *bool  `json:"optimistic_chaining,omitzero"`
	ApprovalMode       string `json:"approval_mode,omitempty"`
	QuestionAutonomy   string `json:"question_autonomy,omitempty"`
}

// Ticket lease holder types.
const (
	LeaseHolderFleet    = "fleet"
	LeaseHolderExternal = "external"
)

// DefaultExternalTicketLeaseTTL is the default idle TTL for an external agent lease.
const DefaultExternalTicketLeaseTTL = 20 * time.Minute

// TicketLease records the active lease on a running or awaiting_decision ticket.
// Fleet leases carry WorkerID/TaskID (renewed by syred heartbeats); external
// agent leases carry Actor/SessionID (renewed by MCP activity).
type TicketLease struct {
	HolderType  string     `json:"holder_type,omitempty"` // "fleet" | "external"
	Actor       string     `json:"actor,omitempty"`
	SessionID   string     `json:"session_id,omitempty"`
	WorkerID    string     `json:"worker_id,omitempty"`
	TaskID      string     `json:"task_id,omitempty"`
	ExpiresAt   time.Time  `json:"expires_at"`
	HeartbeatAt *time.Time `json:"heartbeat_at,omitzero"`
}

// ExpiredTicketLease describes a ticket whose lease expired and was transitioned
// according to its orphan policy.
type ExpiredTicketLease struct {
	Ticket      Ticket `json:"ticket"`
	PriorStatus string `json:"prior_status"`
	HolderType  string `json:"holder_type,omitempty"`
	Actor       string `json:"actor,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	WorkerID    string `json:"worker_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
}

// TicketHints are optional placement hints for Autopilot scheduling.
type TicketHints struct {
	Machine  string   `json:"machine,omitempty"`
	Agent    string   `json:"agent,omitempty"`
	Model    string   `json:"model,omitempty"`
	Effort   string   `json:"effort,omitempty"`
	OS       string   `json:"os,omitempty"`
	Arch     string   `json:"arch,omitempty"`
	GPU      bool     `json:"gpu,omitzero"`
	MinRAMGB int      `json:"min_ram_gb,omitzero"`
	Tools    []string `json:"tools,omitempty"`
}

// Ticket is a work item in Syre's work model (docs/design/work.md):
// ka fields plus Syre runtime fields. Attempt history is one row per loop
// iteration in the attempts table; Ticket.Attempt is the latest attempt number.
type Ticket struct {
	ID           string           `json:"id"`
	SID          string           `json:"sid"`
	Slug         string           `json:"slug"`
	ExternalID   string           `json:"external_id,omitempty"`
	ProjectID    string           `json:"project_id"`
	ParentID     string           `json:"parent_id,omitempty"`
	Kind         string           `json:"kind"`
	Title        string           `json:"title"`
	Body         string           `json:"body,omitempty"`
	Acceptance   []AcceptanceItem `json:"acceptance"`
	Labels       []string         `json:"labels"`
	Priority     string           `json:"priority"`
	Status       string           `json:"status"`
	Assignee     string           `json:"assignee,omitempty"`
	OrphanPolicy string           `json:"orphan_policy"`
	Hints        TicketHints      `json:"hints,omitzero"`
	SteeringNote string           `json:"steering_note,omitempty"`
	QueueRank    int              `json:"queue_rank,omitzero"`
	VerifyCmd    string           `json:"verify_cmd,omitempty"`
	Autonomy     AutonomyPolicy   `json:"autonomy,omitzero"`
	Attempt      int              `json:"attempt,omitzero"`
	Lease        *TicketLease     `json:"lease,omitzero"`
	CreatedAt    time.Time        `json:"created_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
	// DisplayID is the ID part of the ticket's reference (TicketDisplayID): ExternalID, else
	// its primary external ref's ID (KanArtist SYR-A1B23, Jira PLAT-1043), else the upper-case
	// SID (I7QK3M). Computed when the ticket is read; never stored. URLs and APIs keep ID/SID.
	DisplayID string `json:"display_id,omitempty"`
	// Ref is the primary external ref: the most recently synced one (then by tracker
	// and ID). Read with the ticket; ListExternalRefs has them all.
	Ref *ExternalRef `json:"ref,omitzero"`
}

// TicketDisplayID is the ID prefix shown in output: ExternalID (or primary external ref),
// else uppercase SID (e.g. PLAT-1043 or I7QK3M). URLs keep lowercase SID.
func TicketDisplayID(t Ticket) string {
	if t.ExternalID != "" {
		return t.ExternalID
	}
	if t.Ref != nil && t.Ref.ExternalID != "" {
		return t.Ref.ExternalID
	}
	return strings.ToUpper(t.SID)
}

// TicketRef returns the canonical user- and agent-facing reference for t:
// DisplayID + "-" + Slug (e.g. I7QK3M-auth-retry or PLAT-1043-auth-retry).
func TicketRef(t Ticket) string {
	id := TicketDisplayID(t)
	if t.Slug != "" {
		return id + "-" + t.Slug
	}
	return id
}

// ParseTicketRefID extracts the canonical lookup key from a ticket reference:
//   - UUIDv7 strings are returned unchanged.
//   - Syre issue references (e.g. "i7qk3m", "I7QK3M", "I7QK3M-compiler-warnings")
//     have any trailing "-<slug>" stripped and are lowercased to the stored SID.
//   - Anything else (e.g. external IDs like "PLAT-1043" or "PLAT-1043-auth-retry")
//     is returned trimmed so the store can match exact or prefix external IDs.
func ParseTicketRefID(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if len(ref) == 36 && ref[8] == '-' && ref[13] == '-' && ref[18] == '-' && ref[23] == '-' {
		return ref
	}
	head, _, _ := strings.Cut(ref, "-")
	if low := strings.ToLower(head); ids.Valid(ids.Ticket, low) {
		return low
	}
	return ref
}

// TicketMatchesRef reports whether ref names t: its UUID, its SID (any case, with or
// without a trailing "-<slug>", current or stale), its external ID or primary external
// ref's ID (case-insensitive, with or without a slug), or its canonical TicketRef. It is the
// in-memory counterpart of Store.GetTicketByRef (web: ticketMatchesId in ticket-label.ts).
func TicketMatchesRef(t Ticket, ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	if ref == t.ID || strings.EqualFold(ref, TicketRef(t)) {
		return true
	}
	if t.SID != "" && ParseTicketRefID(ref) == t.SID {
		return true
	}
	low := strings.ToLower(ref)
	for _, ext := range []string{t.ExternalID, refExternalID(t)} {
		if ext == "" {
			continue
		}
		e := strings.ToLower(ext)
		if low == e || strings.HasPrefix(low, e+"-") {
			return true
		}
	}
	return false
}

func refExternalID(t Ticket) string {
	if t.Ref == nil {
		return ""
	}
	return t.Ref.ExternalID
}

// NormalizeExternalID trims an external issue ID and validates it: no whitespace, at most
// 64 characters, and not itself shaped like a Syre issue ID (I7QK3M), which lookups would
// read as the Syre ID. "" (none) is valid.
func NormalizeExternalID(ext string) (string, error) {
	ext = strings.TrimSpace(ext)
	if ext == "" {
		return "", nil
	}
	if len(ext) > 64 {
		return "", fmt.Errorf("%w: external_id is longer than 64 characters", ErrInvalidWork)
	}
	if strings.ContainsFunc(ext, unicode.IsSpace) {
		return "", fmt.Errorf("%w: external_id %q must not contain spaces", ErrInvalidWork, ext)
	}
	if ids.Valid(ids.Ticket, strings.ToLower(ext)) {
		return "", fmt.Errorf("%w: external_id %q looks like a Syre issue ID; use the tracker's own ID (e.g. PLAT-1043)", ErrInvalidWork, ext)
	}
	return ext, nil
}

// NormalizeTicketSlug validates an explicit slug via kaspec.NormalizeSlug (1-4 lowercase
// words, <= 24 chars, accent-folded), or derives one from title via kaspec.DeriveSlug
// with a deterministic fallback so the result is always valid and non-empty.
func NormalizeTicketSlug(slug, title, fallbackKind string) (string, error) {
	if s := strings.TrimSpace(slug); s != "" {
		norm, err := kaspec.NormalizeSlug(s)
		if err != nil {
			return "", fmt.Errorf("%w: invalid slug: %v (%s)", ErrInvalidWork, err, kaspec.SlugRule)
		}
		return norm, nil
	}
	if derived := kaspec.DeriveSlug(title); derived != "" {
		return derived, nil
	}
	if fb := kaspec.DeriveSlug(fallbackKind); fb != "" {
		return fb, nil
	}
	return "issue", nil
}

// Attempt is one loop iteration of a ticket or an ad-hoc task.
// Machine is filled by REST and inspect from the worker name; it is not stored.
type Attempt struct {
	ID              string     `json:"id"`
	TicketID        string     `json:"ticket_id,omitempty"`
	TaskID          string     `json:"task_id"`
	ChatID          string     `json:"chat_id,omitempty"`
	Attempt         int        `json:"attempt"`
	WorkerID        string     `json:"worker_id,omitempty"`
	AccountID       string     `json:"account_id,omitempty"`
	Agent           string     `json:"agent,omitempty"`
	Model           string     `json:"model,omitempty"`
	Machine         string     `json:"machine,omitempty"`
	QueuedAt        *time.Time `json:"queued_at,omitzero"`
	StartedAt       *time.Time `json:"started_at,omitzero"`
	EndedAt         *time.Time `json:"ended_at,omitzero"`
	QueueWaitS      *int64     `json:"queue_wait_s,omitzero"`
	DurationS       *int64     `json:"duration_s,omitzero"`
	ExitCode        *int       `json:"exit_code,omitzero"`
	Status          string     `json:"status,omitempty"`
	FailureCategory string     `json:"failure_category,omitempty"`
	VerifyCmd       string     `json:"verify_cmd,omitempty"`
	VerifyExit      *int       `json:"verify_exit,omitzero"`
	VerifyPassed    *int       `json:"verify_passed,omitzero"`
	VerifyFailed    *int       `json:"verify_failed,omitzero"`
	TokensIn        int64      `json:"tokens_in,omitzero"`
	TokensOut       int64      `json:"tokens_out,omitzero"`
	CostUSD         *float64   `json:"cost_usd,omitzero"`
	GitJSON         string     `json:"git_json,omitempty"`
	// Substitution records that placement ran this attempt on a different agent
	// than the one requested, because a provider.disable was in force.
	Substitution string `json:"substitution,omitempty"`
	// WorkKey, MachineClass and the resource use are stamped when the attempt ends
	// (SetAttemptProfileFields), never by UpsertAttempt.
	WorkKey      string  `json:"work_key,omitempty"`
	MachineClass string  `json:"machine_class,omitempty"`
	PeakRSSMB    uint64  `json:"peak_rss_mb,omitzero"`
	CPUSeconds   float64 `json:"cpu_s,omitzero"`
	// Cause is why the attempt started: "" for a normal run, AttemptCauseMigration when
	// the task moved to another machine (SYR-M7HZ5). PrevAttemptID is the attempt it
	// continues; Detail a line about it (where it moved from, or why the move failed).
	Cause         string `json:"cause,omitempty"`
	PrevAttemptID string `json:"prev_attempt_id,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

// AttemptCauseMigration marks an attempt that a task migration started.
const AttemptCauseMigration = "migration"

// NormalizeAndValidateTicket fills default values for omitted fields and validates invariants.
func NormalizeAndValidateTicket(t *Ticket) error {
	t.Title = strings.TrimSpace(t.Title)
	if t.Title == "" {
		return fmt.Errorf("%w: title is required", ErrInvalidWork)
	}
	t.Kind = strings.ToLower(strings.TrimSpace(t.Kind))
	if t.Kind == "" {
		t.Kind = TicketKindFeature
	}
	if !ValidTicketKind(t.Kind) {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidWork, t.Kind)
	}
	t.Priority = strings.ToUpper(strings.TrimSpace(t.Priority))
	if t.Priority == "" {
		t.Priority = "P2"
	}
	if !ValidTicketPriority(t.Priority) {
		return fmt.Errorf("%w: unknown priority %q", ErrInvalidWork, t.Priority)
	}
	t.Status = strings.ToLower(strings.TrimSpace(t.Status))
	if t.Status == "" {
		t.Status = TicketStatusBacklog
	}
	if !ValidTicketStatus(t.Status) {
		return fmt.Errorf("%w: unknown status %q", ErrInvalidWork, t.Status)
	}
	t.OrphanPolicy = strings.ToLower(strings.TrimSpace(t.OrphanPolicy))
	if t.OrphanPolicy == "" {
		t.OrphanPolicy = TicketOrphanPolicyRequeue
	}
	if !ValidTicketOrphanPolicy(t.OrphanPolicy) {
		return fmt.Errorf("%w: unknown orphan_policy %q", ErrInvalidWork, t.OrphanPolicy)
	}
	t.Autonomy.ApprovalMode = strings.ToLower(strings.TrimSpace(t.Autonomy.ApprovalMode))
	if !ValidAutonomyApprovalMode(t.Autonomy.ApprovalMode) {
		return fmt.Errorf("%w: unknown autonomy.approval_mode %q", ErrInvalidWork, t.Autonomy.ApprovalMode)
	}
	slug, err := NormalizeTicketSlug(t.Slug, t.Title, t.Kind)
	if err != nil {
		return err
	}
	t.Slug = slug
	ext, err := NormalizeExternalID(t.ExternalID)
	if err != nil {
		return err
	}
	t.ExternalID = ext
	t.Assignee = strings.TrimSpace(t.Assignee)
	t.SteeringNote = strings.TrimSpace(t.SteeringNote)
	if t.QueueRank < 0 {
		t.QueueRank = 0
	}
	if t.Acceptance == nil {
		t.Acceptance = []AcceptanceItem{}
	}
	if t.Labels == nil {
		t.Labels = []string{}
	}
	return nil
}

// TicketFilter filters ListTickets queries. Zero fields mean no filter.
type TicketFilter struct {
	ProjectID string
	ParentID  string
	// RootOnly, when true and ParentID is empty, returns only top-level tickets (parent_id IS NULL).
	RootOnly bool
	Status   string
	Kind     string
	Limit    int
}

// TicketEdge represents a blocked_by DAG edge: TicketID is blocked by BlockedByID.
type TicketEdge struct {
	TicketID    string    `json:"ticket_id"`
	BlockedByID string    `json:"blocked_by_id"`
	CreatedAt   time.Time `json:"created_at"`
}

// TicketRepoBinding binds a ticket to one of its project's registered repos.
type TicketRepoBinding struct {
	TicketID     string `json:"ticket_id"`
	RepoID       string `json:"repo_id"`
	BaseBranch   string `json:"base_branch,omitempty"`
	TargetBranch string `json:"target_branch,omitempty"`
}

// TaskWorktree records one provisioned git worktree reported back on a task.
type TaskWorktree struct {
	RepoName     string `json:"repo_name"`
	CheckoutPath string `json:"checkout_path"`
	WorktreePath string `json:"worktree_path"`
	Branch       string `json:"branch,omitempty"`
	BaseSHA      string `json:"base_sha,omitempty"`
}

// ExternalRef links a Syre ticket to an external tracker item (ka, GitHub, Jira, etc.).
type ExternalRef struct {
	TicketID   string `json:"ticket_id"`
	Tracker    string `json:"tracker"`
	ExternalID string `json:"external_id"`
	URL        string `json:"url,omitempty"`
	Version    string `json:"version,omitempty"`
	// SyncedAt is the ticket's updated_at as of the last pull or push for this ref.
	SyncedAt time.Time `json:"synced_at,omitzero"`
}

// Tracker is an external tracker synced into a project (ka, GitHub Projects, Jira, ...).
// ID doubles as the tracker name in ExternalRef.Tracker.
type Tracker struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Kind       string    `json:"kind"`
	ConfigJSON string    `json:"config_json,omitempty"`
	Cursor     string    `json:"cursor,omitempty"`
	Enabled    bool      `json:"enabled"`
	LastPullAt time.Time `json:"last_pull_at,omitzero"`
	LastPushAt time.Time `json:"last_push_at,omitzero"`
	LastError  string    `json:"last_error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// TicketRollup is the computed progress summary for an initiative or epic (never stored).
type TicketRollup struct {
	TicketID string `json:"ticket_id"`
	Total    int    `json:"total"`
	Done     int    `json:"done"`
	Running  int    `json:"running"`
	Blocked  int    `json:"blocked"`
}

// TicketDigestRaw is the latest non-empty task digest JSON for one ticket.
// The API turns it into a one-line summary for board cards.
type TicketDigestRaw struct {
	TicketID   string
	DigestJSON string
}

// TicketDigestLine is the board's one-line view of a ticket's latest run digest.
type TicketDigestLine struct {
	TicketID string `json:"ticket_id"`
	Summary  string `json:"summary,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Machine  string `json:"machine,omitempty"`
	Attempt  int    `json:"attempt,omitzero"`
}

// MaxTicketCommentChars is the maximum length (in runes) of a short progress comment.
// Typed comments such as decision, resolution, question, answer, and note allow up to
// MaxTypedCommentChars and are token-budgeted at read time.
const (
	MaxTicketCommentChars = 500
	MaxTypedCommentChars  = 16000
)

// Ticket comment kinds (ka vocabulary).
const (
	CommentKindNote       = "note"
	CommentKindProgress   = "progress"
	CommentKindDecision   = "decision"
	CommentKindQuestion   = "question"
	CommentKindAnswer     = "answer"
	CommentKindResolution = "resolution"
)

// TicketCommentKinds lists all valid typed comment kinds.
var TicketCommentKinds = []string{
	CommentKindNote,
	CommentKindProgress,
	CommentKindDecision,
	CommentKindQuestion,
	CommentKindAnswer,
	CommentKindResolution,
}

// ValidCommentKind reports whether k is a valid ticket comment kind.
func ValidCommentKind(k string) bool {
	return slices.Contains(TicketCommentKinds, k)
}

// TicketComment is a typed, attributable comment posted on a ticket.
type TicketComment struct {
	ID         string    `json:"id"`
	TicketID   string    `json:"ticket_id"`
	Kind       string    `json:"kind"`
	Author     string    `json:"author"`
	SessionID  string    `json:"session_id,omitempty"`
	Supersedes string    `json:"supersedes,omitempty"`
	Body       string    `json:"body"`
	CreatedAt  time.Time `json:"created_at"`
}

// TicketEvent is one append-only audit log entry for a ticket.
type TicketEvent struct {
	Seq         int64     `json:"seq"`
	TicketID    string    `json:"ticket_id"`
	Actor       string    `json:"actor"`
	SessionID   string    `json:"session_id,omitempty"`
	Kind        string    `json:"kind"`
	PayloadJSON string    `json:"payload_json,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// TicketEvent kinds.
const (
	TicketEventCreated      = "created"
	TicketEventUpdated      = "updated"
	TicketEventClaimed      = "claimed"
	TicketEventReleased     = "released"
	TicketEventLeaseExpired = "lease_expired"
	TicketEventTransitioned = "transitioned"
	TicketEventChecked      = "checked"
	TicketEventCommented    = "commented"
	TicketEventAsked        = "asked"
	TicketEventAnswered     = "answered"
	TicketEventPromoted     = "signal_promoted"
)

// TaskFollowup is a proposed follow-up ticket recorded by an agent session via ticket_followup.
type TaskFollowup struct {
	Title     string    `json:"title"`
	Why       string    `json:"why,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
}
