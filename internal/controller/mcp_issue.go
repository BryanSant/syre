package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type issueGetInput struct {
	IssueID string `json:"issue_id,omitempty" jsonschema:"Optional issue id or sid; if provided it must match this session's own issue"`
	View    string `json:"view,omitempty" jsonschema:"packet (default); diff: the issue's change as the hub holds it, since the last review verdict; file: a file at the change's end"`
	Path    string `json:"path,omitempty" jsonschema:"diff: only this file; file: the file (required)"`
	Repo    string `json:"repo,omitempty" jsonschema:"The repo, when the change is in several"`
	Since   string `json:"since,omitempty" jsonschema:"diff: verdict (default) or base (the whole change)"`
}

type issueCheckInput struct {
	IssueID string `json:"issue_id,omitempty" jsonschema:"Optional issue id or sid; if provided it must match this session's own issue"`
	Index   *int   `json:"index,omitzero" jsonschema:"0-based index of the acceptance item to mark done"`
	Text    string `json:"text,omitempty" jsonschema:"Text (exact or unique case-insensitive substring) of the acceptance item to mark done"`
}

type issueCommentInput struct {
	IssueID    string `json:"issue_id,omitempty" jsonschema:"Optional issue id or sid; if provided it must match this session's own issue"`
	Type       string `json:"type,omitempty" jsonschema:"Comment type: note, progress (default; short, <= 500 chars), or decision (pinned in digests)"`
	Body       string `json:"body" jsonschema:"Markdown comment body"`
	Supersedes string `json:"supersedes,omitempty" jsonschema:"Optional comment ID that this decision/comment supersedes"`
}

type issueFollowupInput struct {
	IssueID string `json:"issue_id,omitempty" jsonschema:"Optional issue id or sid; if provided it must match this session's own issue"`
	Title   string `json:"title" jsonschema:"Short title for the proposed follow-up issue"`
	Why     string `json:"why,omitempty" jsonschema:"Why this follow-up is needed (evidence or risk)"`
	Scope   string `json:"scope,omitempty" jsonschema:"Affected repo, package, or component"`
}

// chatIssueID returns the issue ID a chat session is working on (via cs.TaskID -> task.IssueID,
// or cs.IssueID directly), or "" when the session is not working on an issue.
func (h *Hub) chatIssueID(ctx context.Context, cs store.ChatSession) string {
	if cs.TaskID != "" {
		if t, err := h.store.GetTask(ctx, cs.TaskID); err == nil && t.IssueID != "" {
			return t.IssueID
		}
	}
	return strings.TrimSpace(cs.IssueID)
}

// sessionIssueScope resolves the issue and (if available) task owned by chatID.
// Rejects if the session is not working on an issue or if requestedIssue names a different issue.
func (h *Hub) sessionIssueScope(ctx context.Context, chatID, requestedIssue string) (store.ChatSession, store.Issue, *store.Task, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return store.ChatSession{}, store.Issue{}, nil, fmt.Errorf("session not found")
	}
	var task *store.Task
	issueID := ""
	if cs.TaskID != "" {
		t, err := h.store.GetTask(ctx, cs.TaskID)
		if err != nil {
			return cs, store.Issue{}, nil, fmt.Errorf("session task not found")
		}
		task = &t
		issueID = strings.TrimSpace(t.IssueID)
	}
	if issueID == "" {
		issueID = strings.TrimSpace(cs.IssueID)
	}
	if issueID == "" {
		return cs, store.Issue{}, task, errors.New("session is not working on an issue")
	}
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return cs, store.Issue{}, task, fmt.Errorf("issue not found: %w", err)
	}
	if req := strings.TrimSpace(requestedIssue); req != "" {
		if !store.IssueMatchesRef(tk, req) {
			return cs, store.Issue{}, task, fmt.Errorf("access denied: session is scoped to issue %s, cannot access %q", store.IssueRef(tk), req)
		}
	}
	if task == nil && tk.Lease != nil && tk.Lease.TaskID != "" {
		if t, err := h.store.GetTask(ctx, tk.Lease.TaskID); err == nil {
			task = &t
		}
	}
	return cs, tk, task, nil
}

// addChatIssueTools registers the agent-facing issue tools (issue_get, issue_check,
// issue_comment, issue_followup) scoped strictly to cs's own issue.
func (h *Hub) addChatIssueTools(srv *mcp.Server, cs store.ChatSession) {
	chatID := cs.ID
	t := chatIssueTools{h: h, chatID: chatID}

	mcp.AddTool(srv, &mcp.Tool{
		Name: "issue_get",
		Description: "Return the compiled dispatch packet for this session's issue (objective, unchecked acceptance items, contracts, repos, the gate's verify line); " +
			"view=diff or view=file reads the issue's change from the hub (a reviewer's reads).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.get)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "issue_check",
		Description: "Mark an acceptance item on this session's issue as done, selected by 0-based index or matching text.",
	}, t.check)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "issue_comment",
		Description: "Post a typed comment on this session's issue: note, progress (short, <= 500 chars), or decision (pinned in digests and propagated to dependent issues).",
	}, t.comment)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "issue_followup",
		Description: "Record an out-of-scope finding as a proposed follow-up issue (title, why, scope). It is merged into this task's post-run digest followups.",
	}, t.followup)

	// Managed fleet sessions also get read-only project issue discovery and the ephemeral
	// agent-coordination signal sub-channel (writes remain scoped to their leased issue).
	var allowedProjects []string
	if cs.ProjectID != "" {
		allowedProjects = []string{cs.ProjectID}
	}
	scopedOpts := IssueMCPOptions{
		DefaultActor:    cs.SID,
		ScopedIssueID:   h.chatIssueID(context.Background(), cs),
		AllowedProjects: allowedProjects,
		IncludeSignals:  true,
	}
	h.AddSignalTools(srv, scopedOpts)
	h.addManagedReadOnlyIssueTools(srv, scopedOpts)
	h.addCodeBlameTool(srv, chatID, allowedProjects)
}

// chatIssueTools are the issue tools of one chat, each scoped to the chat's issue.
type chatIssueTools struct {
	h      *Hub
	chatID string
}

// get returns the compiled dispatch packet for the chat's issue, or with
// view=diff or view=file the issue's change as the review domain reads it.
func (t chatIssueTools) get(ctx context.Context, _ *mcp.CallToolRequest, in issueGetInput) (*mcp.CallToolResult, any, error) {
	curCS, tk, task, err := t.h.sessionIssueScope(ctx, t.chatID, in.IssueID)
	if err != nil {
		return nil, nil, err
	}
	if view := strings.TrimSpace(in.View); view != "" && view != "packet" {
		if t.h.mods.reviews == nil {
			return nil, nil, errors.New("this hub keeps no review state")
		}
		text, err := t.h.mods.reviews.Read(ctx, review.ReadRequest{Issue: tk.ID, View: review.ReadView(view), Repo: in.Repo, Path: in.Path,
			Base: strings.EqualFold(strings.TrimSpace(in.Since), "base")})
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	}
	opts := PacketOptions{WorkerID: curCS.WorkerID}
	if task != nil {
		if task.WorkerID != "" {
			opts.WorkerID = task.WorkerID
		}
		opts.Checkouts = task.Checkouts
	}
	pkt, err := t.h.CompileDispatchPacket(ctx, tk.ID, opts)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: pkt.Text()}},
	}, nil, nil
}

// check marks one acceptance item of the chat's issue done and records the check.
func (t chatIssueTools) check(ctx context.Context, _ *mcp.CallToolRequest, in issueCheckInput) (*mcp.CallToolResult, any, error) {
	_, tk, _, err := t.h.sessionIssueScope(ctx, t.chatID, in.IssueID)
	if err != nil {
		return nil, nil, err
	}
	idx, err := matchAcceptanceIndex(tk.Acceptance, in.Index, in.Text)
	if err != nil {
		return nil, nil, err
	}
	tk.Acceptance[idx].Done = true
	updated, err := t.h.store.UpdateIssue(ctx, tk)
	if err != nil {
		return nil, nil, err
	}
	t.h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	remaining := 0
	for _, item := range updated.Acceptance {
		if !item.Done {
			remaining++
		}
	}
	t.h.appendIssueEvent(ctx, updated.ID, IssueCaller{Actor: "agent/syre", SessionID: t.chatID}, store.IssueEventChecked, map[string]any{
		"index": idx, "done": true, "remaining": remaining,
	})
	return fleetapi.JSONToolResult(map[string]any{
		"ok":        true,
		"issue_sid": updated.SID,
		"issue_ref": store.IssueRef(updated),
		"index":     idx,
		"text":      updated.Acceptance[idx].Text,
		"done":      true,
		"remaining": remaining,
	})
}

// comment posts a typed comment on the chat's issue.
func (t chatIssueTools) comment(ctx context.Context, _ *mcp.CallToolRequest, in issueCommentInput) (*mcp.CallToolResult, any, error) {
	curCS, tk, _, err := t.h.sessionIssueScope(ctx, t.chatID, in.IssueID)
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
		maxChars = store.MaxIssueCommentChars
	}
	if utf8.RuneCountInString(body) > maxChars {
		return nil, nil, fmt.Errorf("comment text exceeds %d characters", maxChars)
	}
	created, err := t.h.store.CreateIssueComment(ctx, store.IssueComment{
		IssueID:    tk.ID,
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
	t.h.appendIssueEvent(ctx, tk.ID, IssueCaller{Actor: curCS.SID, SessionID: curCS.ID}, store.IssueEventCommented, map[string]any{
		"comment_id": created.ID, "kind": created.Kind,
	})
	t.h.questions.IssueCommented(ctx, tk.ID)
	return fleetapi.JSONToolResult(map[string]any{
		"ok":        true,
		"issue_sid": tk.SID,
		"comment":   created,
	})
}

// followup records an out-of-scope finding as a proposed follow-up on the chat's
// task.
func (t chatIssueTools) followup(ctx context.Context, _ *mcp.CallToolRequest, in issueFollowupInput) (*mcp.CallToolResult, any, error) {
	_, tk, task, err := t.h.sessionIssueScope(ctx, t.chatID, in.IssueID)
	if err != nil {
		return nil, nil, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, nil, errors.New("title is required")
	}
	if task == nil {
		if tasks, lErr := t.h.store.ListTasksByIssue(ctx, tk.ID); lErr == nil && len(tasks) > 0 {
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
	all, err := t.h.store.AppendTaskFollowup(ctx, task.ID, f)
	if err != nil {
		return nil, nil, err
	}
	return fleetapi.JSONToolResult(map[string]any{
		"ok":        true,
		"issue_sid": tk.SID,
		"issue_ref": store.IssueRef(tk),
		"task_sid":  task.SID,
		"followup":  f,
		"count":     len(all),
	})
}

func (h *Hub) addManagedReadOnlyIssueTools(srv *mcp.Server, opts IssueMCPOptions) {
	srv.AddTool(&mcp.Tool{
		Name:        "issue_search",
		Description: "Search issues in this project to read upstream decisions or sibling work (read-only).",
		InputSchema: tsObj(issueSchemaObj{
			"query": tsStr("filter query, e.g. `kind:bug status:done epic:I7QK3M`"),
			"limit": issueSchemaObj{"type": "integer", "description": "max results (default 20)"},
		}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in IssueSearchIn
		if err := decodeIssueArgs(req.Params.Arguments, &in); err != nil {
			return issueErrResult(err), nil
		}
		out, err := h.IssueSearch(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return issueErrResult(err), nil
		}
		return issueTextResult(renderIssueSearch(out), out), nil
	})

	srv.AddTool(&mcp.Tool{
		Name:        "issue_tree",
		Description: "Inspect an initiative or epic hierarchy with progress rollups (read-only).",
		InputSchema: tsObj(issueSchemaObj{
			"id":          tsStr("initiative or epic ref"),
			"hide_closed": issueSchemaObj{"type": "boolean"},
		}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in IssueTreeIn
		if err := decodeIssueArgs(req.Params.Arguments, &in); err != nil {
			return issueErrResult(err), nil
		}
		out, err := h.IssueTree(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return issueErrResult(err), nil
		}
		return issueTextResult(renderIssueTree(out), out), nil
	})
}

// addReadOnlyContextTools registers read-only issue and signal inspection tools for
// side-conversation question answerers (no ask_user, no mutations).
func (h *Hub) addReadOnlyContextTools(srv *mcp.Server, opts IssueMCPOptions) {
	srv.AddTool(&mcp.Tool{
		Name:        "issue_get",
		Description: "Read an issue's details, upstream blocker decisions, and comment digest (read-only).",
		InputSchema: tsObj(issueSchemaObj{
			"id":      tsStr("issue ID, SID, or ID-slug reference"),
			"include": issueSchemaObj{"type": "array", "items": tsEnum("", []string{"comments", "children"})},
		}, "id"),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in IssueGetIn
		if err := decodeIssueArgs(req.Params.Arguments, &in); err != nil {
			return issueErrResult(err), nil
		}
		out, err := h.IssueGet(ctx, callerFromMCPRequest(req, opts), in)
		if err != nil {
			return issueErrResult(err), nil
		}
		return issueTextResult(renderIssueDetail(out, issueDetailOptions{Untrusted: true}), out), nil
	})
	h.addManagedReadOnlyIssueTools(srv, opts)
	srv.AddTool(&mcp.Tool{
		Name:        "signal_read",
		Description: "Read recent ephemeral coordination signals on an issue or epic (read-only).",
		InputSchema: tsObj(issueSchemaObj{
			"scope":     tsStr("issue or epic reference"),
			"since_seq": issueSchemaObj{"type": "integer"},
			"limit":     issueSchemaObj{"type": "integer"},
		}, "scope"),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct {
			Scope    string `json:"scope"`
			SinceSeq int64  `json:"since_seq"`
			Limit    int    `json:"limit"`
		}
		if err := decodeIssueArgs(req.Params.Arguments, &in); err != nil {
			return issueErrResult(err), nil
		}
		sigs, nextSeq, tk, err := h.SignalRead(ctx, callerFromMCPRequest(req, opts), in.Scope, in.SinceSeq, in.Limit, false, 0)
		if err != nil {
			return issueErrResult(err), nil
		}
		ref := store.IssueRef(tk)
		return issueTextResult(renderSignals(ref, sigs, nextSeq), issueSchemaObj{
			"scope": ref, "next_seq": nextSeq, "signals": sigs,
		}), nil
	})
}

func matchAcceptanceIndex(items []store.AcceptanceItem, index *int, text string) (int, error) {
	if len(items) == 0 {
		return -1, errors.New("issue has no acceptance items")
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
	title := textutil.OneLine(f.Title)
	why := textutil.OneLine(f.Why)
	scope := textutil.OneLine(f.Scope)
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

// mergeTaskFollowupsIntoDigest appends any issue_followup entries recorded on the task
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
