package controller

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// taskMCPPart holds the per-task MCP servers.
type taskMCPPart struct {
	taskMCPMu sync.Mutex
	taskMCP   map[string]*taskMCPEntry
}

// init creates the server map.
func (p *taskMCPPart) init() { p.taskMCP = map[string]*taskMCPEntry{} }

// stop closes every per-task MCP server.
func (*taskMCPPart) stop(h *Hub) { h.closeAllTaskMCP() }

// createChatRequest is the POST /api/chats body.
type createChatRequest struct {
	Title        string                `json:"title"`
	TitleSource  string                `json:"title_source,omitempty"`
	Backend      string                `json:"backend"` // "agent" (default) or "api"
	WorkerID     string                `json:"worker_id"`
	Agent        string                `json:"agent"`
	AccountID    string                `json:"account_id"`
	Model        string                `json:"model"`
	Effort       string                `json:"effort"`
	ApprovalMode protocol.ApprovalMode `json:"approval_mode"`
	Cwd          string                `json:"cwd"`
	FleetTools   bool                  `json:"fleet_tools"`
	TaskID       string                `json:"task_id,omitempty"`
	IssueID      string                `json:"issue_id,omitempty"`
	ProjectID    string                `json:"project_id,omitempty"`
	RepoID       string                `json:"repo_id,omitempty"`
	Branch       string                `json:"branch,omitempty"`
	UseCheckout  *bool                 `json:"use_checkout,omitzero"`
	NewTask      *NewTaskSpec          `json:"new_task,omitzero"`
	Provider     string                `json:"provider"` // api backend only
}

// createChat creates a chat session. Agent chats fill worker, agent, account,
// model, effort and approval mode from the reported capabilities.
func (s *Server) createChat(ctx context.Context, body createChatRequest) (store.ChatSession, error) {
	chatSID, err := s.store.NewSID(ctx, ids.Chat)
	if err != nil {
		return store.ChatSession{}, err
	}
	now := time.Now().UTC()
	c := &chatCreate{s: s, body: body, cs: store.ChatSession{
		ID:        ids.UUID(),
		SID:       chatSID,
		Title:     strings.TrimSpace(body.Title),
		CreatedAt: now,
		UpdatedAt: now,
	}}
	switch strings.ToLower(strings.TrimSpace(body.Backend)) {
	case store.ChatBackendAPI:
		c.apiChat(ctx)
	case "", store.ChatBackendAgent:
		if err := c.agentChat(ctx); err != nil {
			return c.cs, err
		}
	default:
		return c.cs, errInvalidSettings{errors.New(`backend must be "agent" or "api"`)}
	}
	if err := c.persist(ctx); err != nil {
		return c.cs, err
	}
	c.announce()
	return c.cs, nil
}

// chatCreate is one createChat call: the request, the chat it builds, and the issue a
// new-task request created (errors after that carry it).
type chatCreate struct {
	s            *Server
	body         createChatRequest
	cs           store.ChatSession
	createdIssue *store.Issue
}

// wrapErr carries the issue a new-task request created with err, so the caller can
// still show it.
func (c *chatCreate) wrapErr(err error) error {
	if c.createdIssue != nil {
		return &NewTaskDispatchError{Issue: *c.createdIssue, Err: err}
	}
	return err
}

// apiChat fills an Orchestrator API chat: the configured provider and model unless the
// request names them, and its task and issue.
func (c *chatCreate) apiChat(ctx context.Context) {
	s, body, cs := c.s, c.body, &c.cs
	cs.Backend = store.ChatBackendAPI
	s.cfgMu.RLock()
	cs.Provider, cs.Model = s.cfg.Orchestrator.Provider, effectiveModel(s.cfg.Orchestrator)
	s.cfgMu.RUnlock()
	if v := strings.TrimSpace(body.Provider); v != "" {
		cs.Provider = v
	}
	if v := strings.TrimSpace(body.Model); v != "" {
		cs.Model = v
	}
	if cs.Title == "" {
		cs.Title = "Orchestrator Session"
	}
	cs.TitleSource = store.ChatTitleSourceUser
	cs.TaskID = ids.Resolve(ctx, s.store, ids.Task, strings.TrimSpace(body.TaskID))
	cs.IssueID = ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(body.IssueID))
}

// agentChat fills an agent chat: the new-task issue when asked for, the request's
// settings, its machine and target, and its title.
func (c *chatCreate) agentChat(ctx context.Context) error {
	s, body, cs := c.s, c.body, &c.cs
	cs.Backend = store.ChatBackendAgent
	if body.NewTask != nil {
		tk, _, _, err := s.service.createNewTaskIssue(ctx, body.ProjectID, body.RepoID, body.IssueID, body.Branch, body.UseCheckout, body.NewTask)
		if err != nil {
			return err
		}
		c.createdIssue = &tk
		cs.IssueID = tk.ID
		if cs.Title == "" {
			cs.Title = tk.Title
			cs.TitleSource = store.ChatTitleSourceUser
		}
	}
	cs.WorkerID = ids.Resolve(ctx, s.store, ids.Machine, body.WorkerID)
	cs.Agent = strings.TrimSpace(body.Agent)
	cs.AccountID = strings.TrimSpace(body.AccountID)
	cs.Model = strings.TrimSpace(body.Model)
	cs.Effort = strings.TrimSpace(body.Effort)
	cs.ApprovalMode = protocol.CanonicalApprovalMode(body.ApprovalMode)
	cs.Cwd = strings.TrimSpace(body.Cwd)
	cs.FleetTools = body.FleetTools
	cs.TaskID = ids.Resolve(ctx, s.store, ids.Task, strings.TrimSpace(body.TaskID))
	if cs.IssueID == "" {
		cs.IssueID = ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(body.IssueID))
	}
	cs.Status = protocol.ChatStatusReady
	if err := c.agentMachine(ctx); err != nil {
		return err
	}
	if cs.ProjectID == "" && strings.TrimSpace(body.ProjectID) != "" {
		cs.ProjectID = ids.Resolve(ctx, s.store, ids.Project, strings.TrimSpace(body.ProjectID))
	}
	s.hub.resolveChatTarget(ctx, cs)
	if cs.Cwd == "" {
		cs.Cwd = "~"
	}
	c.agentTitle(ctx)
	return nil
}

// agentMachine moves an Orchestrator chat to the Orchestrator host and checks the
// chat's machine is known.
func (c *chatCreate) agentMachine(ctx context.Context) error {
	s, cs := c.s, &c.cs
	// An Orchestrator chat runs where Settings → Orchestrator says (SYR-CNMDK).
	if cs.FleetTools {
		if host, _ := s.hub.orchestratorHost(ctx); host != "" && host != cs.WorkerID {
			if _, ok := s.hub.lookupAccount(ctx, host, cs.Agent, cs.AccountID); !ok {
				cs.AccountID = "" // not on that machine: its best account for the agent
			}
			cs.WorkerID = host
		}
	}
	if cs.WorkerID != "" {
		if _, err := s.store.GetWorker(ctx, cs.WorkerID); err != nil {
			return c.wrapErr(errInvalidSettings{errors.New("unknown worker_id " + cs.WorkerID)})
		}
	}
	return nil
}

// agentTitle fills an agent chat's title (its issue's, else "New session") and the
// title's source.
func (c *chatCreate) agentTitle(ctx context.Context) {
	s, cs := c.s, &c.cs
	if cs.Title == "" && cs.IssueID != "" {
		if tk, err := s.store.GetIssue(ctx, cs.IssueID); err == nil {
			cs.Title = strings.TrimSpace(tk.Title)
			if cs.Title != "" {
				cs.TitleSource = store.ChatTitleSourceUser
			}
		}
	}
	if cs.Title == "" {
		cs.Title = "New session"
		cs.TitleSource = store.ChatTitleSourceDefault
	} else if cs.TitleSource == "" {
		switch strings.ToLower(strings.TrimSpace(c.body.TitleSource)) {
		case store.ChatTitleSourceDefault, store.ChatTitleSourcePrompt, store.ChatTitleSourceAgent, store.ChatTitleSourceUser:
			cs.TitleSource = strings.ToLower(strings.TrimSpace(c.body.TitleSource))
		default:
			if cs.IssueID == "" && protocol.IsPlaceholderChatTitle(cs.Title) {
				cs.TitleSource = store.ChatTitleSourceDefault
			} else {
				cs.TitleSource = store.ChatTitleSourceUser
			}
		}
	}
}

// persist resolves the chat's project, creates the direct task a user's chat on an
// issue runs as, and stores the chat (canceling that task when it cannot).
func (c *chatCreate) persist(ctx context.Context) error {
	s, body, cs := c.s, c.body, &c.cs
	projID, err := s.hub.resolveChatProjectID(ctx, body.ProjectID, cs.IssueID, cs.TaskID, cs.ForkOf, body.RepoID, cs.WorkerID, cs.Cwd)
	if err != nil {
		return c.wrapErr(err)
	}
	cs.ProjectID = projID
	if cs.Origin == "" {
		cs.Origin = store.ChatOriginDirect
	}
	// A chat the user starts on an issue is a direct session on it, as a task started
	// from the New session dialog is (direct_issue.go).
	var direct *store.Task
	if cs.Backend == store.ChatBackendAgent && cs.IssueID != "" && cs.TaskID == "" && !cs.FleetTools {
		t, err := s.hub.newDirectChatTask(ctx, *cs, body.RepoID, protocol.TaskStatusIdle)
		if err != nil {
			return c.wrapErr(err)
		}
		cs.TaskID, direct = t.ID, &t
	}
	// A new chat is told about fleet events from now on (recent_events has the past).
	s.hub.initNotesCursor(ctx, cs)
	if err := s.store.CreateChatSession(ctx, *cs); err != nil {
		if direct != nil {
			_, _ = s.store.UpdateTaskStatus(ctx, direct.ID, protocol.TaskStatusCanceled, "chat creation failed", "", nil, cause.From(ctx))
		}
		return c.wrapErr(err)
	}
	if direct != nil {
		s.hub.startDirectChatSession(ctx, *direct)
	}
	return nil
}

// announce shows a new agent chat as ready and tells every browser about the chat.
func (c *chatCreate) announce() {
	h, cs := c.s.hub, c.cs
	// A new chat's engine opens with its first message: until then nothing reports its
	// activity, so the hub says it is ready (as syred does for an observed CLI session that
	// has not taken a prompt), and the Work Pipeline shows its row at once.
	if cs.Backend == store.ChatBackendAgent && cs.Status == protocol.ChatStatusReady {
		h.setActivity(protocol.SessionActivity{
			ChatID:   cs.ID,
			WorkerID: cs.WorkerID,
			State:    protocol.ActivityDone,
			Label:    protocol.ActivityReadyLabel,
			Source:   protocol.ActivitySourceHub,
			At:       cs.CreatedAt,
		})
	}
	// Other browsers (and tabs) learn about chats created elsewhere, e.g. by the CLI,
	// the orchestrator or another tab.
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
}

func (s *Server) handleCreateChatSession(w http.ResponseWriter, r *http.Request) {
	var body createChatRequest
	if hubapi.HasBody(r) && !hubapi.DecodeOptionalJSON(w, r, &body) {
		return
	}
	cs, err := s.createChat(r.Context(), body)
	if err != nil {
		if nde := (*NewTaskDispatchError)(nil); errors.As(err, &nde) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "issue_id": nde.Issue.ID, "issue_sid": nde.Issue.SID})
			return
		}
		if errors.Is(err, store.ErrInvalidWork) || errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeSettingsError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, cs)
}

// ensureOrchestratorChat returns the default orchestrator chat, creating it as an agent
// chat with fleet tools on the default worker and account. A default chat that was
// detached (/clear, New chat) is replaced by the current one (orchestratorChat), which
// becomes the default; with none live, a new one is made.
func (s *Server) ensureOrchestratorChat(ctx context.Context) (store.ChatSession, error) {
	s.orchChatMu.Lock()
	defer s.orchChatMu.Unlock()
	designated, _, _ := s.store.GetSetting(ctx, orchestratorChatSetting)
	if cs, ok := s.hub.orchestratorChat(ctx); ok && designated != "" {
		if cs.ID != designated {
			if err := s.store.SetSettings(ctx, map[string]string{orchestratorChatSetting: cs.ID}); err != nil {
				return cs, err
			}
		}
		if cs.WorkerID == "" || cs.Agent == "" {
			s.hub.resolveChatTarget(ctx, &cs)
			if cs.WorkerID != "" {
				if err := s.store.UpdateChatSession(ctx, cs); err != nil {
					return cs, err
				}
			}
		}
		return cs, nil
	}
	cs, err := s.createChat(ctx, createChatRequest{Title: "Orchestrator", FleetTools: true})
	if err != nil {
		return cs, err
	}
	if err := s.store.SetSettings(ctx, map[string]string{orchestratorChatSetting: cs.ID}); err != nil {
		return cs, err
	}
	return cs, nil
}

func (s *Server) handleEnsureOrchestratorChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.ensureOrchestratorChat(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, cs)
}

func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.GetChatSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeChatError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, cs)
}

// handleRenameChatSession serves PATCH /api/chats/{id}: title plus agent chat settings.
func (s *Server) handleRenameChatSession(w http.ResponseWriter, r *http.Request) {
	var p ChatSettingsPatch
	if !hubapi.DecodeJSON(w, r, &p) {
		return
	}
	if p.empty() {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to update"})
		return
	}
	cs, err := s.hub.updateChatSettings(r.Context(), r.PathValue("id"), p)
	if err != nil {
		if errors.Is(err, errEmptyTitle) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "title is required"})
			return
		}
		if errors.Is(err, errInvalidProject) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeChatError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindChatSession, cs)
	hubapi.WriteJSON(w, http.StatusOK, cs)
}

func (s *Server) handleDeleteChatSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cs, err := s.store.GetChatSession(r.Context(), id)
	if err == nil {
		err = s.hub.deleteChat(r.Context(), cs)
	}
	if err != nil {
		writeChatError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// handleChatEvents serves GET /api/chats/{id}/events for the transcript, reconnect
// catch-up, and whole-conversation search (q=, with optional tools=1; SYR-FHWRV).
// Events are protocol.AgentChatEvent objects, in seq order. A page is chosen by
// one of after_seq (forward, the default), before_seq (backward; 0 means from the end) or
// offset (by position, for a scrollbar drag), each with limit. The reply also carries the
// chat's whole span (history) and the position of the first returned event (offset), so
// the UI can size its scrollbar for events it has not loaded.
func (s *Server) handleChatEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	cs, err := s.store.GetChatSession(ctx, id)
	if err != nil {
		writeChatError(w, err)
		return
	}
	q := r.URL.Query()
	if q.Has("q") {
		includeTools := q.Get("tools") == "1" || strings.EqualFold(q.Get("tools"), "true")
		res, err := s.store.SearchChatEvents(ctx, id, q.Get("q"), includeTools)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusOK, res)
		return
	}
	after, _ := strconv.ParseInt(q.Get("after_seq"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	var evs []store.ChatEvent
	switch {
	case q.Has("before_seq"):
		before, _ := strconv.ParseInt(q.Get("before_seq"), 10, 64)
		evs, err = s.store.ListChatEventsBefore(ctx, id, before, limit)
	case q.Has("offset"):
		off, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
		evs, err = s.store.ListChatEventsAt(ctx, id, off, limit)
	default:
		evs, err = s.store.ListChatEvents(ctx, id, after, limit)
	}
	var span store.ChatEventSpan
	if err == nil {
		span, err = s.store.ChatEventSpan(ctx, id)
	}
	// Where the page sits in the whole history; an empty page sits at the end.
	offset := span.Total
	if err == nil && len(evs) > 0 {
		offset, err = s.store.CountChatEventsBefore(ctx, id, evs[0].Seq)
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]jsontext.Value, 0, len(evs))
	last := after
	for _, e := range evs {
		out = append(out, jsontext.Value(e.JSON))
		last = e.Seq
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"session": cs, "events": out, "last_seq": last, "offset": offset, "history": span})
}

func (s *Server) handleListAgentAccounts(w http.ResponseWriter, r *http.Request) {
	views, err := s.hub.agentAccountViews(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"accounts": views})
}

func (s *Server) handleRefreshAgentAccounts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID  string `json:"worker_id"`
		AccountID string `json:"account_id"`
		Usage     string `json:"usage"` // "auto" | "now" (setup-token Claude accounts)
	}
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Usage != "" && body.Usage != "auto" && body.Usage != "now" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "usage must be auto or now"})
		return
	}
	ids, err := s.hub.RefreshAgentCapabilities(strings.TrimSpace(body.WorkerID), strings.TrimSpace(body.AccountID), body.Usage)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, map[string]any{"ok": true, "workers": ids})
}

func writeChatError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat session not found"})
		return
	}
	hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// --- per-chat MCP endpoint ---------------------------------------------------------

// serveRelayedChatMCP serves a chat's Streamable HTTP MCP server for a request
// syred relayed over workerID's link (SYR-DTN92). It is authenticated by that chat's
// bearer token (never a browser cookie), and only the link of the machine the chat runs
// on reaches it: a token presented through another machine's link is refused. The hub
// serves no per-chat MCP over HTTP.
func (s *Server) serveRelayedChatMCP(w http.ResponseWriter, r *http.Request, workerID string) {
	if rawID := r.PathValue("id"); strings.HasPrefix(rawID, "task-") {
		s.serveRelayedTaskMCP(w, r, workerID, strings.TrimPrefix(rawID, "task-"))
		return
	}
	cs, ok := s.hub.verifyChatToken(r.Context(), r.PathValue("id"), auth.BearerToken(r))
	if !ok || workerID == "" || cs.WorkerID != workerID {
		hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	user := "agent-chat:" + cs.ID
	source := audit.SourceMCP
	if cs.FleetTools {
		user, source = "orchestrator", audit.SourceOrchestrator
	}
	r = r.WithContext(cause.WithChatOrigin(audit.WithActor(r.Context(), user, source), cs.ID, cs.FleetTools))
	s.hub.chatMCPHandler(cs).ServeHTTP(w, r)
}

type taskMCPEntry struct {
	token    string
	workerID string
	handler  http.Handler
	srv      *mcp.Server
}

func (h *Hub) ensureTaskMCPServer(workerID, taskID string) (protocol.AgentMCPServer, bool) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(workerID) == "" {
		return protocol.AgentMCPServer{}, false
	}
	h.taskMCPMu.Lock()
	defer h.taskMCPMu.Unlock()
	if h.taskMCP == nil {
		h.taskMCP = map[string]*taskMCPEntry{}
	}
	entry := h.taskMCP[taskID]
	if entry == nil {
		var raw [24]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return protocol.AgentMCPServer{}, false
		}
		entry = &taskMCPEntry{
			token:    hex.EncodeToString(raw[:]),
			workerID: workerID,
		}
		h.taskMCP[taskID] = entry
	} else {
		entry.workerID = workerID
	}
	return protocol.AgentMCPServer{
		Name:               "syre",
		URL:                protocol.MCPChatPathPrefix + "task-" + taskID,
		Relay:              true,
		Headers:            map[string]string{"Authorization": "Bearer " + entry.token},
		ToolTimeoutSeconds: h.mcpToolTimeoutSeconds(),
	}, true
}

// closeTaskMCP drops a task's MCP server: its token stops authorizing, and its
// sessions close.
func (h *Hub) closeTaskMCP(taskID string) {
	h.taskMCPMu.Lock()
	e := h.taskMCP[taskID]
	delete(h.taskMCP, taskID)
	h.taskMCPMu.Unlock()
	if e != nil && e.srv != nil {
		closeMCPServerSessions(e.srv)
	}
}

// sweepTaskMCP drops the MCP servers of tasks that ended without passing through
// setTaskStatus (a failed dispatch) or no longer exist.
func (h *Hub) sweepTaskMCP(ctx context.Context) {
	h.taskMCPMu.Lock()
	ids := slices.Collect(maps.Keys(h.taskMCP))
	h.taskMCPMu.Unlock()
	for _, id := range ids {
		t, err := h.store.GetTask(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			h.closeTaskMCP(id)
		case err == nil && protocol.IsTerminalTaskStatus(t.Status):
			h.closeTaskMCP(id)
		}
	}
}

func (h *Hub) closeAllTaskMCP() {
	h.taskMCPMu.Lock()
	entries := h.taskMCP
	h.taskMCP = map[string]*taskMCPEntry{}
	h.taskMCPMu.Unlock()
	for _, e := range entries {
		if e != nil && e.srv != nil {
			closeMCPServerSessions(e.srv)
		}
	}
}

func (s *Server) serveRelayedTaskMCP(w http.ResponseWriter, r *http.Request, workerID, taskID string) {
	tok := auth.BearerToken(r)
	s.hub.taskMCPMu.Lock()
	entry := s.hub.taskMCP[taskID]
	if entry == nil || workerID == "" || entry.workerID != workerID || tok == "" || subtle.ConstantTimeCompare([]byte(entry.token), []byte(tok)) != 1 {
		s.hub.taskMCPMu.Unlock()
		hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	handler := entry.handler
	if handler == nil {
		opts := IssueMCPOptions{
			DefaultActor:   "agent/task-" + taskID,
			IncludeSignals: true,
		}
		if tk, err := s.hub.store.GetTask(r.Context(), taskID); err == nil {
			if tk.SID != "" {
				opts.DefaultActor = tk.SID
			}
			if tk.ProjectID != "" && tk.ProjectID != store.DefaultProjectID {
				opts.AllowedProjects = []string{tk.ProjectID}
			}
			if tk.IssueID != "" {
				opts.ScopedIssueID = tk.IssueID
			}
		}
		h, srv := s.hub.IssueMCPHTTPHandler(s.version, opts)
		entry.handler = h
		entry.srv = srv
		handler = h
	}
	s.hub.taskMCPMu.Unlock()

	r = r.WithContext(audit.WithActor(r.Context(), "agent-task:"+taskID, audit.SourceMCP))
	handler.ServeHTTP(w, r)
}

// executorSurfaceProfile resolves the hub-enforced MCP capability profile for an
// Orchestrator/Executor chat session. Policy/capability restrictions shape the advertised
// MCP tools directly on the hub while preserving per-chat identity, scope, and confirmations.
func (h *Hub) executorSurfaceProfile(ctx context.Context, _ store.ChatSession) fleetapi.SurfaceProfile {
	var p fleetapi.SurfaceProfile
	if h.directives.PolicyWrites(ctx) == directive.PolicyWritesNone {
		p.DisableSetPolicy = true
	}
	return p
}

// chatMCPContext is what a part's chat tools are built from: the chat, the issue it is
// bound to ("" none) and the human-control backend of an Orchestrator chat (nil else).
type chatMCPContext struct {
	cs      store.ChatSession
	issueID string
	control HumanControlBackend
}

// chatToolProvider adds a part's tools to the MCP server of a chat that is not a
// question side conversation. Parts register theirs in init (addChatTools).
type chatToolProvider func(srv *mcp.Server, c chatMCPContext)

// addChatTools registers a part's per-chat MCP tools. Only NewHub's part inits call it,
// before the hub serves anything.
func (h *Hub) addChatTools(p chatToolProvider) { h.chatTools = append(h.chatTools, p) }

// chatMCPHandler returns the chat's cached MCP handler:
//   - Question side-conversation chats (QuestionID != ""): read-only issue & signal tools only
//     (no ask_user, no writes, no fleet control).
//   - Issue-bound chats (including cross-reviewers): ask_user, scoped issue write tools,
//     read-only project issue discovery, ephemeral signals, and human-control tools.
//   - Non-issue managed chats: ask_user, full issue-bus + ephemeral signal tools (scoped to
//     the chat's project when set), and human-control tools.
//   - Orchestrator chats (FleetTools == true): fleet MCP tools (shaped by executorSurfaceProfile),
//     ask_user, answer_question, escalate_to_human, and human-control tools.
func (h *Hub) chatMCPHandler(cs store.ChatSession) http.Handler {
	issueID := h.chatIssueID(context.Background(), cs)
	var profile fleetapi.SurfaceProfile
	if cs.FleetTools {
		profile = h.executorSurfaceProfile(context.Background(), cs)
	}
	profileKey := profile.Key()
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.mcp != nil && rt.mcpFleet == cs.FleetTools && rt.mcpIssueID == issueID && rt.mcpProfileKey == profileKey {
		return rt.mcp
	}
	v := h.version
	if v == "" {
		v = "1.0.0"
	}
	var srv *mcp.Server
	var control HumanControlBackend
	switch {
	case cs.QuestionID != "":
		srv = mcp.NewServer(&mcp.Implementation{Name: "syre", Version: v}, &mcp.ServerOptions{
			Instructions: "Read-only Syre issue and signal tools for answering the user's clarifying question. Do not attempt to mutate state or ask the user.",
		})
		var allowedProjects []string
		if cs.ProjectID != "" && cs.ProjectID != store.DefaultProjectID {
			allowedProjects = []string{cs.ProjectID}
		}
		h.addReadOnlyContextTools(srv, IssueMCPOptions{
			DefaultActor:    cs.SID,
			AllowedProjects: allowedProjects,
		})
	case cs.FleetTools && h.chatFleetBackend != nil:
		srv = fleetapi.NewMCPServerWithConfirm(h.chatFleetBackend, v, nil, h.chatConfirm(cs.ID), profile)
		control, _ = h.chatFleetBackend.(HumanControlBackend)
	default:
		srv = mcp.NewServer(&mcp.Implementation{Name: "syre", Version: v}, &mcp.ServerOptions{
			Instructions: IssueBusInstructions,
		})
	}
	if cs.QuestionID == "" {
		// The parts' tools (chatToolProviders), in the order the parts registered them.
		c := chatMCPContext{cs: cs, issueID: issueID, control: control}
		for _, add := range h.chatTools {
			add(srv, c)
		}
	}
	if rt.mcpSrv != nil {
		closeMCPServerSessions(rt.mcpSrv)
	}
	rt.mcpSrv = srv
	rt.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	rt.mcpFleet = cs.FleetTools
	rt.mcpIssueID = issueID
	rt.mcpProfileKey = profileKey
	return rt.mcp
}

func closeMCPServerSessions(srv *mcp.Server) {
	if srv == nil {
		return
	}
	for sess := range srv.Sessions() {
		_ = sess.Close()
	}
}

// registerChatRoutes registers the chat routes: agent chats (subscription-backed; see hub_agentchat.go) and orchestrator chats.
func (s *Server) registerChatRoutes() {
	// Chats: agent chats (subscription-backed; see hub_agentchat.go) and orchestrator chats.
	s.mux.Handle("GET /api/chats", s.requireBrowserAuth(s.handleListChatSessions))
	s.mux.Handle("POST /api/chats", s.requireBrowserAuth(s.handleCreateChatSession))
	s.mux.Handle("POST /api/chats/orchestrator", s.requireBrowserAuth(s.handleEnsureOrchestratorChat))
	s.mux.Handle("GET /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleGetChat)))
	s.mux.Handle("PATCH /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleRenameChatSession)))
	s.mux.Handle("DELETE /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleDeleteChatSession)))
	s.mux.Handle("GET /api/chats/{id}/events", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatEvents)))
	s.mux.Handle("GET /api/chats/{id}/messages", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleListChatMessages)))
}
