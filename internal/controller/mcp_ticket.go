package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type ticketGetInput struct {
	TicketID string `json:"ticket_id,omitempty" jsonschema:"Optional ticket id or sid; if provided it must match this session's own ticket"`
}

type ticketCheckInput struct {
	TicketID string `json:"ticket_id,omitempty" jsonschema:"Optional ticket id or sid; if provided it must match this session's own ticket"`
	Index    *int   `json:"index,omitzero" jsonschema:"0-based index of the acceptance item to mark done"`
	Text     string `json:"text,omitempty" jsonschema:"Text (exact or unique case-insensitive substring) of the acceptance item to mark done"`
}

type ticketCommentInput struct {
	TicketID   string `json:"ticket_id,omitempty" jsonschema:"Optional ticket id or sid; if provided it must match this session's own ticket"`
	Type       string `json:"type,omitempty" jsonschema:"Comment type: note, progress (default; short, <= 500 chars), or decision (pinned in digests)"`
	Body       string `json:"body" jsonschema:"Markdown comment body"`
	Supersedes string `json:"supersedes,omitempty" jsonschema:"Optional comment ID that this decision/comment supersedes"`
}

type ticketFollowupInput struct {
	TicketID string `json:"ticket_id,omitempty" jsonschema:"Optional ticket id or sid; if provided it must match this session's own ticket"`
	Title    string `json:"title" jsonschema:"Short title for the proposed follow-up ticket"`
	Why      string `json:"why,omitempty" jsonschema:"Why this follow-up is needed (evidence or risk)"`
	Scope    string `json:"scope,omitempty" jsonschema:"Affected repo, package, or component"`
}

// chatTicketID returns the ticket ID a chat session is working on (via cs.TaskID -> task.TicketID,
// or cs.TicketID directly), or "" when the session is not working on a ticket.
func (h *Hub) chatTicketID(ctx context.Context, cs store.ChatSession) string {
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil && t.TicketID != "" {
			return t.TicketID
		}
	}
	return strings.TrimSpace(cs.TicketID)
}

// sessionTicketScope resolves the ticket and (if available) task owned by chatID.
// Rejects if the session is not working on a ticket or if requestedTicket names a different ticket.
func (h *Hub) sessionTicketScope(ctx context.Context, chatID, requestedTicket string) (store.ChatSession, store.Ticket, *store.Task, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return store.ChatSession{}, store.Ticket{}, nil, fmt.Errorf("session not found")
	}
	var task *store.Task
	ticketID := ""
	if cs.TaskID != "" {
		t, err := h.store.GetTask(ctx, cs.TaskID)
		if err != nil {
			return cs, store.Ticket{}, nil, fmt.Errorf("session task not found")
		}
		task = &t
		ticketID = strings.TrimSpace(t.TicketID)
	}
	if ticketID == "" {
		ticketID = strings.TrimSpace(cs.TicketID)
	}
	if ticketID == "" {
		return cs, store.Ticket{}, task, errors.New("session is not working on a ticket")
	}
	tk, err := h.store.GetTicket(ctx, ticketID)
	if err != nil {
		return cs, store.Ticket{}, task, fmt.Errorf("ticket not found: %w", err)
	}
	if req := strings.TrimSpace(requestedTicket); req != "" {
		base := store.ParseTicketRefID(req)
		matches := req == tk.ID ||
			strings.EqualFold(base, tk.SID) ||
			strings.EqualFold(req, store.TicketRef(tk)) ||
			(tk.ExternalID != "" && (strings.EqualFold(req, tk.ExternalID) || strings.HasPrefix(strings.ToLower(req), strings.ToLower(tk.ExternalID)+"-")))
		if !matches {
			return cs, store.Ticket{}, task, fmt.Errorf("access denied: session is scoped to ticket %s, cannot access %q", store.TicketRef(tk), req)
		}
	}
	if task == nil && tk.Lease != nil && tk.Lease.TaskID != "" {
		if t, err := h.store.GetTask(ctx, tk.Lease.TaskID); err == nil {
			task = &t
		}
	}
	return cs, tk, task, nil
}

// addChatTicketTools registers the agent-facing ticket tools (ticket_get, ticket_check,
// ticket_comment, ticket_followup) scoped strictly to cs's own ticket.
func (h *Hub) addChatTicketTools(srv *mcp.Server, cs store.ChatSession) {
	chatID := cs.ID

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ticket_get",
		Description: "Return the compiled dispatch packet for this session's ticket (objective, unchecked acceptance items, contracts, repos, verify command).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ticketGetInput) (*mcp.CallToolResult, any, error) {
		curCS, tk, task, err := h.sessionTicketScope(ctx, chatID, in.TicketID)
		if err != nil {
			return nil, nil, err
		}
		opts := PacketOptions{WorkerID: curCS.WorkerID}
		if task != nil {
			if task.WorkerID != "" {
				opts.WorkerID = task.WorkerID
			}
			opts.Worktrees = task.Worktrees
		}
		pkt, err := h.CompileDispatchPacket(ctx, tk.ID, opts)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: pkt.Text()}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ticket_check",
		Description: "Mark an acceptance item on this session's ticket as done, selected by 0-based index or matching text.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ticketCheckInput) (*mcp.CallToolResult, any, error) {
		_, tk, _, err := h.sessionTicketScope(ctx, chatID, in.TicketID)
		if err != nil {
			return nil, nil, err
		}
		idx, err := matchAcceptanceIndex(tk.Acceptance, in.Index, in.Text)
		if err != nil {
			return nil, nil, err
		}
		tk.Acceptance[idx].Done = true
		updated, err := h.store.UpdateTicket(ctx, tk)
		if err != nil {
			return nil, nil, err
		}
		h.broadcastFleetUpdate("ticket", updated)
		remaining := 0
		for _, item := range updated.Acceptance {
			if !item.Done {
				remaining++
			}
		}
		h.appendTicketEvent(ctx, updated.ID, TicketCaller{Actor: "agent/syre", SessionID: chatID}, store.TicketEventChecked, map[string]any{
			"index": idx, "done": true, "remaining": remaining,
		})
		return jsonToolResult(map[string]any{
			"ok":         true,
			"ticket_sid": updated.SID,
			"ticket_ref": store.TicketRef(updated),
			"index":      idx,
			"text":       updated.Acceptance[idx].Text,
			"done":       true,
			"remaining":  remaining,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ticket_comment",
		Description: "Post a typed comment on this session's ticket: note, progress (short, <= 500 chars), or decision (pinned in digests and propagated to dependent tickets).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ticketCommentInput) (*mcp.CallToolResult, any, error) {
		curCS, tk, _, err := h.sessionTicketScope(ctx, chatID, in.TicketID)
		if err != nil {
			return nil, nil, err
		}
		body := strings.TrimSpace(in.Body)
		if body == "" {
			return nil, nil, errors.New("body is required")
		}
		kind := strings.ToLower(strings.TrimSpace(in.Type))
		if kind == "" {
			kind = store.CommentKindProgress
		}
		if !store.ValidCommentKind(kind) {
			return nil, nil, fmt.Errorf("unknown comment type %q", kind)
		}
		maxChars := store.MaxTypedCommentChars
		if kind == store.CommentKindProgress {
			maxChars = store.MaxTicketCommentChars
		}
		if utf8.RuneCountInString(body) > maxChars {
			return nil, nil, fmt.Errorf("comment text exceeds %d characters", maxChars)
		}
		created, err := h.store.CreateTicketComment(ctx, store.TicketComment{
			TicketID:   tk.ID,
			Kind:       kind,
			Author:     curCS.SID,
			SessionID:  curCS.ID,
			Supersedes: strings.TrimSpace(in.Supersedes),
			Body:       body,
			CreatedAt:  time.Now().UTC(),
		})
		if err != nil {
			return nil, nil, err
		}
		h.appendTicketEvent(ctx, tk.ID, TicketCaller{Actor: curCS.SID, SessionID: curCS.ID}, store.TicketEventCommented, map[string]any{
			"comment_id": created.ID, "kind": created.Kind,
		})
		h.ticketCommented(ctx, tk.ID)
		return jsonToolResult(map[string]any{
			"ok":         true,
			"ticket_sid": tk.SID,
			"comment":    created,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ticket_followup",
		Description: "Record an out-of-scope finding as a proposed follow-up ticket (title, why, scope). It is merged into this task's post-run digest followups.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ticketFollowupInput) (*mcp.CallToolResult, any, error) {
		_, tk, task, err := h.sessionTicketScope(ctx, chatID, in.TicketID)
		if err != nil {
			return nil, nil, err
		}
		title := strings.TrimSpace(in.Title)
		if title == "" {
			return nil, nil, errors.New("title is required")
		}
		if task == nil {
			if tasks, lErr := h.store.ListTasksByTicket(ctx, tk.ID); lErr == nil && len(tasks) > 0 {
				t := tasks[0]
				task = &t
			}
		}
		if task == nil {
			return nil, nil, errors.New("no task associated with this session to store followup")
		}
		f := store.TaskFollowup{
			Title:     title,
			Why:       strings.TrimSpace(in.Why),
			Scope:     strings.TrimSpace(in.Scope),
			CreatedAt: time.Now().UTC(),
		}
		all, err := h.store.AppendTaskFollowup(ctx, task.ID, f)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(map[string]any{
			"ok":         true,
			"ticket_sid": tk.SID,
			"ticket_ref": store.TicketRef(tk),
			"task_sid":   task.SID,
			"followup":   f,
			"count":      len(all),
		})
	})

	// Managed fleet sessions also get read-only project ticket discovery and the ephemeral
	// agent-coordination signal sub-channel (writes remain scoped to their leased ticket).
	var allowedProjects []string
	if cs.ProjectID != "" {
		allowedProjects = []string{cs.ProjectID}
	}
	scopedOpts := TicketMCPOptions{
		DefaultActor:    cs.SID,
		ScopedTicketID:  h.chatTicketID(context.Background(), cs),
		AllowedProjects: allowedProjects,
		IncludeSignals:  true,
	}
	h.AddSignalTools(srv, scopedOpts)
	h.addManagedReadOnlyTicketTools(srv, scopedOpts)
}

func (h *Hub) addManagedReadOnlyTicketTools(srv *mcp.Server, opts TicketMCPOptions) {
	srv.AddTool(&mcp.Tool{
		Name:        "ticket_search",
		Description: "Search tickets in this project to read upstream decisions or sibling work (read-only).",
		InputSchema: tsObj(ticketSchemaObj{
			"query": tsStr("filter query, e.g. `kind:bug status:done epic:I7QK3M`"),
			"limit": ticketSchemaObj{"type": "integer", "description": "max results (default 20)"},
		}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in TicketSearchIn
		if err := decodeTicketArgs(req.Params.Arguments, &in); err != nil {
			return ticketErrResult(err), nil
		}
		out, err := h.TicketSearch(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return ticketErrResult(err), nil
		}
		return ticketTextResult(renderTicketSearch(out), out), nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "ticket_tree",
		Description: "Inspect an initiative or epic hierarchy with progress rollups (read-only).",
		InputSchema: tsObj(ticketSchemaObj{
			"id":          tsStr("initiative or epic ref"),
			"hide_closed": ticketSchemaObj{"type": "boolean"},
		}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in TicketTreeIn
		if err := decodeTicketArgs(req.Params.Arguments, &in); err != nil {
			return ticketErrResult(err), nil
		}
		out, err := h.TicketTree(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return ticketErrResult(err), nil
		}
		return ticketTextResult(renderTicketTree(out), out), nil
	})
}

// addReadOnlyContextTools registers read-only ticket and signal inspection tools for
// side-conversation question answerers (no ask_user, no mutations).
func (h *Hub) addReadOnlyContextTools(srv *mcp.Server, opts TicketMCPOptions) {
	srv.AddTool(&mcp.Tool{
		Name:        "ticket_get",
		Description: "Read a ticket's details, upstream blocker decisions, and comment digest (read-only).",
		InputSchema: tsObj(ticketSchemaObj{
			"id":      tsStr("ticket ID, SID, or ID-slug reference"),
			"include": ticketSchemaObj{"type": "array", "items": tsEnum("", []string{"comments", "children"})},
		}, "id"),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in TicketGetIn
		if err := decodeTicketArgs(req.Params.Arguments, &in); err != nil {
			return ticketErrResult(err), nil
		}
		out, err := h.TicketGet(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return ticketErrResult(err), nil
		}
		return ticketTextResult(renderTicketDetail(out, ticketDetailOptions{Untrusted: true}), out), nil
	})
	h.addManagedReadOnlyTicketTools(srv, opts)
	srv.AddTool(&mcp.Tool{
		Name:        "signal_read",
		Description: "Read recent ephemeral coordination signals on a ticket or epic (read-only).",
		InputSchema: tsObj(ticketSchemaObj{
			"scope":     tsStr("ticket or epic reference"),
			"since_seq": ticketSchemaObj{"type": "integer"},
			"limit":     ticketSchemaObj{"type": "integer"},
		}, "scope"),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct {
			Scope    string `json:"scope"`
			SinceSeq int64  `json:"since_seq"`
			Limit    int    `json:"limit"`
		}
		if err := decodeTicketArgs(req.Params.Arguments, &in); err != nil {
			return ticketErrResult(err), nil
		}
		sigs, nextSeq, tk, err := h.SignalRead(ctx, callerFromMCPRequest(req, opts), in.Scope, in.SinceSeq, in.Limit, false, 0)
		if err != nil {
			return ticketErrResult(err), nil
		}
		ref := store.TicketRef(tk)
		return ticketTextResult(renderSignals(ref, sigs, nextSeq), ticketSchemaObj{
			"scope": ref, "next_seq": nextSeq, "signals": sigs,
		}), nil
	})
}

func matchAcceptanceIndex(items []store.AcceptanceItem, index *int, text string) (int, error) {
	if len(items) == 0 {
		return -1, errors.New("ticket has no acceptance items")
	}
	if index != nil {
		idx := *index
		if idx < 0 || idx >= len(items) {
			return -1, fmt.Errorf("acceptance index %d out of range (0..%d)", idx, len(items)-1)
		}
		return idx, nil
	}
	needle := strings.ToLower(strings.TrimSpace(text))
	if needle == "" {
		return -1, errors.New("either index or text is required")
	}
	// 1. Exact case-insensitive match.
	for i, it := range items {
		if strings.ToLower(strings.TrimSpace(it.Text)) == needle {
			return i, nil
		}
	}
	// 2. Substring match (prefer unchecked items when disambiguating).
	var uncheckedMatches, allMatches []int
	for i, it := range items {
		if strings.Contains(strings.ToLower(it.Text), needle) {
			allMatches = append(allMatches, i)
			if !it.Done {
				uncheckedMatches = append(uncheckedMatches, i)
			}
		}
	}
	if len(uncheckedMatches) == 1 {
		return uncheckedMatches[0], nil
	}
	if len(allMatches) == 1 {
		return allMatches[0], nil
	}
	if len(allMatches) > 1 {
		return -1, fmt.Errorf("text %q matched %d acceptance items; specify a more specific text or an index", text, len(allMatches))
	}
	return -1, fmt.Errorf("no acceptance item matches %q", text)
}

func formatTaskFollowup(f store.TaskFollowup) string {
	title := singleLine(f.Title)
	why := singleLine(f.Why)
	scope := singleLine(f.Scope)
	var b strings.Builder
	b.WriteString(title)
	if why != "" {
		if b.Len() > 0 {
			b.WriteString(" — ")
		}
		b.WriteString(why)
	}
	if scope != "" {
		b.WriteString(" [")
		b.WriteString(scope)
		b.WriteByte(']')
	}
	return b.String()
}

// mergeTaskFollowupsIntoDigest appends any ticket_followup entries recorded on the task
// into d.Followups (deduplicating against entries already present).
func mergeTaskFollowupsIntoDigest(d *protocol.RunDigest, followups []store.TaskFollowup) {
	if d == nil || len(followups) == 0 {
		return
	}
	merged := append([]string(nil), d.Followups...)
	for _, f := range followups {
		entry := formatTaskFollowup(f)
		if entry == "" || slices.Contains(merged, entry) {
			continue
		}
		merged = append(merged, entry)
	}
	d.Followups = merged
}
