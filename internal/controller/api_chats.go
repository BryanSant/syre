package controller

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// createChatRequest is the POST /api/chats (and legacy POST /api/chat/sessions) body.
type createChatRequest struct {
	Title        string       `json:"title"`
	Backend      string       `json:"backend"` // "agent" (default) or "api"
	WorkerID     string       `json:"worker_id"`
	Agent        string       `json:"agent"`
	AccountID    string       `json:"account_id"`
	Model        string       `json:"model"`
	Effort       string       `json:"effort"`
	ApprovalMode string       `json:"approval_mode"`
	Cwd          string       `json:"cwd"`
	FleetTools   bool         `json:"fleet_tools"`
	TaskID       string       `json:"task_id,omitempty"`
	TicketID     string       `json:"ticket_id,omitempty"`
	ProjectID    string       `json:"project_id,omitempty"`
	RepoID       string       `json:"repo_id,omitempty"`
	Branch       string       `json:"branch,omitempty"`
	UseWorktree  *bool        `json:"use_worktree,omitzero"`
	NewTask      *NewTaskSpec `json:"new_task,omitzero"`
	Provider     string       `json:"provider"` // api backend only
}

// createChat creates a chat session. Agent chats fill worker, agent, account,
// model, effort and approval mode from the reported capabilities.
func (s *Server) createChat(ctx context.Context, body createChatRequest) (store.ChatSession, error) {
	chatSID, err := s.store.NewSID(ctx, ids.Chat)
	if err != nil {
		return store.ChatSession{}, err
	}
	now := time.Now().UTC()
	cs := store.ChatSession{
		ID:        ids.UUID(),
		SID:       chatSID,
		Title:     strings.TrimSpace(body.Title),
		CreatedAt: now,
		UpdatedAt: now,
	}
	var createdTicket *store.Ticket
	wrapErr := func(err error) error {
		if createdTicket != nil {
			return &NewTaskDispatchError{Ticket: *createdTicket, Err: err}
		}
		return err
	}
	switch strings.ToLower(strings.TrimSpace(body.Backend)) {
	case store.ChatBackendAPI:
		cs.Backend = store.ChatBackendAPI
		s.cfgMu.RLock()
		cs.Provider, cs.Model = s.cfg.Executor.Provider, effectiveModel(s.cfg.Executor)
		s.cfgMu.RUnlock()
		if v := strings.TrimSpace(body.Provider); v != "" {
			cs.Provider = v
		}
		if v := strings.TrimSpace(body.Model); v != "" {
			cs.Model = v
		}
		if cs.Title == "" {
			cs.Title = "Executor Session"
		}
		cs.TaskID = resolveRef(ctx, s.store, ids.Task, strings.TrimSpace(body.TaskID))
		cs.TicketID = resolveRef(ctx, s.store, ids.Ticket, strings.TrimSpace(body.TicketID))
	case "", store.ChatBackendAgent:
		cs.Backend = store.ChatBackendAgent
		if body.NewTask != nil {
			tk, _, _, err := s.service.createNewTaskTicket(ctx, body.ProjectID, body.RepoID, body.TicketID, body.Branch, body.UseWorktree, body.NewTask)
			if err != nil {
				return cs, err
			}
			createdTicket = &tk
			cs.TicketID = tk.ID
			if cs.Title == "" {
				cs.Title = tk.Title
			}
		}
		cs.WorkerID = resolveRef(ctx, s.store, ids.Machine, body.WorkerID)
		cs.Agent = strings.TrimSpace(body.Agent)
		cs.AccountID = strings.TrimSpace(body.AccountID)
		cs.Model = strings.TrimSpace(body.Model)
		cs.Effort = strings.TrimSpace(body.Effort)
		cs.ApprovalMode = strings.TrimSpace(body.ApprovalMode)
		cs.Cwd = strings.TrimSpace(body.Cwd)
		cs.FleetTools = body.FleetTools
		cs.TaskID = resolveRef(ctx, s.store, ids.Task, strings.TrimSpace(body.TaskID))
		if cs.TicketID == "" {
			cs.TicketID = resolveRef(ctx, s.store, ids.Ticket, strings.TrimSpace(body.TicketID))
		}
		cs.Status = "idle"
		// An Executor chat runs where Settings → Executor says (SYR-CNMDK).
		if cs.FleetTools {
			if host, _ := s.hub.executorHost(ctx); host != "" && host != cs.WorkerID {
				if _, ok := s.hub.lookupAccount(ctx, host, cs.Agent, cs.AccountID); !ok {
					cs.AccountID = "" // not on that machine: its best account for the agent
				}
				cs.WorkerID = host
			}
		}
		if cs.WorkerID != "" {
			if _, err := s.store.GetWorker(ctx, cs.WorkerID); err != nil {
				return cs, wrapErr(errInvalidSettings{errors.New("unknown worker_id " + cs.WorkerID)})
			}
		}
		s.hub.resolveChatTarget(ctx, &cs)
		if cs.Cwd == "" {
			cs.Cwd = "~"
		}
		if cs.Title == "" && cs.TicketID != "" {
			if tk, err := s.store.GetTicket(ctx, cs.TicketID); err == nil {
				cs.Title = strings.TrimSpace(tk.Title)
			}
		}
		if cs.Title == "" {
			cs.Title = "New chat"
			if cs.FleetTools {
				cs.Title = "Executor"
			}
		}
	default:
		return cs, errInvalidSettings{errors.New(`backend must be "agent" or "api"`)}
	}
	projID, err := s.hub.resolveChatProjectID(ctx, body.ProjectID, cs.TicketID, cs.TaskID, cs.ForkOf, body.RepoID, cs.WorkerID, cs.Cwd)
	if err != nil {
		return cs, wrapErr(err)
	}
	cs.ProjectID = projID
	if cs.Origin == "" {
		cs.Origin = store.ChatOriginDirect
	}
	// A new chat is told about fleet events from now on (recent_events has the past).
	s.hub.initNotesCursor(ctx, &cs)
	if err := s.store.CreateChatSession(ctx, cs); err != nil {
		return cs, wrapErr(err)
	}
	// Other browsers (and tabs) learn about chats created elsewhere, e.g. by the CLI,
	// the executor or another tab.
	s.hub.broadcastFleetUpdate("chat_session", cs)
	return cs, nil
}

func (s *Server) handleCreateChatSession(w http.ResponseWriter, r *http.Request) {
	var body createChatRequest
	if requestHasBody(r) && !decodeJSONBody(w, r, &body, true) {
		return
	}
	cs, err := s.createChat(r.Context(), body)
	if err != nil {
		if nde := (*NewTaskDispatchError)(nil); errors.As(err, &nde) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "ticket_id": nde.Ticket.ID, "ticket_sid": nde.Ticket.SID})
			return
		}
		if errors.Is(err, store.ErrInvalidWork) || errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeSettingsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, cs)
}

// ensureExecutorChat returns the default executor chat, creating it as an
// agent chat with fleet tools on the default worker and account.
func (s *Server) ensureExecutorChat(ctx context.Context) (store.ChatSession, error) {
	s.orchChatMu.Lock()
	defer s.orchChatMu.Unlock()
	saved, _ := s.store.GetAllSettings(ctx)
	if id := saved[executorChatSetting]; id != "" {
		if cs, err := s.store.GetChatSession(ctx, id); err == nil {
			if cs.Backend == store.ChatBackendAgent && (cs.WorkerID == "" || cs.Agent == "") {
				s.hub.resolveChatTarget(ctx, &cs)
				if cs.WorkerID != "" {
					_ = s.store.UpdateChatSession(ctx, cs)
				}
			}
			return cs, nil
		}
	}
	cs, err := s.createChat(ctx, createChatRequest{Title: "Executor", FleetTools: true})
	if err != nil {
		return cs, err
	}
	if err := s.store.SetSettings(ctx, map[string]string{executorChatSetting: cs.ID}); err != nil {
		return cs, err
	}
	return cs, nil
}

func (s *Server) handleEnsureExecutorChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.ensureExecutorChat(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.GetChatSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeChatError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

// handleRenameChatSession serves PATCH /api/chats/{id} and the legacy
// PATCH /api/chat/sessions/{id}: title plus agent chat settings.
func (s *Server) handleRenameChatSession(w http.ResponseWriter, r *http.Request) {
	var p ChatSettingsPatch
	if !decodeJSON(w, r, &p) {
		return
	}
	if p.empty() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to update"})
		return
	}
	cs, err := s.hub.updateChatSettings(r.Context(), r.PathValue("id"), p)
	if err != nil {
		if errors.Is(err, errEmptyTitle) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title is required"})
			return
		}
		if errors.Is(err, errInvalidProject) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeChatError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate("chat_session", cs)
	writeJSON(w, http.StatusOK, cs)
}

func (s *Server) handleDeleteChatSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cs, _ := s.store.GetChatSession(r.Context(), id)
	if err := s.store.DeleteChatSession(r.Context(), id); err != nil {
		writeChatError(w, err)
		return
	}
	// The row (and its token hash) is gone; drop the in-memory token, end any
	// pending ask_user and close the engine.
	s.hub.forgetChat(id, cs.WorkerID)
	s.hub.broadcastFleetUpdate("chat_session_deleted", id)
	s.hub.forgetActivity("chat:" + id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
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
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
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
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]jsontext.Value, 0, len(evs))
	last := after
	for _, e := range evs {
		out = append(out, jsontext.Value(e.JSON))
		last = e.Seq
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": cs, "events": out, "last_seq": last, "offset": offset, "history": span})
}

func (s *Server) handleListAgentAccounts(w http.ResponseWriter, r *http.Request) {
	views, err := s.hub.agentAccountViews(r.Context(), strings.TrimSpace(r.URL.Query().Get("worker_id")))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": views})
}

func (s *Server) handleRefreshAgentAccounts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID  string `json:"worker_id"`
		AccountID string `json:"account_id"`
		Usage     string `json:"usage"` // "auto" | "now" (setup-token Claude accounts)
	}
	if requestHasBody(r) && !decodeJSON(w, r, &body) {
		return
	}
	if body.Usage != "" && body.Usage != "auto" && body.Usage != "now" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "usage must be auto or now"})
		return
	}
	ids, err := s.hub.RefreshAgentCapabilities(strings.TrimSpace(body.WorkerID), strings.TrimSpace(body.AccountID), body.Usage)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "workers": ids})
}

func writeChatError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "chat session not found"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// --- per-chat MCP endpoint ---------------------------------------------------------

// bearerToken extracts an Authorization: Bearer token.
func bearerToken(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		return strings.TrimSpace(v[7:])
	}
	return ""
}

// serveRelayedChatMCP serves a chat's Streamable HTTP MCP server for a request
// syred relayed over workerID's link (SYR-DTN92). It is authenticated by that chat's
// bearer token (never a browser cookie), and only the link of the machine the chat runs
// on reaches it: a token presented through another machine's link is refused. The hub
// serves no per-chat MCP over HTTP.
func (s *Server) serveRelayedChatMCP(w http.ResponseWriter, r *http.Request, workerID string) {
	cs, ok := s.hub.verifyChatToken(r.Context(), r.PathValue("id"), bearerToken(r))
	if !ok || workerID == "" || cs.WorkerID != workerID {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	user := "agent-chat:" + cs.ID
	source := auditSourceMCP
	if cs.FleetTools {
		user, source = "executor", auditSourceExecutor
	}
	r = r.WithContext(withChatOrigin(withAuditActor(r.Context(), user, source), cs.ID, cs.FleetTools))
	s.hub.chatMCPHandler(cs).ServeHTTP(w, r)
}

// chatMCPHandler returns the chat's cached MCP handler: ask_user always, ticket tools
// when the session is working on a ticket, and fleet tools only when fleet_tools is set.
func (h *Hub) chatMCPHandler(cs store.ChatSession) http.Handler {
	ticketID := h.chatTicketID(context.Background(), cs)
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.mcp != nil && rt.mcpFleet == cs.FleetTools && rt.mcpTicketID == ticketID {
		return rt.mcp
	}
	var srv *mcp.Server
	var control HumanControlBackend
	if cs.FleetTools && h.chatFleetBackend != nil {
		srv = newMCPServer(h.chatFleetBackend, h.version, nil, h.chatConfirm(cs.ID))
		control, _ = h.chatFleetBackend.(HumanControlBackend)
	} else {
		v := h.version
		if v == "" {
			v = "1.0.0"
		}
		srv = mcp.NewServer(&mcp.Implementation{Name: "syre", Version: v}, nil)
	}
	chatID := cs.ID
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ask_user",
		Description: askUserDescription,
		InputSchema: askUserSchema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in askUserInput) (*mcp.CallToolResult, any, error) {
		ans, err := h.askUser(ctx, chatID, in)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ans}}}, nil, nil
	})
	if ticketID != "" {
		h.addChatTicketTools(srv, cs)
	}
	if cs.FleetTools {
		mcp.AddTool(srv, &mcp.Tool{
			Name: "answer_question",
			Description: "Decide a question the user delegated to you (\"Let the executor decide\"): give the option you choose (label or number) " +
				"or a text answer, and a rationale the user sees as the receipt. Only for questions Syre handed to you.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in answerQuestionInput) (*mcp.CallToolResult, any, error) {
			res, err := h.decideDelegated(ctx, chatID, in)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
		})
	}
	h.addChatControlTools(srv, cs, control)
	if rt.mcpSrv != nil {
		closeMCPServerSessions(rt.mcpSrv)
	}
	rt.mcpSrv = srv
	rt.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	rt.mcpFleet = cs.FleetTools
	rt.mcpTicketID = ticketID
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
