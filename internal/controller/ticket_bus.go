package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
)

// TicketError is a structured, actionable error returned by ticket-bus and signal operations.
// Inspired by KanArtist's engine.Error so any agent can self-correct on the first retry.
type TicketError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Fix     string         `json:"fix,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

func (e *TicketError) Error() string {
	s := e.Code + ": " + e.Message
	if e.Fix != "" {
		s += " (fix: " + e.Fix + ")"
	}
	return s
}

func ticketErrf(code, fix, format string, args ...any) *TicketError {
	return &TicketError{Code: code, Message: fmt.Sprintf(format, args...), Fix: fix}
}

func (e *TicketError) with(k string, v any) *TicketError {
	if e.Data == nil {
		e.Data = map[string]any{}
	}
	e.Data[k] = v
	return e
}

func asTicketError(err error) *TicketError {
	if err == nil {
		return nil
	}
	var te *TicketError
	if errors.As(err, &te) {
		return te
	}
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, signals.ErrNotFound) {
		return ticketErrf(ErrCodeNotFound, "check the ticket ID or reference with ticket_search", "%v", err)
	}
	if errors.Is(err, store.ErrCycle) {
		return ticketErrf(ErrCodeCycle, "remove the circular parent or blocked_by reference", "%v", err)
	}
	if errors.Is(err, store.ErrDuplicate) {
		return ticketErrf(ErrCodeDuplicate, "use the existing ticket or pick a different external_id", "%v", err)
	}
	if errors.Is(err, store.ErrInvalidWork) || errors.Is(err, signals.ErrInvalid) {
		return ticketErrf(ErrCodeInvalid, "check the argument values against ticket_schema", "%v", err)
	}
	return &TicketError{Code: "internal", Message: err.Error()}
}

// Structured error codes shared across ticket_* and signal_* tools.
const (
	ErrCodeNotFound           = "not_found"
	ErrCodeInvalid            = "invalid_argument"
	ErrCodeClaimLost          = "claim_lost"
	ErrCodeNotYourClaim       = "not_your_claim"
	ErrCodeResolutionRequired = "resolution_required"
	ErrCodeThrottled          = "progress_throttled"
	ErrCodeCycle              = "cycle"
	ErrCodeDuplicate          = "duplicate"
	ErrCodeNoCandidates       = "no_candidates"
	ErrCodeForbidden          = "forbidden"
)

// TicketCaller identifies the agent or user invoking a ticket-bus or signal tool.
type TicketCaller struct {
	Actor           string   // e.g. "agent/claude-code", "agent/syre", "user/bryan"
	SessionID       string   // MCP session ID or chat SID
	Client          string   // optional MCP client name/version
	ScopedTicketID  string   // when non-empty (managed fleet session), writes are restricted to this ticket
	AllowedProjects []string // when non-empty, restricts access to these project IDs
	IsOperator      bool     // operator/orchestrator may break leases or manage any ticket
}

func (c TicketCaller) normalized() TicketCaller {
	if strings.TrimSpace(c.Actor) == "" {
		c.Actor = "agent/mcp"
	}
	return c
}

func (c TicketCaller) checkProject(projectID string) error {
	if len(c.AllowedProjects) == 0 || c.IsOperator {
		return nil
	}
	if !slices.Contains(c.AllowedProjects, projectID) {
		return ticketErrf(ErrCodeForbidden, "use a project allowed by your token", "access to project %s is not permitted", projectID)
	}
	return nil
}

func (c TicketCaller) checkWriteScope(ticketID string) error {
	if c.ScopedTicketID == "" || c.IsOperator {
		return nil
	}
	if ticketID != c.ScopedTicketID {
		return ticketErrf(ErrCodeForbidden, "this managed session can only modify its leased ticket", "session is scoped to ticket %s, cannot write %s", c.ScopedTicketID, ticketID)
	}
	return nil
}

// PresenceSession tracks one active external or managed MCP agent session on the board.
type PresenceSession struct {
	Actor     string    `json:"actor"`
	SessionID string    `json:"session_id"`
	Client    string    `json:"client,omitempty"`
	TicketRef string    `json:"ticket_ref,omitempty"`
	LastTool  string    `json:"last_tool,omitempty"`
	LastSeen  time.Time `json:"last_seen"`
}

// TicketPresence keeps lightweight live presence for MCP agents interacting with the ticket bus.
type TicketPresence struct {
	mu       sync.RWMutex
	sessions map[string]PresenceSession
}

func newTicketPresence() *TicketPresence {
	return &TicketPresence{sessions: map[string]PresenceSession{}}
}

// Touch records activity for an MCP session.
func (p *TicketPresence) Touch(c TicketCaller, tool, ticketRef string) {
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
	if ticketRef != "" {
		cur.TicketRef = ticketRef
	}
	if tool != "" {
		cur.LastTool = tool
	}
	cur.LastSeen = time.Now().UTC()
	p.sessions[c.SessionID] = cur
}

// Drop removes a closed MCP session from presence.
func (p *TicketPresence) Drop(sessionID string) {
	if p == nil || sessionID == "" {
		return
	}
	p.mu.Lock()
	delete(p.sessions, sessionID)
	p.mu.Unlock()
}

// Active returns sessions seen within maxIdle, newest first.
func (p *TicketPresence) Active(maxIdle time.Duration) []PresenceSession {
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

// --- Ticket Bus DTOs ---

type TicketRefInfo struct {
	ID     string `json:"id"`
	SID    string `json:"sid"`
	Ref    string `json:"ref"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Kind   string `json:"kind,omitempty"`
}

type UpstreamContext struct {
	Ref        string                `json:"ref"`
	Title      string                `json:"title"`
	Status     string                `json:"status"`
	Resolution string                `json:"resolution,omitempty"`
	Decisions  []store.TicketComment `json:"decisions,omitempty"`
}

type TicketSummary struct {
	ID         string             `json:"id"`
	SID        string             `json:"sid"`
	Slug       string             `json:"slug"`
	ExternalID string             `json:"external_id,omitempty"`
	Ref        string             `json:"ref"`
	Project    string             `json:"project"`
	Kind       string             `json:"kind"`
	Priority   string             `json:"priority"`
	Status     string             `json:"status"`
	Title      string             `json:"title"`
	Assignee   string             `json:"assignee,omitempty"`
	Labels     []string           `json:"labels,omitempty"`
	Blocked    bool               `json:"blocked,omitzero"`
	Acceptance string             `json:"acceptance,omitempty"`
	Lease      *store.TicketLease `json:"lease,omitzero"`
}

type TicketDetail struct {
	TicketSummary
	Ticket        store.Ticket          `json:"ticket"`
	Parent        *TicketRefInfo        `json:"parent,omitzero"`
	BlockedBy     []TicketRefInfo       `json:"blocked_by,omitempty"`
	Blocks        []TicketRefInfo       `json:"blocks,omitempty"`
	Children      []TicketRefInfo       `json:"children,omitempty"`
	Upstream      []UpstreamContext     `json:"upstream,omitempty"`
	OpenQuestions []store.TicketComment `json:"open_questions,omitempty"`
	Decisions     []store.TicketComment `json:"decisions,omitempty"`
	Recent        []store.TicketComment `json:"recent,omitempty"`
	AllComments   []store.TicketComment `json:"comments,omitempty"`
	TotalComments int                   `json:"total_comments"`
}

type TicketNextIn struct {
	Project string `json:"project,omitempty"`
	Query   string `json:"query,omitempty"`
	Within  string `json:"within,omitempty"`
	Claim   *bool  `json:"claim,omitempty"`
}

type TicketNextOut struct {
	Claimed bool          `json:"claimed"`
	Ticket  *TicketDetail `json:"ticket,omitzero"`
}

type TicketSearchIn struct {
	Query string   `json:"query,omitempty"`
	Sort  []string `json:"sort,omitempty"`
	Limit int      `json:"limit,omitempty"`
}

type TicketSearchOut struct {
	Tickets []TicketSummary `json:"tickets"`
	Total   int             `json:"total"`
}

type TicketGetIn struct {
	ID      string   `json:"id"`
	Include []string `json:"include,omitempty"`
}

type TicketTreeIn struct {
	ID         string `json:"id,omitempty"`
	Project    string `json:"project,omitempty"`
	Depth      int    `json:"depth,omitempty"`
	HideClosed bool   `json:"hide_closed,omitempty"`
}

type TicketTreeNode struct {
	Summary  TicketSummary       `json:"summary"`
	Rollup   *store.TicketRollup `json:"rollup,omitzero"`
	Children []TicketTreeNode    `json:"children,omitempty"`
}

type TicketTreeOut struct {
	Roots []TicketTreeNode `json:"roots"`
}

type TicketCreateItem struct {
	Project    string   `json:"project,omitempty"`
	Title      string   `json:"title"`
	Slug       string   `json:"slug,omitempty"`
	ExternalID string   `json:"external_id,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Priority   string   `json:"priority,omitempty"`
	Status     string   `json:"status,omitempty"`
	Assignee   string   `json:"assignee,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	Parent     string   `json:"parent,omitempty"`
	BlockedBy  []string `json:"blocked_by,omitempty"`
	Acceptance []string `json:"acceptance,omitempty"`
	Problem    string   `json:"problem,omitempty"`
	Approach   string   `json:"approach,omitempty"`
	Body       string   `json:"body,omitempty"`
}

type TicketUpdateListOps struct {
	Labels     []string `json:"labels,omitempty"`
	BlockedBy  []string `json:"blocked_by,omitempty"`
	Acceptance []string `json:"acceptance,omitempty"`
}

type TicketUpdateItem struct {
	ID     string               `json:"id"`
	Set    map[string]any       `json:"set,omitempty"`
	Add    *TicketUpdateListOps `json:"add,omitempty"`
	Remove *TicketUpdateListOps `json:"remove,omitempty"`
	Body   *string              `json:"body,omitempty"`
}

type TicketTransitionIn struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
}

type TicketCommentIn struct {
	ID         string `json:"id"`
	Type       string `json:"type,omitempty"`
	Body       string `json:"body"`
	Supersedes string `json:"supersedes,omitempty"`
}

type TicketCheckItem struct {
	Index *int   `json:"index,omitempty"`
	Text  string `json:"text,omitempty"`
	Done  bool   `json:"done"`
}

type TicketCheckIn struct {
	ID    string            `json:"id"`
	Items []TicketCheckItem `json:"items"`
}

type TicketAskIn struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Context  string   `json:"context,omitempty"`
	WhyNow   string   `json:"why_now,omitempty"`
	Options  []string `json:"options,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Wait     time.Duration
}

type TicketAskOut struct {
	TicketRef  string `json:"ticket_ref"`
	QuestionID string `json:"question_id"`
	SID        string `json:"sid"`
	Answered   bool   `json:"answered"`
	Answer     string `json:"answer,omitempty"`
}

type TicketInboxOut struct {
	Open     []store.Question `json:"open"`
	Answered []store.Question `json:"answered"`
}

type TicketSchemaProject struct {
	ID   string `json:"id"`
	SID  string `json:"sid"`
	Name string `json:"name"`
}

type TicketSchemaOut struct {
	Projects     []TicketSchemaProject `json:"projects"`
	Statuses     []string              `json:"statuses"`
	Kinds        []string              `json:"kinds"`
	Priorities   []string              `json:"priorities"`
	CommentTypes []string              `json:"comment_types"`
	SignalKinds  []string              `json:"signal_kinds"`
	Presence     []PresenceSession     `json:"presence,omitempty"`
}

// --- Hub Ticket Bus Methods ---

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

func (h *Hub) appendTicketEvent(ctx context.Context, ticketID string, c TicketCaller, kind string, payload any) {
	raw := "{}"
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			raw = string(b)
		}
	}
	_, _ = h.store.AppendTicketEvent(ctx, store.TicketEvent{
		TicketID:    ticketID,
		Actor:       c.normalized().Actor,
		SessionID:   c.SessionID,
		Kind:        kind,
		PayloadJSON: raw,
		CreatedAt:   time.Now().UTC(),
	})
}

func (h *Hub) resolveTicketRef(ctx context.Context, ref string) (store.Ticket, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Ticket{}, ticketErrf(ErrCodeInvalid, "pass a ticket ID or reference such as I7QK3M-auth-fix", "ticket id is required")
	}
	tk, err := h.store.GetTicketByRef(ctx, ref)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Ticket{}, ticketErrf(ErrCodeNotFound, "use ticket_search to find valid ticket IDs", "ticket %q not found", ref)
		}
		return store.Ticket{}, err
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
		return store.Project{}, ticketErrf(ErrCodeNotFound, "create a project first", "no projects exist")
	}
	for _, p := range projects {
		if p.ID == ref || strings.EqualFold(p.SID, ref) || strings.EqualFold(p.Name, ref) {
			return p, nil
		}
	}
	return store.Project{}, ticketErrf(ErrCodeNotFound, "call ticket_schema to list valid projects", "project %q not found", ref)
}

func (h *Hub) projectNameMap(ctx context.Context) map[string]store.Project {
	projs, _ := h.store.ListProjects(ctx)
	m := make(map[string]store.Project, len(projs))
	for _, p := range projs {
		m[p.ID] = p
	}
	return m
}

func isClosedStatus(s string) bool {
	return s == store.TicketStatusDone || s == store.TicketStatusCanceled || s == store.TicketStatusFailed
}

func isTicketBlocked(tk store.Ticket, edges []store.TicketEdge, byID map[string]store.Ticket, proj map[string]store.Project) bool {
	optChain := false
	if p, ok := proj[tk.ProjectID]; ok && p.Autonomy.OptimisticChaining != nil && *p.Autonomy.OptimisticChaining {
		optChain = true
	}
	for _, e := range edges {
		if e.TicketID != tk.ID {
			continue
		}
		blk, ok := byID[e.BlockedByID]
		if !ok {
			continue
		}
		if blk.Status == store.TicketStatusDone {
			continue
		}
		if optChain && blk.Status == store.TicketStatusReview {
			continue
		}
		return true
	}
	return false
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

func summarizeTicket(tk store.Ticket, projName string, blocked bool) TicketSummary {
	return TicketSummary{
		ID:         tk.ID,
		SID:        tk.SID,
		Slug:       tk.Slug,
		ExternalID: tk.ExternalID,
		Ref:        store.TicketRef(tk),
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

func (h *Hub) buildTicketDetail(ctx context.Context, tk store.Ticket, include []string) (*TicketDetail, error) {
	projs := h.projectNameMap(ctx)
	projName := tk.ProjectID
	if p, ok := projs[tk.ProjectID]; ok {
		projName = p.Name
	}

	edges, _ := h.store.ListTicketEdges(ctx, tk.ID)
	blockingEdges, _ := h.store.ListTicketBlocking(ctx, tk.ID)
	children, _ := h.store.ListTickets(ctx, store.TicketFilter{ParentID: tk.ID})

	byID := map[string]store.Ticket{tk.ID: tk}
	var blockedByRefs []TicketRefInfo
	var upstream []UpstreamContext
	for _, e := range edges {
		blk, err := h.store.GetTicket(ctx, e.BlockedByID)
		if err != nil {
			continue
		}
		byID[blk.ID] = blk
		blockedByRefs = append(blockedByRefs, TicketRefInfo{
			ID: blk.ID, SID: blk.SID, Ref: store.TicketRef(blk), Title: blk.Title, Status: blk.Status, Kind: blk.Kind,
		})
		// Automatic upstream context propagation: surface resolution + pinned decisions from done/review blockers.
		if blk.Status == store.TicketStatusDone || blk.Status == store.TicketStatusReview {
			uc := UpstreamContext{
				Ref:    store.TicketRef(blk),
				Title:  blk.Title,
				Status: blk.Status,
			}
			blkComments, _ := h.store.ListTicketComments(ctx, blk.ID)
			_, decisions, resolution := partitionComments(blkComments)
			uc.Resolution = resolution
			uc.Decisions = decisions
			if uc.Resolution != "" || len(uc.Decisions) > 0 {
				upstream = append(upstream, uc)
			}
		}
	}

	var blocksRefs []TicketRefInfo
	for _, e := range blockingEdges {
		dep, err := h.store.GetTicket(ctx, e.TicketID)
		if err != nil {
			continue
		}
		blocksRefs = append(blocksRefs, TicketRefInfo{
			ID: dep.ID, SID: dep.SID, Ref: store.TicketRef(dep), Title: dep.Title, Status: dep.Status, Kind: dep.Kind,
		})
	}

	var parentRef *TicketRefInfo
	if tk.ParentID != "" {
		if p, err := h.store.GetTicket(ctx, tk.ParentID); err == nil {
			parentRef = &TicketRefInfo{
				ID: p.ID, SID: p.SID, Ref: store.TicketRef(p), Title: p.Title, Status: p.Status, Kind: p.Kind,
			}
		}
	}

	var childRefs []TicketRefInfo
	for _, ch := range children {
		childRefs = append(childRefs, TicketRefInfo{
			ID: ch.ID, SID: ch.SID, Ref: store.TicketRef(ch), Title: ch.Title, Status: ch.Status, Kind: ch.Kind,
		})
	}

	comments, _ := h.store.ListTicketComments(ctx, tk.ID)
	openQ, decisions, _ := partitionComments(comments)

	// Recent non-decision comments (last 5).
	var recent []store.TicketComment
	for _, cm := range comments {
		if cm.Kind == store.CommentKindDecision {
			continue
		}
		recent = append(recent, cm)
	}
	if len(recent) > 5 {
		recent = recent[len(recent)-5:]
	}

	blocked := isTicketBlocked(tk, edges, byID, projs)
	d := &TicketDetail{
		TicketSummary: summarizeTicket(tk, projName, blocked),
		Ticket:        tk,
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
// and the latest resolution body from a ticket's comment stream.
func partitionComments(comments []store.TicketComment) (openQ []store.TicketComment, decisions []store.TicketComment, resolution string) {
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

// TicketGet returns full details, relations, upstream blocker context, and a comment digest.
func (h *Hub) TicketGet(ctx context.Context, c TicketCaller, in TicketGetIn) (*TicketDetail, error) {
	tk, err := h.resolveTicketRef(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return nil, err
	}
	return h.buildTicketDetail(ctx, tk, in.Include)
}

// TicketNext finds the highest-priority ready, unblocked, unleased non-container ticket
// matching the filters and atomically claims it (unless Claim is explicitly false).
func (h *Hub) TicketNext(ctx context.Context, c TicketCaller, in TicketNextIn) (*TicketNextOut, error) {
	c = c.normalized()
	shouldClaim := in.Claim == nil || *in.Claim
	if shouldClaim && c.ScopedTicketID != "" && !c.IsOperator {
		return nil, ticketErrf(ErrCodeForbidden, "this managed session already holds its leased ticket; use ticket_get instead", "managed sessions cannot claim additional tickets")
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
		anc, err := h.resolveTicketRef(ctx, in.Within)
		if err != nil {
			return nil, err
		}
		if err := c.checkProject(anc.ProjectID); err != nil {
			return nil, err
		}
		withinID = anc.ID
	}

	all, err := h.store.ListTickets(ctx, store.TicketFilter{ProjectID: projFilter})
	if err != nil {
		return nil, err
	}
	projs := h.projectNameMap(ctx)
	byID := make(map[string]store.Ticket, len(all))
	for _, tk := range all {
		byID[tk.ID] = tk
	}
	allEdges := h.loadEdgesByProjects(ctx, projs, projFilter)

	descendants := map[string]bool{}
	if withinID != "" {
		descendants = collectDescendants(withinID, all)
	}

	parsed := parseTicketQuery(in.Query)

	var candidates []store.Ticket
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		if store.IsContainerKind(tk.Kind) {
			continue
		}
		if tk.Status != store.TicketStatusReady || tk.Lease != nil {
			continue
		}
		if withinID != "" && !descendants[tk.ID] {
			continue
		}
		if isTicketBlocked(tk, allEdges, byID, projs) {
			continue
		}
		if !matchesTicketQuery(tk, parsed, false, byID, projs) {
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
		return nil, ticketErrf(ErrCodeNoCandidates, "try broadening filters, checking ticket_search is:blocked, or filing new work with ticket_create", "no ready, unblocked, unclaimed tickets match")
	}

	if !shouldClaim {
		det, err := h.buildTicketDetail(ctx, candidates[0], nil)
		if err != nil {
			return nil, err
		}
		return &TicketNextOut{Claimed: false, Ticket: det}, nil
	}

	for _, cand := range candidates {
		claimed, ok, err := h.store.ClaimTicketExternal(ctx, cand.ID, c.Actor, c.SessionID, false, time.Now().UTC(), store.DefaultExternalTicketLeaseTTL)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		h.appendTicketEvent(ctx, claimed.ID, c, store.TicketEventClaimed, map[string]any{
			"holder_type": store.LeaseHolderExternal,
			"actor":       c.Actor,
			"session_id":  c.SessionID,
		})
		h.broadcastFleetUpdate("ticket", claimed)
		det, err := h.buildTicketDetail(ctx, claimed, nil)
		if err != nil {
			return nil, err
		}
		return &TicketNextOut{Claimed: true, Ticket: det}, nil
	}

	return nil, ticketErrf(ErrCodeClaimLost, "call ticket_next again to claim another ready ticket", "all matching candidates were claimed concurrently")
}

// TicketSearch queries tickets with the shared ka-style filter language.
func (h *Hub) TicketSearch(ctx context.Context, c TicketCaller, in TicketSearchIn) (*TicketSearchOut, error) {
	all, err := h.store.ListTickets(ctx, store.TicketFilter{})
	if err != nil {
		return nil, err
	}
	projs := h.projectNameMap(ctx)
	byID := make(map[string]store.Ticket, len(all))
	for _, tk := range all {
		byID[tk.ID] = tk
	}
	allEdges := h.loadEdgesByProjects(ctx, projs, "")
	parsed := parseTicketQuery(in.Query)

	// Default to open tickets unless the query explicitly names status: or is:closed/all.
	includeClosed := parsed.explicitStatus || parsed.wantClosed

	type hit struct {
		tk      store.Ticket
		summary TicketSummary
	}
	var hits []hit
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		if !includeClosed && isClosedStatus(tk.Status) {
			continue
		}
		blocked := isTicketBlocked(tk, allEdges, byID, projs)
		if !matchesTicketQuery(tk, parsed, blocked, byID, projs) {
			continue
		}
		projName := tk.ProjectID
		if p, ok := projs[tk.ProjectID]; ok {
			projName = p.Name
		}
		hits = append(hits, hit{tk: tk, summary: summarizeTicket(tk, projName, blocked)})
	}

	sortKeys := in.Sort
	if len(sortKeys) == 0 {
		sortKeys = []string{"priority", "-updated"}
	}
	sort.Slice(hits, func(i, j int) bool {
		for _, k := range sortKeys {
			desc := strings.HasPrefix(k, "-")
			field := strings.TrimPrefix(k, "-")
			cmp := compareTickets(hits[i].tk, hits[j].tk, field)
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
	out := make([]TicketSummary, len(hits))
	for i, h := range hits {
		out[i] = h.summary
	}
	return &TicketSearchOut{Tickets: out, Total: total}, nil
}

// TicketTree builds an initiative/epic hierarchy tree with computed progress rollups.
func (h *Hub) TicketTree(ctx context.Context, c TicketCaller, in TicketTreeIn) (*TicketTreeOut, error) {
	projs := h.projectNameMap(ctx)
	var projID string
	var rootID string

	if strings.TrimSpace(in.ID) != "" {
		root, err := h.resolveTicketRef(ctx, in.ID)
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

	all, err := h.store.ListTickets(ctx, store.TicketFilter{ProjectID: projID})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Ticket, len(all))
	childrenByParent := make(map[string][]store.Ticket)
	for _, tk := range all {
		if err := c.checkProject(tk.ProjectID); err != nil {
			continue
		}
		byID[tk.ID] = tk
		childrenByParent[tk.ParentID] = append(childrenByParent[tk.ParentID], tk)
	}
	allEdges := h.loadEdgesByProjects(ctx, projs, projID)

	var build func(tk store.Ticket, depth int) TicketTreeNode
	build = func(tk store.Ticket, depth int) TicketTreeNode {
		projName := tk.ProjectID
		if p, ok := projs[tk.ProjectID]; ok {
			projName = p.Name
		}
		blocked := isTicketBlocked(tk, allEdges, byID, projs)
		node := TicketTreeNode{Summary: summarizeTicket(tk, projName, blocked)}
		if store.IsContainerKind(tk.Kind) {
			if r, err := h.store.GetTicketRollup(ctx, tk.ID); err == nil {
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

	var roots []TicketTreeNode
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
	return &TicketTreeOut{Roots: roots}, nil
}

// TicketCreate batch-creates tickets and records audit events.
func (h *Hub) TicketCreate(ctx context.Context, c TicketCaller, items []TicketCreateItem) ([]store.Ticket, error) {
	c = c.normalized()
	if len(items) == 0 {
		return nil, ticketErrf(ErrCodeInvalid, "pass at least one ticket in tickets[]", "tickets list is empty")
	}
	var created []store.Ticket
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
			par, err := h.resolveTicketRef(ctx, it.Parent)
			if err != nil {
				return created, err
			}
			parentID = par.ID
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
		status := strings.TrimSpace(it.Status)
		if status == "" {
			status = store.TicketStatusReady
		}
		tk, err := h.store.CreateTicket(ctx, store.Ticket{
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
			return created, asTicketError(err)
		}
		for _, blkRef := range it.BlockedBy {
			blk, err := h.resolveTicketRef(ctx, blkRef)
			if err != nil {
				return created, err
			}
			if err := h.store.AddTicketEdge(ctx, tk.ID, blk.ID); err != nil {
				return created, asTicketError(err)
			}
		}
		h.appendTicketEvent(ctx, tk.ID, c, store.TicketEventCreated, map[string]any{
			"title": tk.Title, "kind": tk.Kind, "status": tk.Status, "priority": tk.Priority,
		})
		h.broadcastFleetUpdate("ticket", tk)
		created = append(created, tk)
	}
	return created, nil
}

// TicketUpdate batch-patches ticket fields, list ops, and body.
func (h *Hub) TicketUpdate(ctx context.Context, c TicketCaller, updates []TicketUpdateItem) ([]store.Ticket, error) {
	c = c.normalized()
	if len(updates) == 0 {
		return nil, ticketErrf(ErrCodeInvalid, "pass at least one update in updates[]", "updates list is empty")
	}
	var results []store.Ticket
	for _, u := range updates {
		tk, err := h.resolveTicketRef(ctx, u.ID)
		if err != nil {
			return results, err
		}
		if err := c.checkProject(tk.ProjectID); err != nil {
			return results, err
		}
		if err := c.checkWriteScope(tk.ID); err != nil {
			return results, err
		}
		for k, v := range u.Set {
			strVal := ""
			if v != nil {
				strVal = fmt.Sprint(v)
			}
			switch strings.ToLower(k) {
			case "title":
				tk.Title = strVal
			case "slug":
				if strings.TrimSpace(strVal) == "" {
					return results, ticketErrf(ErrCodeInvalid, "provide a non-empty slug (1-4 lowercase words, max 24 chars)", "slug is required and cannot be empty")
				}
				tk.Slug = strVal
			case "external_id":
				tk.ExternalID = strings.TrimSpace(strVal)
			case "priority":
				tk.Priority = strVal
			case "kind":
				tk.Kind = strVal
			case "assignee":
				tk.Assignee = strVal
			case "parent":
				if strVal == "" {
					tk.ParentID = ""
				} else {
					par, err := h.resolveTicketRef(ctx, strVal)
					if err != nil {
						return results, err
					}
					tk.ParentID = par.ID
				}
			case "status":
				return results, ticketErrf(ErrCodeInvalid, "use ticket_transition to change status", "status cannot be changed with ticket_update")
			default:
				return results, ticketErrf(ErrCodeInvalid, "supported fields: title, slug, external_id, priority, kind, assignee, parent", "unknown field %q", k)
			}
		}
		if u.Body != nil {
			tk.Body = *u.Body
		}
		if u.Add != nil {
			for _, l := range u.Add.Labels {
				l = strings.TrimSpace(l)
				if l != "" && !slices.Contains(tk.Labels, l) {
					tk.Labels = append(tk.Labels, l)
				}
			}
			for _, a := range u.Add.Acceptance {
				if t := strings.TrimSpace(a); t != "" {
					tk.Acceptance = append(tk.Acceptance, store.AcceptanceItem{Text: t})
				}
			}
			for _, blkRef := range u.Add.BlockedBy {
				blk, err := h.resolveTicketRef(ctx, blkRef)
				if err != nil {
					return results, err
				}
				if err := h.store.AddTicketEdge(ctx, tk.ID, blk.ID); err != nil {
					return results, asTicketError(err)
				}
			}
		}
		if u.Remove != nil {
			if len(u.Remove.Labels) > 0 {
				var kept []string
				for _, l := range tk.Labels {
					if !slices.Contains(u.Remove.Labels, l) {
						kept = append(kept, l)
					}
				}
				tk.Labels = kept
			}
			if len(u.Remove.Acceptance) > 0 {
				var kept []store.AcceptanceItem
				for _, a := range tk.Acceptance {
					if !slices.Contains(u.Remove.Acceptance, a.Text) {
						kept = append(kept, a)
					}
				}
				tk.Acceptance = kept
			}
			for _, blkRef := range u.Remove.BlockedBy {
				blk, err := h.resolveTicketRef(ctx, blkRef)
				if err != nil {
					return results, err
				}
				_ = h.store.RemoveTicketEdge(ctx, tk.ID, blk.ID)
			}
		}
		updated, err := h.store.UpdateTicket(ctx, tk)
		if err != nil {
			return results, asTicketError(err)
		}
		h.appendTicketEvent(ctx, updated.ID, c, store.TicketEventUpdated, map[string]any{"fields": u.Set})
		h.broadcastFleetUpdate("ticket", updated)
		results = append(results, updated)
	}
	return results, nil
}

// TicketClaim atomically claims a specific ticket for an external agent.
func (h *Hub) TicketClaim(ctx context.Context, c TicketCaller, id string) (store.Ticket, error) {
	c = c.normalized()
	if c.ScopedTicketID != "" && !c.IsOperator {
		return store.Ticket{}, ticketErrf(ErrCodeForbidden, "managed sessions already hold their leased ticket", "managed sessions cannot claim another ticket")
	}
	tk, err := h.resolveTicketRef(ctx, id)
	if err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Ticket{}, err
	}
	if store.IsContainerKind(tk.Kind) {
		return store.Ticket{}, ticketErrf(ErrCodeInvalid, "claim a child ticket instead, or call ticket_next within="+store.TicketRef(tk), "cannot claim container %s (%s)", store.TicketRef(tk), tk.Kind)
	}
	claimed, ok, err := h.store.ClaimTicketExternal(ctx, tk.ID, c.Actor, c.SessionID, true, time.Now().UTC(), store.DefaultExternalTicketLeaseTTL)
	if err != nil {
		return store.Ticket{}, asTicketError(err)
	}
	if !ok {
		cur, _ := h.store.GetTicket(ctx, tk.ID)
		if cur.Lease != nil {
			holder := cur.Lease.Actor
			if holder == "" {
				holder = cur.Lease.WorkerID
			}
			return store.Ticket{}, ticketErrf(ErrCodeClaimLost, "pick another ticket with ticket_next", "%s is already claimed by %s", store.TicketRef(cur), holder).with("holder", holder)
		}
		return store.Ticket{}, ticketErrf(ErrCodeClaimLost, "ensure ticket is ready/backlog and all blocked_by dependencies are done", "%s cannot be claimed in status %s", store.TicketRef(cur), cur.Status)
	}
	h.appendTicketEvent(ctx, claimed.ID, c, store.TicketEventClaimed, map[string]any{
		"holder_type": store.LeaseHolderExternal,
		"actor":       c.Actor,
		"session_id":  c.SessionID,
	})
	h.broadcastFleetUpdate("ticket", claimed)
	return claimed, nil
}

// TicketRelease releases a held lease and returns the ticket to nextStatus (default ready).
func (h *Hub) TicketRelease(ctx context.Context, c TicketCaller, id, nextStatus string) (store.Ticket, error) {
	c = c.normalized()
	tk, err := h.resolveTicketRef(ctx, id)
	if err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Ticket{}, err
	}
	if tk.Lease != nil && !c.IsOperator {
		if tk.Lease.HolderType == store.LeaseHolderFleet && c.ScopedTicketID != tk.ID {
			return store.Ticket{}, ticketErrf(ErrCodeNotYourClaim, "only the fleet worker or an operator can release a fleet lease", "%s is leased by fleet worker %s", store.TicketRef(tk), tk.Lease.WorkerID)
		}
		if tk.Lease.HolderType == store.LeaseHolderExternal && tk.Lease.SessionID != "" && c.SessionID != "" && tk.Lease.SessionID != c.SessionID && !strings.EqualFold(tk.Lease.Actor, c.Actor) {
			return store.Ticket{}, ticketErrf(ErrCodeNotYourClaim, "only the claim holder can release this ticket", "%s is claimed by %s", store.TicketRef(tk), tk.Lease.Actor)
		}
	}
	if strings.TrimSpace(nextStatus) == "" {
		nextStatus = store.TicketStatusReady
	}
	released, _, err := h.store.ReleaseTicket(ctx, tk.ID, nextStatus)
	if err != nil {
		return store.Ticket{}, asTicketError(err)
	}
	h.appendTicketEvent(ctx, released.ID, c, store.TicketEventReleased, map[string]any{"status": released.Status})
	h.broadcastFleetUpdate("ticket", released)
	return released, nil
}

// TicketTransition changes a ticket's status. Closing (done/canceled) requires a summary,
// recorded as a resolution comment, clears any active lease, and schedules close-time signal reaping.
func (h *Hub) TicketTransition(ctx context.Context, c TicketCaller, in TicketTransitionIn) (store.Ticket, error) {
	c = c.normalized()
	tk, err := h.resolveTicketRef(ctx, in.ID)
	if err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Ticket{}, err
	}
	nextStatus := strings.ToLower(strings.TrimSpace(in.Status))
	if !store.ValidTicketStatus(nextStatus) {
		return store.Ticket{}, ticketErrf(ErrCodeInvalid, "valid statuses: "+strings.Join(store.TicketStatuses, ", "), "unknown status %q", in.Status)
	}
	summary := strings.TrimSpace(in.Summary)
	if (nextStatus == store.TicketStatusDone || nextStatus == store.TicketStatusCanceled) && summary == "" {
		return store.Ticket{}, ticketErrf(ErrCodeResolutionRequired, "pass summary describing what changed or why it was canceled", "closing %s to %s requires a summary", store.TicketRef(tk), nextStatus)
	}

	if summary != "" {
		kind := store.CommentKindNote
		if nextStatus == store.TicketStatusDone || nextStatus == store.TicketStatusCanceled {
			kind = store.CommentKindResolution
		}
		if _, err := h.store.CreateTicketComment(ctx, store.TicketComment{
			TicketID:  tk.ID,
			Kind:      kind,
			Author:    c.Actor,
			SessionID: c.SessionID,
			Body:      summary,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			return store.Ticket{}, asTicketError(err)
		}
	}

	prior := tk.Status
	var updated store.Ticket
	if isClosedStatus(nextStatus) || nextStatus == store.TicketStatusReady || nextStatus == store.TicketStatusBacklog || nextStatus == store.TicketStatusReview {
		updated, _, err = h.store.ReleaseTicket(ctx, tk.ID, nextStatus)
	} else {
		tk.Status = nextStatus
		updated, err = h.store.UpdateTicket(ctx, tk)
	}
	if err != nil {
		return store.Ticket{}, asTicketError(err)
	}

	h.appendTicketEvent(ctx, updated.ID, c, store.TicketEventTransitioned, map[string]any{
		"from": prior, "to": updated.Status, "summary": summary,
	})
	if isClosedStatus(updated.Status) && h.SignalsStore() != nil {
		_ = h.SignalsStore().CloseScope(ctx, updated.SID, signals.DefaultCloseGrace)
	}
	h.broadcastFleetUpdate("ticket", updated)
	return updated, nil
}

// TicketComment posts a typed comment (note, progress, decision, question, answer, resolution).
func (h *Hub) TicketComment(ctx context.Context, c TicketCaller, in TicketCommentIn) (store.TicketComment, store.Ticket, error) {
	c = c.normalized()
	tk, err := h.resolveTicketRef(ctx, in.ID)
	if err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Type))
	if kind == "" {
		kind = store.CommentKindNote
	}
	if !store.ValidCommentKind(kind) {
		return store.TicketComment{}, store.Ticket{}, ticketErrf(ErrCodeInvalid, "valid types: "+strings.Join(store.TicketCommentKinds, ", "), "unknown comment type %q", kind)
	}
	if kind == store.CommentKindProgress {
		key := tk.ID + ":" + c.Actor
		now := time.Now().UTC()
		h.progressMu.Lock()
		if h.progressThrottle == nil {
			h.progressThrottle = map[string]time.Time{}
		}
		last := h.progressThrottle[key]
		if !last.IsZero() && now.Sub(last) < 15*time.Second {
			h.progressMu.Unlock()
			return store.TicketComment{}, store.Ticket{}, ticketErrf(ErrCodeThrottled, "fold small progress steps together or use signal_send for live coordination", "progress comments on %s are throttled (wait a few seconds)", store.TicketRef(tk))
		}
		h.progressThrottle[key] = now
		h.progressMu.Unlock()
	}

	created, err := h.store.CreateTicketComment(ctx, store.TicketComment{
		TicketID:   tk.ID,
		Kind:       kind,
		Author:     c.Actor,
		SessionID:  c.SessionID,
		Supersedes: strings.TrimSpace(in.Supersedes),
		Body:       in.Body,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		return store.TicketComment{}, store.Ticket{}, asTicketError(err)
	}
	h.appendTicketEvent(ctx, tk.ID, c, store.TicketEventCommented, map[string]any{
		"comment_id": created.ID, "kind": created.Kind, "supersedes": created.Supersedes,
	})
	h.ticketCommented(ctx, tk.ID)
	return created, tk, nil
}

// TicketCheck batch-marks acceptance items done or not done.
func (h *Hub) TicketCheck(ctx context.Context, c TicketCaller, in TicketCheckIn) (store.Ticket, string, error) {
	c = c.normalized()
	tk, err := h.resolveTicketRef(ctx, in.ID)
	if err != nil {
		return store.Ticket{}, "", err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Ticket{}, "", err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.Ticket{}, "", err
	}
	if len(in.Items) == 0 {
		return store.Ticket{}, "", ticketErrf(ErrCodeInvalid, "pass at least one item in items[]", "items is required")
	}
	for _, it := range in.Items {
		idx, err := matchAcceptanceIndex(tk.Acceptance, it.Index, it.Text)
		if err != nil {
			return store.Ticket{}, "", ticketErrf(ErrCodeInvalid, "check acceptance indices with ticket_get", "%v", err)
		}
		tk.Acceptance[idx].Done = it.Done
	}
	updated, err := h.store.UpdateTicket(ctx, tk)
	if err != nil {
		return store.Ticket{}, "", asTicketError(err)
	}
	prog := acceptanceProgress(updated.Acceptance)
	h.appendTicketEvent(ctx, updated.ID, c, store.TicketEventChecked, map[string]any{"progress": prog})
	h.broadcastFleetUpdate("ticket", updated)
	return updated, prog, nil
}

// TicketAsk files a question on the ticket and routes it into Syre's unified Needs-You
// question queue (desktop + phone), optionally waiting up to in.Wait for an answer.
func (h *Hub) TicketAsk(ctx context.Context, c TicketCaller, in TicketAskIn) (*TicketAskOut, error) {
	c = c.normalized()
	tk, err := h.resolveTicketRef(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return nil, err
	}
	qText := strings.TrimSpace(in.Question)
	if qText == "" {
		return nil, ticketErrf(ErrCodeInvalid, "provide the question text", "question is required")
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
		ctxText = fmt.Sprintf("Ticket %s (%s) — asked by %s", store.TicketRef(tk), tk.Title, c.Actor)
	}

	created, err := h.store.CreateQuestion(ctx, store.Question{
		ChatID:    "ticket:" + tk.ID,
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
			Kind:     "ticket",
			Ref:      store.TicketRef(tk),
			Title:    tk.Title,
			Status:   tk.Status,
			Resolved: true,
		}},
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		return nil, asTicketError(err)
	}
	_, _ = h.store.CreateTicketComment(ctx, store.TicketComment{
		TicketID:  tk.ID,
		Kind:      store.CommentKindQuestion,
		Author:    c.Actor,
		SessionID: c.SessionID,
		Body:      qText,
		CreatedAt: time.Now().UTC(),
	})
	h.appendTicketEvent(ctx, tk.ID, c, store.TicketEventAsked, map[string]any{
		"question_id": created.ID, "question_sid": created.SID,
	})
	h.broadcastFleetUpdate("question", created)

	out := &TicketAskOut{
		TicketRef:  store.TicketRef(tk),
		QuestionID: created.ID,
		SID:        created.SID,
	}
	if in.Wait > 0 {
		wait := min(in.Wait, 10*time.Minute)
		deadline := time.NewTimer(wait)
		defer deadline.Stop()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return out, nil
			case <-deadline.C:
				return out, nil
			case <-ticker.C:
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

// TicketInbox lists open and recently answered ticket questions across the caller's allowed projects.
func (h *Hub) TicketInbox(ctx context.Context, c TicketCaller, since time.Time) (*TicketInboxOut, error) {
	openQ, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50})
	if err != nil {
		return nil, err
	}
	ansQ, err := h.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionAnswered}, Since: since, Limit: 50})
	if err != nil {
		return nil, err
	}
	ticketProjectOK := func(q store.Question) bool {
		if tid, ok := strings.CutPrefix(q.ChatID, "ticket:"); ok && tid != "" {
			if tk, err := h.store.GetTicket(ctx, tid); err == nil {
				return c.checkProject(tk.ProjectID) == nil
			}
		}
		for _, r := range q.Refs {
			if r.Kind == "ticket" {
				if tk, err := h.store.GetTicketByRef(ctx, r.Ref); err == nil {
					return c.checkProject(tk.ProjectID) == nil
				}
			}
		}
		return false
	}
	out := &TicketInboxOut{}
	for _, q := range openQ {
		if !ticketProjectOK(q) {
			continue
		}
		out.Open = append(out.Open, q)
	}
	for _, q := range ansQ {
		if !ticketProjectOK(q) {
			continue
		}
		if !since.IsZero() && q.Answer != nil && q.Answer.At.Before(since) {
			continue
		}
		out.Answered = append(out.Answered, q)
	}
	return out, nil
}

// TicketSchema describes the live workspace vocabulary and active agent presence.
func (h *Hub) TicketSchema(ctx context.Context, c TicketCaller) (*TicketSchemaOut, error) {
	projs, err := h.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := &TicketSchemaOut{
		Statuses:     store.TicketStatuses,
		Kinds:        store.TicketKinds,
		Priorities:   store.TicketPriorities,
		CommentTypes: store.TicketCommentKinds,
		SignalKinds:  signals.ValidKinds,
		Presence:     h.ticketPresence.Active(30 * time.Minute),
	}
	for _, p := range projs {
		if err := c.checkProject(p.ID); err != nil {
			continue
		}
		out.Projects = append(out.Projects, TicketSchemaProject{ID: p.ID, SID: p.SID, Name: p.Name})
	}
	return out, nil
}

// --- Ephemeral Signal Sub-Channel Methods ---

func (h *Hub) resolveSignalScope(ctx context.Context, c TicketCaller, scopeRef string) (store.Ticket, error) {
	tk, err := h.resolveTicketRef(ctx, scopeRef)
	if err != nil {
		return store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.Ticket{}, err
	}
	return tk, nil
}

// SignalSend posts an ephemeral coordination signal attached to a ticket or epic scope.
func (h *Hub) SignalSend(ctx context.Context, c TicketCaller, scopeRef, kind, body, to string, ttl time.Duration) (signals.Signal, store.Ticket, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return signals.Signal{}, store.Ticket{}, ticketErrf("unavailable", "restart the hub", "signal store is not initialized")
	}
	tk, err := h.resolveSignalScope(ctx, c, scopeRef)
	if err != nil {
		return signals.Signal{}, store.Ticket{}, err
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
		return signals.Signal{}, store.Ticket{}, asTicketError(err)
	}
	return sig, tk, nil
}

// SignalRead reads ephemeral signals for a ticket or epic scope since sinceSeq.
func (h *Hub) SignalRead(ctx context.Context, c TicketCaller, scopeRef string, sinceSeq int64, limit int, ack bool, wait time.Duration) ([]signals.Signal, int64, store.Ticket, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return nil, sinceSeq, store.Ticket{}, ticketErrf("unavailable", "restart the hub", "signal store is not initialized")
	}
	tk, err := h.resolveSignalScope(ctx, c, scopeRef)
	if err != nil {
		return nil, sinceSeq, store.Ticket{}, err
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
		return nil, sinceSeq, store.Ticket{}, asTicketError(err)
	}
	return sigs, nextSeq, tk, nil
}

// SignalPromote copies an ephemeral signal into the ticket's durable comment record.
func (h *Hub) SignalPromote(ctx context.Context, c TicketCaller, seq int64, commentType string) (store.TicketComment, store.Ticket, error) {
	c = c.normalized()
	st := h.SignalsStore()
	if st == nil {
		return store.TicketComment{}, store.Ticket{}, ticketErrf("unavailable", "restart the hub", "signal store is not initialized")
	}
	sig, err := st.Get(ctx, seq)
	if err != nil {
		return store.TicketComment{}, store.Ticket{}, asTicketError(err)
	}
	tk, err := h.resolveTicketRef(ctx, sig.ScopeID)
	if err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	if err := c.checkProject(tk.ProjectID); err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	if err := c.checkWriteScope(tk.ID); err != nil {
		return store.TicketComment{}, store.Ticket{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(commentType))
	if kind == "" {
		kind = store.CommentKindDecision
	}
	body := fmt.Sprintf("[promoted from signal #%d by %s] %s", sig.Seq, sig.Sender, sig.Body)
	created, err := h.store.CreateTicketComment(ctx, store.TicketComment{
		TicketID:  tk.ID,
		Kind:      kind,
		Author:    c.Actor,
		SessionID: c.SessionID,
		Body:      body,
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		return store.TicketComment{}, store.Ticket{}, asTicketError(err)
	}
	h.appendTicketEvent(ctx, tk.ID, c, store.TicketEventPromoted, map[string]any{
		"signal_seq": sig.Seq, "comment_id": created.ID, "kind": created.Kind,
	})
	h.ticketCommented(ctx, tk.ID)
	return created, tk, nil
}

// --- Query Parser & Helpers ---

type parsedTicketQuery struct {
	projects       []string
	kinds          []string
	statuses       []string
	priorities     []string
	labels         []string
	excludeLabels  []string
	assignees      []string
	ancestors      []string // epic:/initiative:/parent:
	isFlags        []string
	terms          []string
	explicitStatus bool
	wantClosed     bool
}

func parseTicketQuery(q string) parsedTicketQuery {
	var pq parsedTicketQuery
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
		switch strings.ToLower(k) {
		case "project":
			pq.projects = append(pq.projects, vals...)
		case "kind":
			pq.kinds = append(pq.kinds, vals...)
		case "status":
			pq.explicitStatus = true
			pq.statuses = append(pq.statuses, vals...)
		case "priority":
			pq.priorities = append(pq.priorities, vals...)
		case "label":
			if neg {
				pq.excludeLabels = append(pq.excludeLabels, vals...)
			} else {
				pq.labels = append(pq.labels, vals...)
			}
		case "assignee":
			pq.assignees = append(pq.assignees, vals...)
		case "epic", "initiative", "parent":
			pq.ancestors = append(pq.ancestors, vals...)
		case "is":
			for _, f := range vals {
				fl := strings.ToLower(f)
				pq.isFlags = append(pq.isFlags, fl)
				if fl == "closed" || fl == "done" || fl == "all" {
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

func matchesTicketQuery(tk store.Ticket, pq parsedTicketQuery, blocked bool, byID map[string]store.Ticket, projs map[string]store.Project) bool {
	if len(pq.projects) > 0 {
		pName := ""
		pSID := ""
		if p, ok := projs[tk.ProjectID]; ok {
			pName = p.Name
			pSID = p.SID
		}
		matched := false
		for _, want := range pq.projects {
			if strings.EqualFold(want, tk.ProjectID) || strings.EqualFold(want, pName) || strings.EqualFold(want, pSID) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(pq.kinds) > 0 && !sliceContainsFold(pq.kinds, tk.Kind) {
		return false
	}
	if len(pq.statuses) > 0 && !sliceContainsFold(pq.statuses, tk.Status) {
		return false
	}
	if len(pq.priorities) > 0 && !sliceContainsFold(pq.priorities, tk.Priority) {
		return false
	}
	for _, req := range pq.labels {
		if !sliceContainsFold(tk.Labels, req) {
			return false
		}
	}
	for _, exc := range pq.excludeLabels {
		if sliceContainsFold(tk.Labels, exc) {
			return false
		}
	}
	if len(pq.assignees) > 0 {
		matched := false
		for _, want := range pq.assignees {
			if strings.HasSuffix(want, "*") {
				prefix := strings.TrimSuffix(want, "*")
				if strings.HasPrefix(strings.ToLower(tk.Assignee), strings.ToLower(prefix)) {
					matched = true
					break
				}
			} else if strings.EqualFold(tk.Assignee, want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, ancRef := range pq.ancestors {
		base := store.ParseTicketRefID(ancRef)
		if !hasAncestorRef(tk, base, byID) {
			return false
		}
	}
	for _, flag := range pq.isFlags {
		switch flag {
		case "ready":
			if tk.Status != store.TicketStatusReady || blocked || tk.Lease != nil || store.IsContainerKind(tk.Kind) {
				return false
			}
		case "blocked":
			if !blocked {
				return false
			}
		case "claimed":
			if tk.Lease == nil {
				return false
			}
		case "unclaimed":
			if tk.Lease != nil {
				return false
			}
		case "open":
			if isClosedStatus(tk.Status) {
				return false
			}
		case "closed":
			if !isClosedStatus(tk.Status) {
				return false
			}
		case "container":
			if !store.IsContainerKind(tk.Kind) {
				return false
			}
		case "epic":
			if tk.Kind != store.TicketKindEpic {
				return false
			}
		case "initiative":
			if tk.Kind != store.TicketKindInitiative {
				return false
			}
		}
	}
	if len(pq.terms) > 0 {
		haystack := strings.ToLower(tk.Title + " " + tk.Body + " " + tk.SID + " " + tk.Slug + " " + tk.ExternalID + " " + tk.DisplayID + " " + store.TicketRef(tk))
		for _, term := range pq.terms {
			if !strings.Contains(haystack, term) {
				return false
			}
		}
	}
	return true
}

func sliceContainsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

func hasAncestorRef(tk store.Ticket, base string, byID map[string]store.Ticket) bool {
	cur := tk.ParentID
	seen := map[string]bool{tk.ID: true}
	for cur != "" && !seen[cur] {
		seen[cur] = true
		p, ok := byID[cur]
		if !ok {
			return false
		}
		if p.ID == base || strings.EqualFold(p.SID, base) || strings.EqualFold(p.DisplayID, base) || (p.ExternalID != "" && strings.EqualFold(p.ExternalID, base)) {
			return true
		}
		cur = p.ParentID
	}
	return false
}

func collectDescendants(rootID string, all []store.Ticket) map[string]bool {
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

func compareTickets(a, b store.Ticket, field string) int {
	switch strings.ToLower(field) {
	case "priority":
		return strings.Compare(a.Priority, b.Priority)
	case "created":
		return a.CreatedAt.Compare(b.CreatedAt)
	case "updated":
		return a.UpdatedAt.Compare(b.UpdatedAt)
	case "status":
		return strings.Compare(a.Status, b.Status)
	case "title":
		return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
	case "id":
		return strings.Compare(a.SID, b.SID)
	default:
		return 0
	}
}

func (h *Hub) loadEdgesByProjects(ctx context.Context, projs map[string]store.Project, onlyProjectID string) []store.TicketEdge {
	if onlyProjectID != "" {
		edges, _ := h.store.ListTicketEdgesByProject(ctx, onlyProjectID)
		return edges
	}
	var all []store.TicketEdge
	for pid := range projs {
		edges, _ := h.store.ListTicketEdgesByProject(ctx, pid)
		all = append(all, edges...)
	}
	return all
}
