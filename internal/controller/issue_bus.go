package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
)

// issueBusPart is the Hub state of the issue bus: the ephemeral signal store, issue
// presence and the progress throttle.
type issueBusPart struct {
	signals          *signals.Store
	issuePresence    *IssuePresence
	progressMu       sync.Mutex
	progressThrottle map[string]time.Time
}

// init creates issue presence, the progress throttle and an in-memory signal store
// (the Server replaces it with signals.db).
func (p *issueBusPart) init(h *Hub) {
	p.issuePresence = newIssuePresence()
	p.progressThrottle = map[string]time.Time{}
	if sigStore, err := signals.Open(h.ctx, ":memory:"); err == nil {
		p.signals = sigStore
		sigStore.StartReaper(h.ctx, signals.DefaultReapInterval, signals.DefaultAckGrace)
	}
}

// stop closes the signal store.
func (*issueBusPart) stop(h *Hub) {
	if st := h.SignalsStore(); st != nil {
		_ = st.Close() // an in-memory database: nothing to lose
	}
}

// IssueError is a structured, actionable error returned by issue-bus and signal operations.
// Inspired by KanArtist's engine.Error so any agent can self-correct on the first retry.
type IssueError struct {
	Code    IssueErrorCode `json:"code"`
	Message string         `json:"message"`
	Fix     string         `json:"fix,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

func (e *IssueError) Error() string {
	s := string(e.Code) + ": " + e.Message
	if e.Fix != "" {
		s += " (fix: " + e.Fix + ")"
	}
	return s
}

func issueErrf(code IssueErrorCode, fix, format string, args ...any) *IssueError {
	return &IssueError{Code: code, Message: fmt.Sprintf(format, args...), Fix: fix}
}

func (e *IssueError) with(k string, v any) *IssueError {
	if e.Data == nil {
		e.Data = map[string]any{}
	}
	e.Data[k] = v
	return e
}

func asIssueError(err error) *IssueError {
	if err == nil {
		return nil
	}
	var te *IssueError
	if errors.As(err, &te) {
		return te
	}
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, signals.ErrNotFound) {
		return issueErrf(ErrCodeNotFound, "check the issue ID or reference with issue_search", "%v", err)
	}
	if errors.Is(err, store.ErrCycle) {
		return issueErrf(ErrCodeCycle, "remove the circular parent or blocked_by reference", "%v", err)
	}
	if errors.Is(err, store.ErrDuplicate) {
		return issueErrf(ErrCodeDuplicate, "use the existing issue or pick a different external_id", "%v", err)
	}
	if errors.Is(err, store.ErrInvalidWork) || errors.Is(err, signals.ErrInvalid) {
		return issueErrf(ErrCodeInvalid, "check the argument values against issue_schema", "%v", err)
	}
	return &IssueError{Code: ErrCodeInternal, Message: err.Error()}
}

// IssueErrorCode is a structured error code shared across issue_* and signal_* tools.
type IssueErrorCode string

const (
	ErrCodeNotFound           IssueErrorCode = "not_found"
	ErrCodeInvalid            IssueErrorCode = "invalid_argument"
	ErrCodeClaimLost          IssueErrorCode = "claim_lost"
	ErrCodeNotYourClaim       IssueErrorCode = "not_your_claim"
	ErrCodeResolutionRequired IssueErrorCode = "resolution_required"
	ErrCodeThrottled          IssueErrorCode = "progress_throttled"
	ErrCodeCycle              IssueErrorCode = "cycle"
	ErrCodeDuplicate          IssueErrorCode = "duplicate"
	ErrCodeNoCandidates       IssueErrorCode = "no_candidates"
	ErrCodeForbidden          IssueErrorCode = "forbidden"
	// ErrCodeUnavailable: a store the operation needs is not running.
	ErrCodeUnavailable IssueErrorCode = "unavailable"
	// ErrCodeInternal: an unexpected failure.
	ErrCodeInternal IssueErrorCode = "internal"
)

// IssueCaller identifies the agent or user invoking an issue-bus or signal tool.
type IssueCaller struct {
	Actor           string   // e.g. "agent/claude-code", "agent/syre", "user/bryan"
	SessionID       string   // MCP session ID or chat SID
	Client          string   // optional MCP client name/version
	ScopedIssueID   string   // when non-empty (managed fleet session), writes are restricted to this issue
	AllowedProjects []string // when non-empty, restricts access to these project IDs
	IsOperator      bool     // operator/orchestrator may break leases or manage any issue
}

func (c IssueCaller) normalized() IssueCaller {
	if strings.TrimSpace(c.Actor) == "" {
		c.Actor = anonymousIssueActor
	}
	return c
}

func (c IssueCaller) checkProject(projectID string) error {
	if len(c.AllowedProjects) == 0 || c.IsOperator {
		return nil
	}
	if !slices.Contains(c.AllowedProjects, projectID) {
		return issueErrf(ErrCodeForbidden, "use a project allowed by your token", "access to project %s is not permitted", projectID)
	}
	return nil
}

// onlyProject is the one project the caller may see ("" when it may see several), so
// a scan of every issue can read just that project's.
func (c IssueCaller) onlyProject() string {
	if c.IsOperator || len(c.AllowedProjects) != 1 {
		return ""
	}
	return c.AllowedProjects[0]
}

func (c IssueCaller) checkWriteScope(issueID string) error {
	if c.ScopedIssueID == "" || c.IsOperator {
		return nil
	}
	if issueID != c.ScopedIssueID {
		return issueErrf(ErrCodeForbidden, "this managed session can only modify its leased issue", "session is scoped to issue %s, cannot write %s", c.ScopedIssueID, issueID)
	}
	return nil
}

// anonymousIssueActor is the actor of an issue-bus caller that named no identity; every
// such caller shares it, so it proves nothing about who holds a claim.
const anonymousIssueActor = "agent/mcp"

// checkLeaseHolder refuses a caller that does not hold tk's lease from releasing it or
// moving its status: a fleet lease belongs to the managed session scoped to the issue,
// an external one to the session that claimed it (or the same named actor, reconnected).
// An operator may break any lease.
func (c IssueCaller) checkLeaseHolder(tk store.Issue) error {
	if tk.Lease == nil || c.IsOperator {
		return nil
	}
	switch tk.Lease.HolderType {
	case store.LeaseHolderFleet:
		if c.ScopedIssueID != tk.ID {
			return issueErrf(ErrCodeNotYourClaim, "only the fleet worker or an operator can release a fleet lease", "%s is leased by fleet worker %s", store.IssueRef(tk), tk.Lease.WorkerID)
		}
	case store.LeaseHolderExternal:
		sameSession := tk.Lease.SessionID != "" && tk.Lease.SessionID == c.SessionID
		// An anonymous actor proves nothing, unless the claim had no session either.
		sameActor := strings.EqualFold(tk.Lease.Actor, c.Actor) && (c.Actor != anonymousIssueActor || tk.Lease.SessionID == "")
		if !sameSession && !sameActor {
			return issueErrf(ErrCodeNotYourClaim, "only the claim holder can release this issue", "%s is claimed by %s", store.IssueRef(tk), tk.Lease.Actor)
		}
	}
	return nil
}

// PresenceSession tracks one active external or managed MCP agent session on the board.
type PresenceSession struct {
	Actor     string    `json:"actor"`
	SessionID string    `json:"session_id"`
	Client    string    `json:"client,omitempty"`
	IssueRef  string    `json:"issue_ref,omitempty"`
	LastTool  string    `json:"last_tool,omitempty"`
	LastSeen  time.Time `json:"last_seen"`
}

// IssuePresence keeps lightweight live presence for MCP agents interacting with the issue bus.
type IssuePresence struct {
	mu       sync.RWMutex
	sessions map[string]PresenceSession
	pruned   time.Time
	// renewed is when each session's external leases were last renewed.
	renewed map[string]time.Time
}

// leaseRenewEvery is the least time between renewals of a session's external leases
// on bus activity; far inside DefaultExternalIssueLeaseTTL.
const leaseRenewEvery = time.Minute

// renewDue reports whether sessionID's external leases are due a renewal at now, and
// if so records it as done.
func (p *IssuePresence) renewDue(sessionID string, now time.Time) bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if last, ok := p.renewed[sessionID]; ok && now.Sub(last) < leaseRenewEvery {
		return false
	}
	p.renewed[sessionID] = now
	return true
}

// presenceRetention is how long a quiet session stays in presence: longer than any
// Active window asked for.
const presenceRetention = time.Hour

func newIssuePresence() *IssuePresence {
	return &IssuePresence{sessions: map[string]PresenceSession{}, renewed: map[string]time.Time{}}
}

// Touch records activity for an MCP session.
func (p *IssuePresence) Touch(c IssueCaller, tool, issueRef string) {
	if p == nil || c.SessionID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.sessions[c.SessionID]
	cur.Actor = c.normalized().Actor
	cur.SessionID = c.SessionID
	if c.Client != "" {
		cur.Client = c.Client
	}
	if issueRef != "" {
		cur.IssueRef = issueRef
	}
	if tool != "" {
		cur.LastTool = tool
	}
	now := time.Now().UTC()
	cur.LastSeen = now
	p.sessions[c.SessionID] = cur
	if now.Sub(p.pruned) >= time.Minute {
		p.pruned = now
		for id, s := range p.sessions {
			if now.Sub(s.LastSeen) > presenceRetention {
				delete(p.sessions, id)
			}
		}
		for id, at := range p.renewed {
			if now.Sub(at) > presenceRetention {
				delete(p.renewed, id)
			}
		}
	}
}

// Active returns sessions seen within maxIdle, newest first.
func (p *IssuePresence) Active(maxIdle time.Duration) []PresenceSession {
	if p == nil {
		return nil
	}
	if maxIdle <= 0 {
		maxIdle = 30 * time.Minute
	}
	cutoff := time.Now().UTC().Add(-maxIdle)
	p.mu.RLock()
	out := make([]PresenceSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		if s.LastSeen.After(cutoff) {
			out = append(out, s)
		}
	}
	p.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// progressInterval is the least time between one actor's progress comments on an issue.
const progressInterval = 15 * time.Second

// --- Issue Bus DTOs ---

type IssueRefInfo struct {
	ID     string            `json:"id"`
	SID    string            `json:"sid"`
	Ref    string            `json:"ref"`
	Title  string            `json:"title"`
	Status store.IssueStatus `json:"status"`
	Kind   store.IssueKind   `json:"kind,omitempty"`
}

type UpstreamContext struct {
	Ref        string               `json:"ref"`
	Title      string               `json:"title"`
	Status     store.IssueStatus    `json:"status"`
	Resolution string               `json:"resolution,omitempty"`
	Decisions  []store.IssueComment `json:"decisions,omitempty"`
}

type IssueSummary struct {
	ID         string            `json:"id"`
	SID        string            `json:"sid"`
	Slug       string            `json:"slug"`
	ExternalID string            `json:"external_id,omitempty"`
	Ref        string            `json:"ref"`
	Project    string            `json:"project"`
	Kind       store.IssueKind   `json:"kind"`
	Priority   string            `json:"priority"`
	Status     store.IssueStatus `json:"status"`
	Title      string            `json:"title"`
	Assignee   string            `json:"assignee,omitempty"`
	Labels     []string          `json:"labels,omitempty"`
	Blocked    bool              `json:"blocked,omitzero"`
	Acceptance string            `json:"acceptance,omitempty"`
	Lease      *store.IssueLease `json:"lease,omitzero"`
}

type IssueDetail struct {
	IssueSummary
	Issue         store.Issue          `json:"issue"`
	Parent        *IssueRefInfo        `json:"parent,omitzero"`
	BlockedBy     []IssueRefInfo       `json:"blocked_by,omitempty"`
	Blocks        []IssueRefInfo       `json:"blocks,omitempty"`
	Children      []IssueRefInfo       `json:"children,omitempty"`
	Upstream      []UpstreamContext    `json:"upstream,omitempty"`
	OpenQuestions []store.IssueComment `json:"open_questions,omitempty"`
	Decisions     []store.IssueComment `json:"decisions,omitempty"`
	Recent        []store.IssueComment `json:"recent,omitempty"`
	AllComments   []store.IssueComment `json:"comments,omitempty"`
	TotalComments int                  `json:"total_comments"`
}

type IssueNextIn struct {
	Project string `json:"project,omitempty"`
	Query   string `json:"query,omitempty"`
	Within  string `json:"within,omitempty"`
	Claim   *bool  `json:"claim,omitempty"`
}

type IssueNextOut struct {
	Claimed bool         `json:"claimed"`
	Issue   *IssueDetail `json:"issue,omitzero"`
}

type IssueSearchIn struct {
	Query string   `json:"query,omitempty"`
	Sort  []string `json:"sort,omitempty"`
	Limit int      `json:"limit,omitempty"`
}

type IssueSearchOut struct {
	Issues []IssueSummary `json:"issues"`
	Total  int            `json:"total"`
}

type IssueGetIn struct {
	ID      string   `json:"id"`
	Include []string `json:"include,omitempty"`
}

type IssueTreeIn struct {
	ID         string `json:"id,omitempty"`
	Project    string `json:"project,omitempty"`
	Depth      int    `json:"depth,omitempty"`
	HideClosed bool   `json:"hide_closed,omitempty"`
}

type IssueTreeNode struct {
	Summary  IssueSummary       `json:"summary"`
	Rollup   *store.IssueRollup `json:"rollup,omitzero"`
	Children []IssueTreeNode    `json:"children,omitempty"`
}

type IssueTreeOut struct {
	Roots []IssueTreeNode `json:"roots"`
}

type IssueCreateItem struct {
	Project    string            `json:"project,omitempty"`
	Title      string            `json:"title"`
	Slug       string            `json:"slug,omitempty"`
	ExternalID string            `json:"external_id,omitempty"`
	Kind       store.IssueKind   `json:"kind,omitempty"`
	Priority   string            `json:"priority,omitempty"`
	Status     store.IssueStatus `json:"status,omitempty"`
	Assignee   string            `json:"assignee,omitempty"`
	Labels     []string          `json:"labels,omitempty"`
	Parent     string            `json:"parent,omitempty"`
	BlockedBy  []string          `json:"blocked_by,omitempty"`
	Acceptance []string          `json:"acceptance,omitempty"`
	Problem    string            `json:"problem,omitempty"`
	Approach   string            `json:"approach,omitempty"`
	Body       string            `json:"body,omitempty"`
}

type IssueUpdateListOps struct {
	Labels     []string `json:"labels,omitempty"`
	BlockedBy  []string `json:"blocked_by,omitempty"`
	Acceptance []string `json:"acceptance,omitempty"`
}

type IssueUpdateItem struct {
	ID     string              `json:"id"`
	Set    map[string]any      `json:"set,omitempty"`
	Add    *IssueUpdateListOps `json:"add,omitempty"`
	Remove *IssueUpdateListOps `json:"remove,omitempty"`
	Body   *string             `json:"body,omitempty"`
}

type IssueTransitionIn struct {
	ID      string            `json:"id"`
	Status  store.IssueStatus `json:"status"`
	Summary string            `json:"summary,omitempty"`
}

type IssueCommentIn struct {
	ID         string `json:"id"`
	Type       string `json:"type,omitempty"`
	Body       string `json:"body"`
	Supersedes string `json:"supersedes,omitempty"`
}

type IssueCheckItem struct {
	Index *int   `json:"index,omitempty"`
	Text  string `json:"text,omitempty"`
	Done  bool   `json:"done"`
}

type IssueCheckIn struct {
	ID    string           `json:"id"`
	Items []IssueCheckItem `json:"items"`
}

type IssueAskIn struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Context  string   `json:"context,omitempty"`
	WhyNow   string   `json:"why_now,omitempty"`
	Options  []string `json:"options,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Wait     time.Duration
}

type IssueAskOut struct {
	IssueRef   string `json:"issue_ref"`
	QuestionID string `json:"question_id"`
	SID        string `json:"sid"`
	Answered   bool   `json:"answered"`
	Answer     string `json:"answer,omitempty"`
}

type IssueInboxOut struct {
	Open     []store.Question `json:"open"`
	Answered []store.Question `json:"answered"`
}

type IssueSchemaProject struct {
	ID   string `json:"id"`
	SID  string `json:"sid"`
	Name string `json:"name"`
}

type IssueSchemaOut struct {
	Projects     []IssueSchemaProject `json:"projects"`
	Statuses     []store.IssueStatus  `json:"statuses"`
	Kinds        []store.IssueKind    `json:"kinds"`
	Priorities   []string             `json:"priorities"`
	CommentTypes []string             `json:"comment_types"`
	SignalKinds  []string             `json:"signal_kinds"`
	Presence     []PresenceSession    `json:"presence,omitempty"`
}

// --- Hub Issue Bus Methods ---

// SetSignalsStore replaces the Hub's ephemeral signals store (e.g. with a file-backed signals.db).
func (h *Hub) SetSignalsStore(st *signals.Store) {
	if st == nil {
		return
	}
	h.mu.Lock()
	old := h.signals
	h.signals = st
	h.mu.Unlock()
	if old != nil && old != st {
		_ = old.Close()
	}
}

// SignalsStore returns the Hub's ephemeral signals store.
func (h *Hub) SignalsStore() *signals.Store {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.signals
}

func (h *Hub) appendIssueEvent(ctx context.Context, issueID string, c IssueCaller, kind string, payload any) {
	raw := "{}"
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			raw = string(b)
		}
	}
	_, _ = h.store.AppendIssueEvent(ctx, store.IssueEvent{
		IssueID:     issueID,
		Actor:       c.normalized().Actor,
		SessionID:   c.SessionID,
		Kind:        kind,
		PayloadJSON: raw,
		CreatedAt:   time.Now().UTC(),
	})
}

func (h *Hub) resolveIssueRef(ctx context.Context, ref string) (store.Issue, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Issue{}, issueErrf(ErrCodeInvalid, "pass an issue ID or reference such as I7QK3M-auth-fix", "issue id is required")
	}
	tk, err := h.store.GetIssueByRef(ctx, ref)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Issue{}, issueErrf(ErrCodeNotFound, "use issue_search to find valid issue IDs", "issue %q not found", ref)
		}
		return store.Issue{}, err
	}
	return tk, nil
}

func (h *Hub) resolveProjectRef(ctx context.Context, ref string) (store.Project, error) {
	ref = strings.TrimSpace(ref)
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return store.Project{}, err
	}
	if ref == "" {
		// Prefer first non-default project if there is only one, else default project.
		var nonDef []store.Project
		var def store.Project
		for _, p := range projects {
			if p.IsDefault {
				def = p
			} else {
				nonDef = append(nonDef, p)
			}
		}
		if len(nonDef) == 1 {
			return nonDef[0], nil
		}
		if def.ID != "" {
			return def, nil
		}
		if len(projects) > 0 {
			return projects[0], nil
		}
		return store.Project{}, issueErrf(ErrCodeNotFound, "create a project first", "no projects exist")
	}
	for _, p := range projects {
		if p.ID == ref || strings.EqualFold(p.SID, ref) || strings.EqualFold(p.Name, ref) {
			return p, nil
		}
	}
	return store.Project{}, issueErrf(ErrCodeNotFound, "call issue_schema to list valid projects", "project %q not found", ref)
}

func (h *Hub) projectNameMap(ctx context.Context) map[string]store.Project {
	projs, _ := h.store.ListProjects(ctx)
	m := make(map[string]store.Project, len(projs))
	for _, p := range projs {
		m[p.ID] = p
	}
	return m
}

func isClosedStatus(s store.IssueStatus) bool {
	return s == store.IssueStatusDone || s == store.IssueStatusCanceled || s == store.IssueStatusFailed
}

// isIssueBlocked reports whether one of tk's blocked_by edges (edges, all tk's) names
// an unsatisfied blocker in byID.
func isIssueBlocked(tk store.Issue, edges []store.IssueEdge, byID map[string]store.Issue, proj map[string]store.Project) bool {
	optChain := false
	if p, ok := proj[tk.ProjectID]; ok && p.Autonomy.OptimisticChaining != nil && *p.Autonomy.OptimisticChaining {
		optChain = true
	}
	for _, e := range edges {
		blk, ok := byID[e.BlockedByID]
		if !ok {
			continue
		}
		if blockerSatisfied(blk, optChain) {
			continue
		}
		return true
	}
	return false
}

// blockerSatisfied reports whether blk no longer blocks the issues it blocks: it is
// done, or it is in review under optimistic_chaining and its latest run did not change
// .syre/. A run that changed .syre/ waits for a person's Approve whatever the autonomy
// policy says, so nothing is built on it before then (docs/design/factory.md).
func blockerSatisfied(blk store.Issue, optimistic bool) bool {
	return blk.Status == store.IssueStatusDone ||
		(optimistic && blk.Status == store.IssueStatusReview && !blk.SyreChanged)
}

func acceptanceProgress(items []store.AcceptanceItem) string {
	if len(items) == 0 {
		return ""
	}
	done := 0
	for _, it := range items {
		if it.Done {
			done++
		}
	}
	return fmt.Sprintf("%d/%d", done, len(items))
}

func summarizeIssue(tk store.Issue, projName string, blocked bool) IssueSummary {
	return IssueSummary{
		ID:         tk.ID,
		SID:        tk.SID,
		Slug:       tk.Slug,
		ExternalID: tk.ExternalID,
		Ref:        store.IssueRef(tk),
		Project:    projName,
		Kind:       tk.Kind,
		Priority:   tk.Priority,
		Status:     tk.Status,
		Title:      tk.Title,
		Assignee:   tk.Assignee,
		Labels:     tk.Labels,
		Blocked:    blocked,
		Acceptance: acceptanceProgress(tk.Acceptance),
		Lease:      tk.Lease,
	}
}

func (h *Hub) buildIssueDetail(ctx context.Context, tk store.Issue, include []string) (*IssueDetail, error) {
	projs := h.projectNameMap(ctx)
	projName := tk.ProjectID
	if p, ok := projs[tk.ProjectID]; ok {
		projName = p.Name
	}

	edges, _ := h.store.ListIssueEdges(ctx, tk.ID)
	blockingEdges, _ := h.store.ListIssueBlocking(ctx, tk.ID)
	children, _ := h.store.ListIssues(ctx, store.IssueFilter{ParentID: tk.ID})

	byID := map[string]store.Issue{tk.ID: tk}
	var blockedByRefs []IssueRefInfo
	var upstream []UpstreamContext
	for _, e := range edges {
		blk, err := h.store.GetIssue(ctx, e.BlockedByID)
		if err != nil {
			continue
		}
		byID[blk.ID] = blk
		blockedByRefs = append(blockedByRefs, IssueRefInfo{
			ID: blk.ID, SID: blk.SID, Ref: store.IssueRef(blk), Title: blk.Title, Status: blk.Status, Kind: blk.Kind,
		})
		// Automatic upstream context propagation: surface resolution + pinned decisions from done/review blockers.
		if blk.Status == store.IssueStatusDone || blk.Status == store.IssueStatusReview {
			uc := UpstreamContext{
				Ref:    store.IssueRef(blk),
				Title:  blk.Title,
				Status: blk.Status,
			}
			blkComments, _ := h.store.ListIssueComments(ctx, blk.ID)
			_, decisions, resolution := partitionComments(blkComments)
			uc.Resolution = resolution
			uc.Decisions = decisions
			if uc.Resolution != "" || len(uc.Decisions) > 0 {
				upstream = append(upstream, uc)
			}
		}
	}

	var blocksRefs []IssueRefInfo
	for _, e := range blockingEdges {
		dep, err := h.store.GetIssue(ctx, e.IssueID)
		if err != nil {
			continue
		}
		blocksRefs = append(blocksRefs, IssueRefInfo{
			ID: dep.ID, SID: dep.SID, Ref: store.IssueRef(dep), Title: dep.Title, Status: dep.Status, Kind: dep.Kind,
		})
	}

	var parentRef *IssueRefInfo
	if tk.ParentID != "" {
		if p, err := h.store.GetIssue(ctx, tk.ParentID); err == nil {
			parentRef = &IssueRefInfo{
				ID: p.ID, SID: p.SID, Ref: store.IssueRef(p), Title: p.Title, Status: p.Status, Kind: p.Kind,
			}
		}
	}

	var childRefs []IssueRefInfo
	for _, ch := range children {
		childRefs = append(childRefs, IssueRefInfo{
			ID: ch.ID, SID: ch.SID, Ref: store.IssueRef(ch), Title: ch.Title, Status: ch.Status, Kind: ch.Kind,
		})
	}

	comments, _ := h.store.ListIssueComments(ctx, tk.ID)
	openQ, decisions, _ := partitionComments(comments)

	// Recent non-decision comments (last 5).
	var recent []store.IssueComment
	for _, cm := range comments {
		if cm.Kind == store.CommentKindDecision {
			continue
		}
		recent = append(recent, cm)
	}
	if len(recent) > 5 {
		recent = recent[len(recent)-5:]
	}

	blocked := isIssueBlocked(tk, edges, byID, projs)
	d := &IssueDetail{
		IssueSummary:  summarizeIssue(tk, projName, blocked),
		Issue:         tk,
		Parent:        parentRef,
		BlockedBy:     blockedByRefs,
		Blocks:        blocksRefs,
		Children:      childRefs,
		Upstream:      upstream,
		OpenQuestions: openQ,
		Decisions:     decisions,
		Recent:        recent,
		TotalComments: len(comments),
	}
	if slices.Contains(include, "comments") {
		d.AllComments = comments
	}
	return d, nil
}

// partitionComments extracts active open questions, non-superseded pinned decisions,
// and the latest resolution body from an issue's comment stream.
func partitionComments(comments []store.IssueComment) (openQ []store.IssueComment, decisions []store.IssueComment, resolution string) {
	superseded := map[string]bool{}
	for _, c := range comments {
		if c.Supersedes != "" {
			superseded[c.Supersedes] = true
		}
	}
	for _, c := range comments {
		if superseded[c.ID] {
			continue
		}
		switch c.Kind {
		case store.CommentKindDecision:
			decisions = append(decisions, c)
		case store.CommentKindQuestion:
			openQ = append(openQ, c)
		case store.CommentKindResolution:
			resolution = c.Body
		}
	}
	return openQ, decisions, resolution
}

// IssueGet returns full details, relations, upstream blocker context, and a comment digest.
func (h *Hub) IssueGet(ctx context.Context, c IssueCaller, in IssueGetIn) (*IssueDetail, error) {
	tk, err := h.resolveIssueRef(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return nil, err
	}
	return h.buildIssueDetail(ctx, tk, in.Include)
}

// IssueNext finds the highest-priority ready, unblocked, unleased non-container issue
// matching the filters and atomically claims it (unless Claim is explicitly false).
func (h *Hub) IssueNext(ctx context.Context, c IssueCaller, in IssueNextIn) (*IssueNextOut, error) {
	c = c.normalized()
	shouldClaim := in.Claim == nil || *in.Claim
	if shouldClaim && c.ScopedIssueID != "" && !c.IsOperator {
		return nil, issueErrf(ErrCodeForbidden, "this managed session already holds its leased issue; use issue_get instead", "managed sessions cannot claim additional issues")
	}

	var projFilter string
	if strings.TrimSpace(in.Project) != "" {
		p, err := h.resolveProjectRef(ctx, in.Project)
		if err != nil {
			return nil, err
		}
		if err := c.checkProject(p.ID); err != nil {
			return nil, err
		}
		projFilter = p.ID
	}

	var withinID string
	if strings.TrimSpace(in.Within) != "" {
		anc, err := h.resolveIssueRef(ctx, in.Within)
		if err != nil {
			return nil, err
		}
		if err := c.checkProject(anc.ProjectID); err != nil {
			return nil, err
		}
		withinID = anc.ID
	}

	projFilter = cmp.Or(projFilter, c.onlyProject())
	all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projFilter})
	if err != nil {
		return nil, err
	}
	projs := h.projectNameMap(ctx)
	byID := make(map[string]store.Issue, len(all))
	for _, tk := range all {
		byID[tk.ID] = tk
	}
	allEdges := h.loadEdgesByIssue(ctx, projFilter)

	descendants := map[string]bool{}
	if withinID != "" {
		descendants = collectDescendants(withinID, all)
	}

	parsed := parseIssueQuery(in.Query)

	var candidates []store.Issue
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		if store.IsContainerKind(tk.Kind) {
			continue
		}
		if tk.Status != store.IssueStatusReady || tk.Lease != nil {
			continue
		}
		if withinID != "" && !descendants[tk.ID] {
			continue
		}
		if isIssueBlocked(tk, allEdges[tk.ID], byID, projs) {
			continue
		}
		if !matchesIssueQuery(tk, parsed, false, byID, projs) {
			continue
		}
		candidates = append(candidates, tk)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		return candidates[i].CreatedAt.Before(candidates[j].CreatedAt)
	})

	if len(candidates) == 0 {
		return nil, issueErrf(ErrCodeNoCandidates, "try broadening filters, checking issue_search is:blocked, or filing new work with issue_create", "no ready, unblocked, unclaimed issues match")
	}

	if !shouldClaim {
		det, err := h.buildIssueDetail(ctx, candidates[0], nil)
		if err != nil {
			return nil, err
		}
		return &IssueNextOut{Claimed: false, Issue: det}, nil
	}

	for _, cand := range candidates {
		claimed, ok, err := h.store.ClaimIssueExternal(ctx, cand.ID, c.Actor, c.SessionID, false, time.Now().UTC(), store.DefaultExternalIssueLeaseTTL)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		h.appendIssueEvent(ctx, claimed.ID, c, store.IssueEventClaimed, map[string]any{
			"holder_type": store.LeaseHolderExternal,
			"actor":       c.Actor,
			"session_id":  c.SessionID,
		})
		h.broadcastFleetUpdate(protocol.FleetKindIssue, claimed)
		det, err := h.buildIssueDetail(ctx, claimed, nil)
		if err != nil {
			return nil, err
		}
		return &IssueNextOut{Claimed: true, Issue: det}, nil
	}

	return nil, issueErrf(ErrCodeClaimLost, "call issue_next again to claim another ready issue", "all matching candidates were claimed concurrently")
}

// IssueSearch queries issues with the shared ka-style filter language.
func (h *Hub) IssueSearch(ctx context.Context, c IssueCaller, in IssueSearchIn) (*IssueSearchOut, error) {
	only := c.onlyProject()
	all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: only})
	if err != nil {
		return nil, err
	}
	projs := h.projectNameMap(ctx)
	byID := make(map[string]store.Issue, len(all))
	for _, tk := range all {
		byID[tk.ID] = tk
	}
	allEdges := h.loadEdgesByIssue(ctx, only)
	parsed := parseIssueQuery(in.Query)

	// Default to open issues unless the query explicitly names status: or is:closed/all.
	includeClosed := parsed.explicitStatus || parsed.wantClosed

	type hit struct {
		tk      store.Issue
		summary IssueSummary
	}
	var hits []hit
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		if !includeClosed && isClosedStatus(tk.Status) {
			continue
		}
		blocked := isIssueBlocked(tk, allEdges[tk.ID], byID, projs)
		if !matchesIssueQuery(tk, parsed, blocked, byID, projs) {
			continue
		}
		projName := tk.ProjectID
		if p, ok := projs[tk.ProjectID]; ok {
			projName = p.Name
		}
		hits = append(hits, hit{tk: tk, summary: summarizeIssue(tk, projName, blocked)})
	}

	sortKeys := in.Sort
	if len(sortKeys) == 0 {
		sortKeys = []string{"priority", "-updated"}
	}
	sort.Slice(hits, func(i, j int) bool {
		for _, k := range sortKeys {
			desc := strings.HasPrefix(k, "-")
			field := strings.TrimPrefix(k, "-")
			cmp := compareIssues(hits[i].tk, hits[j].tk, field)
			if cmp != 0 {
				if desc {
					return cmp > 0
				}
				return cmp < 0
			}
		}
		return hits[i].tk.SID < hits[j].tk.SID
	})

	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	total := len(hits)
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]IssueSummary, len(hits))
	for i, h := range hits {
		out[i] = h.summary
	}
	return &IssueSearchOut{Issues: out, Total: total}, nil
}

// IssueTree builds an initiative/epic hierarchy tree with computed progress rollups.
func (h *Hub) IssueTree(ctx context.Context, c IssueCaller, in IssueTreeIn) (*IssueTreeOut, error) {
	projs := h.projectNameMap(ctx)
	var projID string
	var rootID string

	if strings.TrimSpace(in.ID) != "" {
		root, err := h.resolveIssueRef(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		if err := c.checkProject(root.ProjectID); err != nil {
			return nil, err
		}
		rootID = root.ID
		projID = root.ProjectID
	} else if strings.TrimSpace(in.Project) != "" {
		p, err := h.resolveProjectRef(ctx, in.Project)
		if err != nil {
			return nil, err
		}
		if err := c.checkProject(p.ID); err != nil {
			return nil, err
		}
		projID = p.ID
	}

	all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projID})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Issue, len(all))
	childrenByParent := make(map[string][]store.Issue)
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		byID[tk.ID] = tk
		childrenByParent[tk.ParentID] = append(childrenByParent[tk.ParentID], tk)
	}
	allEdges := h.loadEdgesByIssue(ctx, projID)

	var build func(tk store.Issue, depth int) IssueTreeNode
	build = func(tk store.Issue, depth int) IssueTreeNode {
		projName := tk.ProjectID
		if p, ok := projs[tk.ProjectID]; ok {
			projName = p.Name
		}
		blocked := isIssueBlocked(tk, allEdges[tk.ID], byID, projs)
		node := IssueTreeNode{Summary: summarizeIssue(tk, projName, blocked)}
		if store.IsContainerKind(tk.Kind) {
			if r, err := h.store.GetIssueRollup(ctx, tk.ID); err == nil {
				node.Rollup = &r
			}
		}
		if in.Depth > 0 && depth >= in.Depth {
			return node
		}
		kids := childrenByParent[tk.ID]
		sort.Slice(kids, func(i, j int) bool {
			if kids[i].Priority != kids[j].Priority {
				return kids[i].Priority < kids[j].Priority
			}
			return kids[i].CreatedAt.Before(kids[j].CreatedAt)
		})
		for _, ch := range kids {
			if in.HideClosed && isClosedStatus(ch.Status) {
				continue
			}
			node.Children = append(node.Children, build(ch, depth+1))
		}
		return node
	}

	var roots []IssueTreeNode
	if rootID != "" {
		roots = append(roots, build(byID[rootID], 0))
	} else {
		top := childrenByParent[""]
		sort.Slice(top, func(i, j int) bool { return top[i].CreatedAt.Before(top[j].CreatedAt) })
		for _, tk := range top {
			if !store.IsContainerKind(tk.Kind) {
				continue
			}
			if in.HideClosed && isClosedStatus(tk.Status) {
				continue
			}
			roots = append(roots, build(tk, 0))
		}
	}
	return &IssueTreeOut{Roots: roots}, nil
}

// IssueCreate batch-creates issues and records audit events.
func (h *Hub) IssueCreate(ctx context.Context, c IssueCaller, items []IssueCreateItem) ([]store.Issue, error) {
	c = c.normalized()
	if len(items) == 0 {
		return nil, issueErrf(ErrCodeInvalid, "pass at least one issue in issues[]", "issues list is empty")
	}
	var created []store.Issue
	for _, it := range items {
		proj, err := h.resolveProjectRef(ctx, it.Project)
		if err != nil {
			return created, err
		}
		if err := c.checkProject(proj.ID); err != nil {
			return created, err
		}
		var parentID string
		if strings.TrimSpace(it.Parent) != "" {
			par, err := h.resolveIssueRefIn(ctx, c, it.Parent)
			if err != nil {
				return created, err
			}
			parentID = par.ID
		}
		blockers, err := h.resolveIssueRefsIn(ctx, c, it.BlockedBy)
		if err != nil {
			return created, err
		}
		body := strings.TrimSpace(it.Body)
		if body == "" && (strings.TrimSpace(it.Problem) != "" || strings.TrimSpace(it.Approach) != "") {
			var b strings.Builder
			if p := strings.TrimSpace(it.Problem); p != "" {
				b.WriteString("## Problem\n\n" + p)
			}
			if a := strings.TrimSpace(it.Approach); a != "" {
				if b.Len() > 0 {
					b.WriteString("\n\n")
				}
				b.WriteString("## Approach\n\n" + a)
			}
			body = b.String()
		}
		acc := make([]store.AcceptanceItem, 0, len(it.Acceptance))
		for _, text := range it.Acceptance {
			if t := strings.TrimSpace(text); t != "" {
				acc = append(acc, store.AcceptanceItem{Text: t})
			}
		}
		status := it.Status
		if status == "" {
			status = store.IssueStatusReady
		}
		tk, err := h.store.CreateIssue(ctx, store.Issue{
			ProjectID:  proj.ID,
			ParentID:   parentID,
			Kind:       it.Kind,
			Title:      it.Title,
			Slug:       it.Slug,
			ExternalID: it.ExternalID,
			Body:       body,
			Acceptance: acc,
			Labels:     it.Labels,
			Priority:   it.Priority,
			Status:     status,
			Assignee:   it.Assignee,
		})
		if err != nil {
			return created, asIssueError(err)
		}
		for _, blk := range blockers {
			if err := h.store.AddIssueEdge(ctx, tk.ID, blk); err != nil {
				return created, asIssueError(err)
			}
		}
		h.appendIssueEvent(ctx, tk.ID, c, store.IssueEventCreated, map[string]any{
			"title": tk.Title, "kind": tk.Kind, "status": tk.Status, "priority": tk.Priority,
		})
		h.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
		created = append(created, tk)
	}
	return created, nil
}

// IssueUpdate batch-patches issue fields, list ops, and body. Each item is validated
// and its references resolved before anything is written; its fields are then written
// over the issue's current row (never over a snapshot a claim may have overtaken), and
// its blocked_by edges after that.
func (h *Hub) IssueUpdate(ctx context.Context, c IssueCaller, updates []IssueUpdateItem) ([]store.Issue, error) {
	c = c.normalized()
	if len(updates) == 0 {
		return nil, issueErrf(ErrCodeInvalid, "pass at least one update in updates[]", "updates list is empty")
	}
	var results []store.Issue
	for _, u := range updates {
		tk, err := h.resolveIssueRef(ctx, u.ID)
		if err != nil {
			return results, err
		}
		if err := c.checkProject(tk.ProjectID); err != nil {
			return results, err
		}
		if err := c.checkWriteScope(tk.ID); err != nil {
			return results, err
		}
		set, err := h.resolveIssueSet(ctx, c, u.Set)
		if err != nil {
			return results, err
		}
		var addBlockers, removeBlockers []string
		if u.Add != nil {
			if addBlockers, err = h.resolveIssueRefsIn(ctx, c, u.Add.BlockedBy); err != nil {
				return results, err
			}
		}
		if u.Remove != nil {
			if removeBlockers, err = h.resolveIssueRefsIn(ctx, c, u.Remove.BlockedBy); err != nil {
				return results, err
			}
		}
		updated, _, err := store.MutateIssue(ctx, h.store, tk.ID, func(cur *store.Issue) (bool, error) {
			set.apply(cur)
			applyIssueListOps(cur, u)
			return true, nil
		})
		if err != nil {
			return results, asIssueError(err)
		}
		for _, blk := range addBlockers {
			if err := h.store.AddIssueEdge(ctx, updated.ID, blk); err != nil {
				return results, asIssueError(err)
			}
		}
		for _, blk := range removeBlockers {
			_ = h.store.RemoveIssueEdge(ctx, updated.ID, blk)
		}
		h.appendIssueEvent(ctx, updated.ID, c, store.IssueEventUpdated, map[string]any{"fields": u.Set})
		h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
		results = append(results, updated)
	}
	return results, nil
}

// issueSet is an issue_update item's validated set{} fields; a nil field is left alone.
type issueSet struct {
	title, slug, externalID, priority, assignee, parentID *string
	kind                                                  *store.IssueKind
}

func (s issueSet) apply(t *store.Issue) {
	setIf := func(dst *string, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	setIf(&t.Title, s.title)
	setIf(&t.Slug, s.slug)
	setIf(&t.ExternalID, s.externalID)
	setIf(&t.Priority, s.priority)
	if s.kind != nil {
		t.Kind = *s.kind
	}
	setIf(&t.Assignee, s.assignee)
	setIf(&t.ParentID, s.parentID)
}

// resolveIssueSet validates an issue_update item's set{} and resolves its parent ref.
func (h *Hub) resolveIssueSet(ctx context.Context, c IssueCaller, fields map[string]any) (issueSet, error) {
	var s issueSet
	for k, v := range fields {
		strVal := ""
		if v != nil {
			strVal = fmt.Sprint(v)
		}
		switch strings.ToLower(k) {
		case "title":
			s.title = &strVal
		case "slug":
			if strings.TrimSpace(strVal) == "" {
				return s, issueErrf(ErrCodeInvalid, "provide a non-empty slug (1-4 lowercase words, max 24 chars)", "slug is required and cannot be empty")
			}
			s.slug = &strVal
		case "external_id":
			ext := strings.TrimSpace(strVal)
			s.externalID = &ext
		case "priority":
			s.priority = &strVal
		case "kind":
			kind := store.IssueKind(strVal)
			s.kind = &kind
		case "assignee":
			s.assignee = &strVal
		case "parent":
			parentID := ""
			if strVal != "" {
				par, err := h.resolveIssueRefIn(ctx, c, strVal)
				if err != nil {
					return s, err
				}
				parentID = par.ID
			}
			s.parentID = &parentID
		case "status":
			return s, issueErrf(ErrCodeInvalid, "use issue_transition to change status", "status cannot be changed with issue_update")
		default:
			return s, issueErrf(ErrCodeInvalid, "supported fields: title, slug, external_id, priority, kind, assignee, parent", "unknown field %q", k)
		}
	}
	return s, nil
}

// applyIssueListOps applies an issue_update item's body and label/acceptance list ops.
func applyIssueListOps(t *store.Issue, u IssueUpdateItem) {
	if u.Body != nil {
		t.Body = *u.Body
	}
	if u.Add != nil {
		for _, l := range u.Add.Labels {
			l = strings.TrimSpace(l)
			if l != "" && !slices.Contains(t.Labels, l) {
				t.Labels = append(t.Labels, l)
			}
		}
		for _, a := range u.Add.Acceptance {
			if txt := strings.TrimSpace(a); txt != "" {
				t.Acceptance = append(t.Acceptance, store.AcceptanceItem{Text: txt})
			}
		}
	}
	if u.Remove != nil {
		if len(u.Remove.Labels) > 0 {
			t.Labels = slices.DeleteFunc(t.Labels, func(l string) bool { return slices.Contains(u.Remove.Labels, l) })
		}
		if len(u.Remove.Acceptance) > 0 {
			t.Acceptance = slices.DeleteFunc(t.Acceptance, func(a store.AcceptanceItem) bool { return slices.Contains(u.Remove.Acceptance, a.Text) })
		}
	}
}

// resolveIssueRefIn resolves ref to an issue in a project c may access.
func (h *Hub) resolveIssueRefIn(ctx context.Context, c IssueCaller, ref string) (store.Issue, error) {
	tk, err := h.resolveIssueRef(ctx, ref)
	if err != nil {
		return store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, err
	}
	return tk, nil
}

// resolveIssueRefsIn resolves refs to the ids of issues in projects c may access.
func (h *Hub) resolveIssueRefsIn(ctx context.Context, c IssueCaller, refs []string) ([]string, error) {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		tk, err := h.resolveIssueRefIn(ctx, c, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, tk.ID)
	}
	return out, nil
}

// IssueClaim atomically claims a specific issue for an external agent.
func (h *Hub) IssueClaim(ctx context.Context, c IssueCaller, id string) (store.Issue, error) {
	c = c.normalized()
	if c.ScopedIssueID != "" && !c.IsOperator {
		return store.Issue{}, issueErrf(ErrCodeForbidden, "managed sessions already hold their leased issue", "managed sessions cannot claim another issue")
	}
	tk, err := h.resolveIssueRef(ctx, id)
	if err != nil {
		return store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, err
	}
	if store.IsContainerKind(tk.Kind) {
		return store.Issue{}, issueErrf(ErrCodeInvalid, "claim a child issue instead, or call issue_next within="+store.IssueRef(tk), "cannot claim container %s (%s)", store.IssueRef(tk), tk.Kind)
	}
	claimed, ok, err := h.store.ClaimIssueExternal(ctx, tk.ID, c.Actor, c.SessionID, true, time.Now().UTC(), store.DefaultExternalIssueLeaseTTL)
	if err != nil {
		return store.Issue{}, asIssueError(err)
	}
	if !ok {
		cur, _ := h.store.GetIssue(ctx, tk.ID)
		if cur.Lease != nil {
			holder := cur.Lease.Actor
			if holder == "" {
				holder = cur.Lease.WorkerID
			}
			return store.Issue{}, issueErrf(ErrCodeClaimLost, "pick another issue with issue_next", "%s is already claimed by %s", store.IssueRef(cur), holder).with("holder", holder)
		}
		return store.Issue{}, issueErrf(ErrCodeClaimLost, "ensure issue is ready/backlog and all blocked_by dependencies are done", "%s cannot be claimed in status %s", store.IssueRef(cur), cur.Status)
	}
	h.appendIssueEvent(ctx, claimed.ID, c, store.IssueEventClaimed, map[string]any{
		"holder_type": store.LeaseHolderExternal,
		"actor":       c.Actor,
		"session_id":  c.SessionID,
	})
	h.broadcastFleetUpdate(protocol.FleetKindIssue, claimed)
	return claimed, nil
}

// IssueRelease releases a held lease and returns the issue to nextStatus (default ready).
func (h *Hub) IssueRelease(ctx context.Context, c IssueCaller, id string, nextStatus store.IssueStatus) (store.Issue, error) {
	c = c.normalized()
	tk, err := h.resolveIssueRef(ctx, id)
	if err != nil {
		return store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Issue{}, err
	}
	if err := c.checkLeaseHolder(tk); err != nil {
		return store.Issue{}, err
	}
	if nextStatus == "" {
		nextStatus = store.IssueStatusReady
	}
	released, _, err := h.store.ReleaseIssue(ctx, tk.ID, nextStatus)
	if err != nil {
		return store.Issue{}, asIssueError(err)
	}
	h.appendIssueEvent(ctx, released.ID, c, store.IssueEventReleased, map[string]any{"status": released.Status})
	h.broadcastFleetUpdate(protocol.FleetKindIssue, released)
	return released, nil
}

// IssueTransition changes an issue's status (setIssueStatus). Only the lease's holder or
// an operator may move a leased issue. Closing (done/canceled) requires a summary, recorded
// as a resolution comment once the status has changed.
func (h *Hub) IssueTransition(ctx context.Context, c IssueCaller, in IssueTransitionIn) (store.Issue, error) {
	c = c.normalized()
	tk, err := h.resolveIssueRef(ctx, in.ID)
	if err != nil {
		return store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Issue{}, err
	}
	if err := c.checkLeaseHolder(tk); err != nil {
		return store.Issue{}, err
	}
	nextStatus := in.Status
	if !store.ValidIssueStatus(nextStatus) {
		return store.Issue{}, issueErrf(ErrCodeInvalid, "valid statuses: "+joinEnum(store.IssueStatuses), "unknown status %q", in.Status)
	}
	closing := nextStatus == store.IssueStatusDone || nextStatus == store.IssueStatusCanceled
	summary := strings.TrimSpace(in.Summary)
	if closing && summary == "" {
		return store.Issue{}, issueErrf(ErrCodeResolutionRequired, "pass summary describing what changed or why it was canceled", "closing %s to %s requires a summary", store.IssueRef(tk), nextStatus)
	}

	// The issue's own run moving it keeps going: it is the one answering.
	byRun := c.ScopedIssueID == tk.ID && tk.Lease != nil && tk.Lease.HolderType == store.LeaseHolderFleet
	updated, err := h.setIssueStatus(ctx, tk.ID, nextStatus, byRun)
	if err != nil {
		return store.Issue{}, asIssueError(err)
	}
	if summary != "" {
		kind := store.CommentKindNote
		if closing {
			kind = store.CommentKindResolution
		}
		if _, err := h.store.CreateIssueComment(ctx, store.IssueComment{
			IssueID:   tk.ID,
			Kind:      kind,
			Author:    c.Actor,
			SessionID: c.SessionID,
			Body:      summary,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			return updated, asIssueError(err)
		}
	}
	h.appendIssueEvent(ctx, updated.ID, c, store.IssueEventTransitioned, map[string]any{
		"from": tk.Status, "to": updated.Status, "summary": summary,
	})
	return updated, nil
}

// IssueComment posts a typed comment (note, progress, decision, question, answer, resolution).
func (h *Hub) IssueComment(ctx context.Context, c IssueCaller, in IssueCommentIn) (store.IssueComment, store.Issue, error) {
	c = c.normalized()
	tk, err := h.resolveIssueRef(ctx, in.ID)
	if err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Type))
	if kind == "" {
		kind = store.CommentKindNote
	}
	if !store.ValidCommentKind(kind) {
		return store.IssueComment{}, store.Issue{}, issueErrf(ErrCodeInvalid, "valid types: "+strings.Join(store.IssueCommentKinds, ", "), "unknown comment type %q", kind)
	}
	if kind == store.CommentKindProgress {
		key := tk.ID + ":" + c.Actor
		now := time.Now().UTC()
		h.progressMu.Lock()
		if h.progressThrottle == nil {
			h.progressThrottle = map[string]time.Time{}
		}
		// Only the last progressInterval matters: forget older entries.
		for k, at := range h.progressThrottle {
			if now.Sub(at) >= progressInterval {
				delete(h.progressThrottle, k)
			}
		}
		last := h.progressThrottle[key]
		if !last.IsZero() && now.Sub(last) < progressInterval {
			h.progressMu.Unlock()
			return store.IssueComment{}, store.Issue{}, issueErrf(ErrCodeThrottled, "fold small progress steps together or use signal_send for live coordination", "progress comments on %s are throttled (wait a few seconds)", store.IssueRef(tk))
		}
		h.progressThrottle[key] = now
		h.progressMu.Unlock()
	}

	created, err := h.store.CreateIssueComment(ctx, store.IssueComment{
		IssueID:    tk.ID,
		Kind:       kind,
		Author:     c.Actor,
		SessionID:  c.SessionID,
		Supersedes: strings.TrimSpace(in.Supersedes),
		Body:       in.Body,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		return store.IssueComment{}, store.Issue{}, asIssueError(err)
	}
	h.appendIssueEvent(ctx, tk.ID, c, store.IssueEventCommented, map[string]any{
		"comment_id": created.ID, "kind": created.Kind, "supersedes": created.Supersedes,
	})
	h.questions.IssueCommented(ctx, tk.ID)
	return created, tk, nil
}

// IssueCheck batch-marks acceptance items done or not done.
func (h *Hub) IssueCheck(ctx context.Context, c IssueCaller, in IssueCheckIn) (store.Issue, string, error) {
	c = c.normalized()
	tk, err := h.resolveIssueRef(ctx, in.ID)
	if err != nil {
		return store.Issue{}, "", err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, "", err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Issue{}, "", err
	}
	if len(in.Items) == 0 {
		return store.Issue{}, "", issueErrf(ErrCodeInvalid, "pass at least one item in items[]", "items is required")
	}
	updated, _, err := store.MutateIssue(ctx, h.store, tk.ID, func(cur *store.Issue) (bool, error) {
		for _, it := range in.Items {
			idx, err := matchAcceptanceIndex(cur.Acceptance, it.Index, it.Text)
			if err != nil {
				return false, issueErrf(ErrCodeInvalid, "check acceptance indices with issue_get", "%v", err)
			}
			cur.Acceptance[idx].Done = it.Done
		}
		return true, nil
	})
	if err != nil {
		return store.Issue{}, "", asIssueError(err)
	}
	prog := acceptanceProgress(updated.Acceptance)
	h.appendIssueEvent(ctx, updated.ID, c, store.IssueEventChecked, map[string]any{"progress": prog})
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	return updated, prog, nil
}

// askPollFirst and askPollMax bound how often a waiting IssueAsk reads its question.
const (
	askPollFirst = 500 * time.Millisecond
	askPollMax   = 5 * time.Second
)

// IssueAsk files a question on the issue and routes it into Syre's unified Needs-You
// question queue (desktop + phone), optionally waiting up to in.Wait for an answer.
func (h *Hub) IssueAsk(ctx context.Context, c IssueCaller, in IssueAskIn) (*IssueAskOut, error) {
	c = c.normalized()
	tk, err := h.resolveIssueRef(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return nil, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return nil, err
	}
	qText := strings.TrimSpace(in.Question)
	if qText == "" {
		return nil, issueErrf(ErrCodeInvalid, "provide the question text", "question is required")
	}
	opts := make([]store.QuestionOption, 0, len(in.Options))
	for i, lbl := range in.Options {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" {
			continue
		}
		opts = append(opts, store.QuestionOption{ID: fmt.Sprintf("opt-%d", i+1), Label: lbl})
	}
	qKind := store.QuestionKindQuestion
	if strings.EqualFold(strings.TrimSpace(in.Kind), "approval") || strings.EqualFold(strings.TrimSpace(in.Kind), "permission") {
		qKind = store.QuestionKindPermission
	}
	ctxText := strings.TrimSpace(in.Context)
	if ctxText == "" {
		ctxText = fmt.Sprintf("Issue %s (%s) — asked by %s", store.IssueRef(tk), tk.Title, c.Actor)
	}

	created, err := h.store.CreateQuestion(ctx, store.Question{
		ChatID:    "issue:" + tk.ID,
		Agent:     c.Actor,
		Kind:      qKind,
		Source:    store.QuestionSourceAskUser,
		Status:    store.QuestionOpen,
		Prompt:    qText,
		Context:   ctxText,
		WhyNow:    strings.TrimSpace(in.WhyNow),
		Options:   opts,
		AllowText: true,
		Refs: []store.QuestionRef{{
			Kind:     "issue",
			Ref:      store.IssueRef(tk),
			Title:    tk.Title,
			Status:   string(tk.Status),
			Resolved: true,
		}},
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		return nil, asIssueError(err)
	}
	_, _ = h.store.CreateIssueComment(ctx, store.IssueComment{
		IssueID:   tk.ID,
		Kind:      store.CommentKindQuestion,
		Author:    c.Actor,
		SessionID: c.SessionID,
		Body:      qText,
		CreatedAt: time.Now().UTC(),
	})
	h.appendIssueEvent(ctx, tk.ID, c, store.IssueEventAsked, map[string]any{
		"question_id": created.ID, "question_sid": created.SID,
	})
	h.broadcastFleetUpdate(protocol.FleetKindQuestion, created)

	out := &IssueAskOut{
		IssueRef:   store.IssueRef(tk),
		QuestionID: created.ID,
		SID:        created.SID,
	}
	if in.Wait > 0 {
		wait := min(in.Wait, 10*time.Minute)
		deadline := time.NewTimer(wait)
		defer deadline.Stop()
		// The poll backs off: an answer within seconds is seen at once, and a wait of
		// minutes reads the store every few seconds rather than twice a second.
		poll := askPollFirst
		tick := time.NewTimer(poll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return out, nil
			case <-deadline.C:
				return out, nil
			case <-tick.C:
				poll = min(2*poll, askPollMax)
				tick.Reset(poll)
				q, qErr := h.store.GetQuestion(ctx, created.ID)
				if qErr == nil && q.Status == store.QuestionAnswered && q.Answer != nil {
					out.Answered = true
					if q.Answer.Label != "" && q.Answer.Text != "" {
						out.Answer = q.Answer.Label + " — " + q.Answer.Text
					} else if q.Answer.Label != "" {
						out.Answer = q.Answer.Label
					} else {
						out.Answer = q.Answer.Text
					}
					return out, nil
				}
			}
		}
	}
	return out, nil
}

// IssueInbox lists open and recently answered issue questions across the caller's allowed projects.
func (h *Hub) IssueInbox(ctx context.Context, c IssueCaller, since time.Time) (*IssueInboxOut, error) {
	openQ, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return nil, err
	}
	ansQ, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []store.QuestionStatus{store.QuestionAnswered}, Since: since, Limit: 50})
	if err != nil {
		return nil, err
	}
	// Questions about one issue share its lookup.
	projectOf := map[string]*string{}
	lookup := func(key string, get func() (store.Issue, error)) (string, bool) {
		p, seen := projectOf[key]
		if !seen {
			if tk, err := get(); err == nil {
				p = &tk.ProjectID
			}
			projectOf[key] = p
		}
		if p == nil {
			return "", false
		}
		return *p, true
	}
	issueProjectOK := func(q store.Question) bool {
		if tid, ok := strings.CutPrefix(q.ChatID, "issue:"); ok && tid != "" {
			if pid, ok := lookup("id:"+tid, func() (store.Issue, error) { return h.store.GetIssue(ctx, tid) }); ok {
				return c.checkProject(pid) == nil
			}
		}
		for _, r := range q.Refs {
			if r.Kind == "issue" {
				if pid, ok := lookup("ref:"+r.Ref, func() (store.Issue, error) { return h.store.GetIssueByRef(ctx, r.Ref) }); ok {
					return c.checkProject(pid) == nil
				}
			}
		}
		return false
	}
	out := &IssueInboxOut{}
	for _, q := range openQ {
		if !issueProjectOK(q) {
			continue
		}
		out.Open = append(out.Open, q)
	}
	for _, q := range ansQ {
		if !issueProjectOK(q) {
			continue
		}
		if !since.IsZero() && q.Answer != nil && q.Answer.At.Before(since) {
			continue
		}
		out.Answered = append(out.Answered, q)
	}
	return out, nil
}

// IssueSchema describes the live workspace vocabulary and active agent presence.
func (h *Hub) IssueSchema(ctx context.Context, c IssueCaller) (*IssueSchemaOut, error) {
	projs, err := h.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := &IssueSchemaOut{
		Statuses:     store.IssueStatuses,
		Kinds:        store.IssueKinds,
		Priorities:   store.IssuePriorities,
		CommentTypes: store.IssueCommentKinds,
		SignalKinds:  signals.ValidKinds,
		Presence:     h.issuePresence.Active(30 * time.Minute),
	}
	for _, p := range projs {
		if err := c.checkProject(p.ID); err != nil {
			continue
		}
		out.Projects = append(out.Projects, IssueSchemaProject{ID: p.ID, SID: p.SID, Name: p.Name})
	}
	return out, nil
}

// --- Ephemeral Signal Sub-Channel Methods ---

func (h *Hub) resolveSignalScope(ctx context.Context, c IssueCaller, scopeRef string) (store.Issue, error) {
	tk, err := h.resolveIssueRef(ctx, scopeRef)
	if err != nil {
		return store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Issue{}, err
	}
	return tk, nil
}

// SignalSend posts an ephemeral coordination signal attached to an issue or epic scope.
func (h *Hub) SignalSend(ctx context.Context, c IssueCaller, scopeRef, kind, body, to string, ttl time.Duration) (signals.Signal, store.Issue, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return signals.Signal{}, store.Issue{}, issueErrf(ErrCodeUnavailable, "restart the hub", "signal store is not initialized")
	}
	tk, err := h.resolveSignalScope(ctx, c, scopeRef)
	if err != nil {
		return signals.Signal{}, store.Issue{}, err
	}
	sig, err := st.Send(ctx, signals.SendIn{
		ScopeID:   tk.SID,
		Sender:    c.Actor,
		Recipient: to,
		Kind:      kind,
		Body:      body,
		TTL:       ttl,
	})
	if err != nil {
		return signals.Signal{}, store.Issue{}, asIssueError(err)
	}
	return sig, tk, nil
}

// SignalRead reads ephemeral signals for an issue or epic scope since sinceSeq.
func (h *Hub) SignalRead(ctx context.Context, c IssueCaller, scopeRef string, sinceSeq int64, limit int, ack bool, wait time.Duration) ([]signals.Signal, int64, store.Issue, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return nil, sinceSeq, store.Issue{}, issueErrf(ErrCodeUnavailable, "restart the hub", "signal store is not initialized")
	}
	tk, err := h.resolveSignalScope(ctx, c, scopeRef)
	if err != nil {
		return nil, sinceSeq, store.Issue{}, err
	}
	if wait > 2*time.Minute {
		wait = 2 * time.Minute
	}
	sigs, nextSeq, err := st.Read(ctx, signals.ReadIn{
		ScopeID:  tk.SID,
		Actor:    c.Actor,
		SinceSeq: sinceSeq,
		Limit:    limit,
		Ack:      ack,
		Wait:     wait,
	})
	if err != nil {
		return nil, sinceSeq, store.Issue{}, asIssueError(err)
	}
	return sigs, nextSeq, tk, nil
}

// SignalPromote copies an ephemeral signal into the issue's durable comment record.
func (h *Hub) SignalPromote(ctx context.Context, c IssueCaller, seq int64, commentType string) (store.IssueComment, store.Issue, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return store.IssueComment{}, store.Issue{}, issueErrf(ErrCodeUnavailable, "restart the hub", "signal store is not initialized")
	}
	sig, err := st.Get(ctx, seq)
	if err != nil {
		return store.IssueComment{}, store.Issue{}, asIssueError(err)
	}
	tk, err := h.resolveIssueRef(ctx, sig.ScopeID)
	if err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.IssueComment{}, store.Issue{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(commentType))
	if kind == "" {
		kind = store.CommentKindDecision
	}
	body := fmt.Sprintf("[promoted from signal #%d by %s] %s", sig.Seq, sig.Sender, sig.Body)
	created, err := h.store.CreateIssueComment(ctx, store.IssueComment{
		IssueID:   tk.ID,
		Kind:      kind,
		Author:    c.Actor,
		SessionID: c.SessionID,
		Body:      body,
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		return store.IssueComment{}, store.Issue{}, asIssueError(err)
	}
	h.appendIssueEvent(ctx, tk.ID, c, store.IssueEventPromoted, map[string]any{
		"signal_seq": sig.Seq, "comment_id": created.ID, "kind": created.Kind,
	})
	h.questions.IssueCommented(ctx, tk.ID)
	return created, tk, nil
}

// --- Query Parser & Helpers ---

// issueQueryFilters are the field filters of one sign in an issue query.
type issueQueryFilters struct {
	projects   []string
	kinds      []string
	statuses   []string
	priorities []string
	labels     []string
	assignees  []string
	ancestors  []string // epic:/initiative:/parent:
	isFlags    []string
}

// parsedIssueQuery is an issue query: an issue matches when it passes every filter in
// include and no filter in exclude (a field prefixed with "-", e.g. -status:done).
type parsedIssueQuery struct {
	include        issueQueryFilters
	exclude        issueQueryFilters
	terms          []string
	explicitStatus bool
	wantClosed     bool
}

func parseIssueQuery(q string) parsedIssueQuery {
	var pq parsedIssueQuery
	for _, tok := range splitQueryTokens(q) {
		if tok == "" {
			continue
		}
		neg := strings.HasPrefix(tok, "-")
		raw := strings.TrimPrefix(tok, "-")
		k, v, hasColon := strings.Cut(raw, ":")
		if !hasColon || v == "" {
			pq.terms = append(pq.terms, strings.ToLower(tok))
			continue
		}
		vals := strings.Split(v, ",")
		f := &pq.include
		if neg {
			f = &pq.exclude
		}
		switch strings.ToLower(k) {
		case "project":
			f.projects = append(f.projects, vals...)
		case "kind":
			f.kinds = append(f.kinds, vals...)
		case "status":
			pq.explicitStatus = pq.explicitStatus || !neg
			f.statuses = append(f.statuses, vals...)
		case "priority":
			f.priorities = append(f.priorities, vals...)
		case "label":
			f.labels = append(f.labels, vals...)
		case "assignee":
			f.assignees = append(f.assignees, vals...)
		case "epic", "initiative", "parent":
			f.ancestors = append(f.ancestors, vals...)
		case "is":
			for _, flag := range vals {
				fl := strings.ToLower(flag)
				f.isFlags = append(f.isFlags, fl)
				if !neg && (fl == "closed" || fl == "done" || fl == "all") {
					pq.wantClosed = true
				}
			}
		default:
			pq.terms = append(pq.terms, strings.ToLower(tok))
		}
	}
	return pq
}

func splitQueryTokens(q string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range q {
		switch {
		case r == '"':
			inQuote = !inQuote
		case !inQuote && (r == ' ' || r == '\t' || r == '\n'):
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func matchesIssueQuery(tk store.Issue, pq parsedIssueQuery, blocked bool, byID map[string]store.Issue, projs map[string]store.Project) bool {
	in, ex := pq.include, pq.exclude
	project := func(want string) bool {
		p := projs[tk.ProjectID]
		return strings.EqualFold(want, tk.ProjectID) || (p.Name != "" && strings.EqualFold(want, p.Name)) || (p.SID != "" && strings.EqualFold(want, p.SID))
	}
	kind := func(want string) bool { return strings.EqualFold(want, string(tk.Kind)) }
	status := func(want string) bool { return strings.EqualFold(want, string(tk.Status)) }
	priority := func(want string) bool { return strings.EqualFold(want, tk.Priority) }
	label := func(want string) bool {
		return slices.ContainsFunc(tk.Labels, func(l string) bool { return strings.EqualFold(l, want) })
	}
	assignee := func(want string) bool {
		if prefix, ok := strings.CutSuffix(want, "*"); ok {
			return strings.HasPrefix(strings.ToLower(tk.Assignee), strings.ToLower(prefix))
		}
		return strings.EqualFold(tk.Assignee, want)
	}
	ancestor := func(ref string) bool { return hasAncestorRef(tk, ref, byID) }
	// An unknown is: flag (done, all) constrains nothing either way.
	flag := func(f string) bool { has, _ := issueHasFlag(tk, f, blocked); return has }
	notFlag := func(f string) bool { has, known := issueHasFlag(tk, f, blocked); return known && has }

	// Included: any of a field's values matches (all of them, for labels, ancestors
	// and is: flags). Excluded: none of any field's values matches.
	if (len(in.projects) > 0 && !slices.ContainsFunc(in.projects, project)) ||
		(len(in.kinds) > 0 && !slices.ContainsFunc(in.kinds, kind)) ||
		(len(in.statuses) > 0 && !slices.ContainsFunc(in.statuses, status)) ||
		(len(in.priorities) > 0 && !slices.ContainsFunc(in.priorities, priority)) ||
		(len(in.assignees) > 0 && !slices.ContainsFunc(in.assignees, assignee)) ||
		!allMatch(in.labels, label) || !allMatch(in.ancestors, ancestor) || !allMatch(in.isFlags, flag) {
		return false
	}
	if slices.ContainsFunc(ex.projects, project) || slices.ContainsFunc(ex.kinds, kind) ||
		slices.ContainsFunc(ex.statuses, status) || slices.ContainsFunc(ex.priorities, priority) ||
		slices.ContainsFunc(ex.assignees, assignee) || slices.ContainsFunc(ex.labels, label) ||
		slices.ContainsFunc(ex.ancestors, ancestor) || slices.ContainsFunc(ex.isFlags, notFlag) {
		return false
	}
	if len(pq.terms) > 0 {
		haystack := strings.ToLower(tk.Title + " " + tk.Body + " " + tk.SID + " " + tk.Slug + " " + tk.ExternalID + " " + tk.DisplayID + " " + store.IssueRef(tk))
		for _, term := range pq.terms {
			if !strings.Contains(haystack, term) {
				return false
			}
		}
	}
	return true
}

func allMatch(vals []string, match func(string) bool) bool {
	for _, v := range vals {
		if !match(v) {
			return false
		}
	}
	return true
}

// issueHasFlag reports whether tk has the is: flag f, and whether f is a flag it knows.
func issueHasFlag(tk store.Issue, f string, blocked bool) (has, known bool) {
	switch f {
	case "ready":
		return tk.Status == store.IssueStatusReady && !blocked && tk.Lease == nil && !store.IsContainerKind(tk.Kind), true
	case "blocked":
		return blocked, true
	case "claimed":
		return tk.Lease != nil, true
	case "unclaimed":
		return tk.Lease == nil, true
	case "open":
		return !isClosedStatus(tk.Status), true
	case "closed":
		return isClosedStatus(tk.Status), true
	case "container":
		return store.IsContainerKind(tk.Kind), true
	case "epic":
		return tk.Kind == store.IssueKindEpic, true
	case "initiative":
		return tk.Kind == store.IssueKindInitiative, true
	}
	return true, false
}

func hasAncestorRef(tk store.Issue, ref string, byID map[string]store.Issue) bool {
	cur := tk.ParentID
	seen := map[string]bool{tk.ID: true}
	for cur != "" && !seen[cur] {
		seen[cur] = true
		p, ok := byID[cur]
		if !ok {
			return false
		}
		if store.IssueMatchesRef(p, ref) {
			return true
		}
		cur = p.ParentID
	}
	return false
}

func collectDescendants(rootID string, all []store.Issue) map[string]bool {
	children := map[string][]string{}
	for _, tk := range all {
		if tk.ParentID != "" {
			children[tk.ParentID] = append(children[tk.ParentID], tk.ID)
		}
	}
	out := map[string]bool{}
	queue := append([]string(nil), children[rootID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if out[id] {
			continue
		}
		out[id] = true
		queue = append(queue, children[id]...)
	}
	return out
}

func compareIssues(a, b store.Issue, field string) int {
	switch strings.ToLower(field) {
	case "priority":
		return strings.Compare(a.Priority, b.Priority)
	case "created":
		return a.CreatedAt.Compare(b.CreatedAt)
	case "updated":
		return a.UpdatedAt.Compare(b.UpdatedAt)
	case "status":
		return strings.Compare(string(a.Status), string(b.Status))
	case "title":
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	case "id":
		return strings.Compare(a.SID, b.SID)
	default:
		return 0
	}
}

// loadEdgesByIssue is the blocked_by edges of a project's issues (every project's when
// projectID is ""), keyed by the blocked issue.
func (h *Hub) loadEdgesByIssue(ctx context.Context, projectID string) map[string][]store.IssueEdge {
	edges, _ := h.store.ListIssueEdgesByProject(ctx, projectID)
	byIssue := map[string][]store.IssueEdge{}
	for _, e := range edges {
		byIssue[e.IssueID] = append(byIssue[e.IssueID], e)
	}
	return byIssue
}
