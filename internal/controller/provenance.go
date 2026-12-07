package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The legacy core's side of the provenance domain (docs/design/provenance.md): the work a
// landed merge delivered (its issue, task, chats, summary and pinned decisions), the
// trailers Syre's commits carry, and the agents' and the Orchestrator's blame lookups
// (code_blame, inspect kind=blame), which format what the domain answers.

// provenanceErr makes a store error the provenance domain's.
func provenanceErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: provenance.ErrNotFound}
	}
	return err
}

// coreProvenanceIssues is provenance.Issues over the hub's issues, tasks and chats.
type coreProvenanceIssues struct{ h *Hub }

func (c coreProvenanceIssues) Work(ctx context.Context, taskID, issueID string) (provenance.Work, error) {
	h := c.h
	var w provenance.Work
	var task *store.Task
	if taskID != "" {
		t, err := h.store.GetTask(ctx, taskID)
		switch {
		case err == nil:
			task = &t
			w.TaskID, w.TaskSID, w.ProjectID, w.MachineID, w.Summary = t.ID, t.SID, t.ProjectID, t.WorkerID, t.Summary
			issueID = cmp.Or(issueID, t.IssueID)
		case !errors.Is(err, store.ErrNotFound):
			return provenance.Work{}, err
		}
	}
	if issueID != "" {
		tk, err := h.store.GetIssue(ctx, issueID)
		switch {
		case err == nil:
			w.IssueID, w.IssueSID, w.IssueTitle, w.ProjectID = tk.ID, tk.SID, tk.Title, cmp.Or(w.ProjectID, tk.ProjectID)
			comments, err := h.store.ListIssueComments(ctx, tk.ID)
			if err != nil {
				return provenance.Work{}, err
			}
			_, decisions, resolution := partitionComments(comments)
			for _, d := range decisions {
				w.Decisions = append(w.Decisions, provenance.Decision{ID: d.ID, Author: d.Author, Body: d.Body, At: d.CreatedAt})
			}
			w.Summary = cmp.Or(strings.TrimSpace(resolution), w.Summary)
			for _, cs := range h.authorChats(ctx, tk.ID) {
				w.Chats = append(w.Chats, cs.ID)
			}
		case !errors.Is(err, store.ErrNotFound):
			return provenance.Work{}, err
		}
	}
	if task != nil && w.IssueID == "" {
		if cs, ok := h.workChat(ctx, *task); ok {
			w.Chats = []string{cs.ID}
		}
	}
	if task == nil && w.IssueID == "" {
		return provenance.Work{}, fmt.Errorf("%w: task %q, issue %q", provenance.ErrNotFound, taskID, issueID)
	}
	return w, nil
}

// coreProvenanceChats is provenance.Chats over the hub's chats.
type coreProvenanceChats struct{ h *Hub }

func (c coreProvenanceChats) Chat(ctx context.Context, ref string) (provenance.ChatInfo, error) {
	cs, err := c.h.store.GetChatSession(ctx, resolveRef(ctx, c.h.store, ids.Chat, strings.TrimSpace(ref)))
	if err != nil {
		return provenance.ChatInfo{}, provenanceErr(fmt.Errorf("chat %s: %w", ref, err))
	}
	return provenance.ChatInfo{ID: cs.ID, SID: cs.SID, Agent: cs.Agent, Model: cs.Model}, nil
}

// Prompts are each turn's first user prompt, from the chat's events (the transcript kinds
// compaction keeps).
func (c coreProvenanceChats) Prompts(ctx context.Context, chatID string) (map[string]string, error) {
	out := map[string]string{}
	var after int64
	for {
		page, err := c.h.store.ListChatEvents(ctx, chatID, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, ce := range page {
			after = ce.Seq
			if ce.Kind != protocol.EventUserMessage || ce.TurnID == "" || out[ce.TurnID] != "" {
				continue
			}
			var ev protocol.AgentChatEvent
			if json.Unmarshal([]byte(ce.JSON), &ev) == nil && strings.TrimSpace(ev.Text) != "" {
				out[ce.TurnID] = ev.Text
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
	}
}

// coreProvenanceRepos is provenance.Repos over the hub's repos.
type coreProvenanceRepos struct{ h *Hub }

func (c coreProvenanceRepos) Repo(ctx context.Context, ref string) (provenance.Repo, error) {
	r, err := c.h.store.GetRepo(ctx, resolveRef(ctx, c.h.store, ids.Repo, ref))
	if err != nil {
		return provenance.Repo{}, provenanceErr(fmt.Errorf("repo %s: %w", ref, err))
	}
	return provenance.Repo{ID: r.ID, Name: r.Name}, nil
}

// reviewComments is provenance.Reviews over the review domain: the inline comments of the
// work a landed merge delivered.
type reviewComments struct{ revs *review.Service }

func (r reviewComments) Comments(ctx context.Context, taskID, issueID string) ([]provenance.ReviewComment, error) {
	all, err := r.revs.Delivered(ctx, taskID, issueID)
	if errors.Is(err, review.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", provenance.ErrNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	out := make([]provenance.ReviewComment, 0, len(all))
	for _, c := range all {
		pc := provenance.ReviewComment{ID: c.ID, SID: c.SID, RepoID: c.RepoID, Path: c.Path, LineStart: c.LineStart, LineEnd: c.LineEnd,
			Commit: c.Commit, Author: c.Author, Body: c.Body, Round: c.SentRound, At: c.CreatedAt}
		switch c.Side {
		case review.SideOld:
			pc.Side = provenance.SideOld
		case review.SideNew:
			pc.Side = provenance.SideNew
		case review.SideFile:
			pc.Side, pc.LineStart, pc.LineEnd = provenance.SideFile, 0, 0
		}
		switch c.Status {
		case review.CommentSent:
			pc.Status = provenance.CommentSent
		case review.CommentOutdated:
			pc.Status = provenance.CommentOutdated
		case review.CommentResolved:
			pc.Status = provenance.CommentResolved
		case review.CommentOpen:
			continue // never left the review
		}
		out = append(out, pc)
	}
	return out, nil
}

// --- trailers ----------------------------------------------------------------------------

// commitMessage is msg with the provenance trailers of t's work (Syre-Issue, Syre-Chat)
// for the commits delivery makes (a direct merge, an auto-commit), unless the repo opted
// out. remoteURL names the repo as delivery does.
func (h *Hub) commitMessage(ctx context.Context, t store.Task, remoteURL, msg string) string {
	prov := h.mods.provenance
	if prov == nil {
		return msg
	}
	issueSID := ""
	if issueID := cmp.Or(t.IssueID, h.taskIssueID(ctx, t.ID)); issueID != "" {
		if tk, err := h.store.GetIssue(ctx, issueID); err == nil {
			issueSID = tk.SID
		}
	}
	chatSID := ""
	if cs, ok := h.workChat(ctx, t); ok {
		chatSID = cs.SID
	}
	return prov.CommitMessage(ctx, h.repoOfRemote(ctx, t, remoteURL), msg, issueSID, chatSID)
}

// taskIssueID is the issue a task worked on ("" none, or no such task).
func (h *Hub) taskIssueID(ctx context.Context, taskID string) string {
	if taskID == "" {
		return ""
	}
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return ""
	}
	return t.IssueID
}

// --- lookups -------------------------------------------------------------------------------

// blameTextCap bounds a rendered blame: under 200 tokens (tokenbudget's four bytes a
// token).
const blameTextCap = 780

// blameLine is one line of a rendered blame; drop orders what goes first when the text is
// over its cap (0: never).
type blameLine struct {
	text string
	drop int
}

// renderBlame is a line's blame in a few lines for an agent: who wrote it, the prompt, the
// summary, the pinned decisions, the review comments on it, where it landed. Over the cap,
// the least telling lines go first (a second review comment and decision, the summary, the
// prompt), whole.
func renderBlame(b provenance.LineBlame) string {
	var lines []blameLine
	add := func(drop int, text string) { lines = append(lines, blameLine{text: text, drop: drop}) }
	head := fmt.Sprintf("%s %s:%d %s", b.Repo, b.Path, b.Line, b.Confidence)
	switch b.Confidence {
	case provenance.ConfidenceFingerprint:
		head += " (probable"
		if b.Match != nil && b.Match.Of > 0 {
			head += fmt.Sprintf(": %d of %d nearby lines agree", b.Match.Context, b.Match.Of)
		}
		head += ")"
	case provenance.ConfidenceTrailer:
		head += " (the commit's trailers)"
	case provenance.ConfidenceExact, provenance.ConfidenceNone:
	}
	add(0, head)
	if m := b.Merge; m != nil {
		var who []string
		if m.IssueSID != "" {
			who = append(who, fmt.Sprintf("issue %s %q", m.IssueSID, provenance.Snip(m.IssueTitle, 60)))
		} else if m.TaskSID != "" {
			who = append(who, "task "+m.TaskSID)
		}
		chat, agent, model := m.ChatSID, m.Agent, m.Model
		if h := b.Hunk; h != nil && h.ChatSID != "" {
			chat, agent, model = h.ChatSID, cmp.Or(h.Agent, agent), cmp.Or(h.Model, model)
		}
		if chat != "" {
			c := "chat " + chat
			if b.Hunk != nil && b.Hunk.Seq > 0 {
				c += " turn " + strconv.Itoa(b.Hunk.Seq)
			}
			who = append(who, c)
		}
		if a := strings.TrimSpace(agent + " " + model); a != "" {
			who = append(who, a)
		}
		add(0, strings.Join(who, ", "))
		if b.Hunk != nil && b.Hunk.Prompt != "" {
			add(4, "prompt: "+provenance.Snip(b.Hunk.Prompt, 120))
		}
		if m.Summary != "" {
			add(5, "summary: "+provenance.Snip(m.Summary, 120))
		}
		for i, d := range m.Decisions {
			if i == 2 {
				add(8, fmt.Sprintf("(+%d more decisions: issue_get %s)", len(m.Decisions)-2, m.IssueSID))
				break
			}
			add(6+i, "decision: "+provenance.Snip(d.Body, 100))
		}
		for i, c := range b.Comments {
			if i == 2 {
				add(9, fmt.Sprintf("(+%d more review comments)", len(b.Comments)-2))
				break
			}
			add(1+6*i, renderReviewComment(c))
		}
		if m.Commit != "" {
			add(2, fmt.Sprintf("landed %s in %s on %s", m.Commit[:min(12, len(m.Commit))], cmp.Or(m.Branch, "its branch"), m.MergedAt.Format("2006-01-02")))
		}
	}
	if b.Note != "" {
		add(3, "note: "+b.Note)
	}
	size := func() int {
		n := len(lines) - 1
		for _, l := range lines {
			n += len(l.text)
		}
		return n
	}
	for size() > blameTextCap {
		worst := -1
		for i, l := range lines {
			if l.drop > 0 && (worst < 0 || l.drop >= lines[worst].drop) {
				worst = i
			}
		}
		if worst < 0 {
			break
		}
		lines = slices.Delete(lines, worst, worst+1)
	}
	texts := make([]string, len(lines))
	for i, l := range lines {
		texts[i] = l.text
	}
	text := strings.Join(texts, "\n")
	if len(text) > blameTextCap {
		cut := blameTextCap
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

// renderReviewComment is one review comment on a blamed line: its round, status, author,
// where it is and the start of its text.
func renderReviewComment(c provenance.ReviewComment) string {
	where := "on the file"
	switch c.Anchor {
	case provenance.AnchorLine:
		where = "on this line"
	case provenance.AnchorHunk:
		where = fmt.Sprintf("on lines %d-%d", c.Start, c.End)
	case provenance.AnchorFile:
	}
	round := ""
	if c.Round > 0 {
		round = " r" + strconv.Itoa(c.Round)
	}
	return fmt.Sprintf("review%s %s by %s %s: %s", round, c.Status, provenance.Snip(c.Author, 24), where, provenance.Snip(c.Body, 90))
}

type codeBlameInput struct {
	Path   string `json:"path" jsonschema:"File path in the repo"`
	Line   int    `json:"line" jsonschema:"1-based line number"`
	Repo   string `json:"repo,omitempty" jsonschema:"Repo name, when the work has several"`
	Commit string `json:"commit,omitempty" jsonschema:"Full commit id to read the line at (default: your latest turn)"`
	Text   string `json:"text,omitempty" jsonschema:"The line's text, if the hub may lack the commit"`
}

const codeBlameDescription = "Why does this line exist? Before changing code you did not write, look up the issue, chat turn, " +
	"decisions and summary that produced a line (read-only; says how sure it is: exact, trailer, fingerprint)."

// addCodeBlameTool registers code_blame for chatID ("" none: the repo's newest merge is
// read) over the repos of projects ("" or none: every project).
func (h *Hub) addCodeBlameTool(srv *mcp.Server, chatID string, projects []string) {
	mcp.AddTool(srv, &mcp.Tool{Name: "code_blame", Description: codeBlameDescription, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, in codeBlameInput) (*mcp.CallToolResult, any, error) {
			prov := h.mods.provenance
			if prov == nil {
				return nil, nil, errors.New("this hub keeps no provenance")
			}
			repo, err := h.blameRepo(ctx, chatID, projects, in.Repo)
			if err != nil {
				return nil, nil, err
			}
			b, err := prov.BlameLine(ctx, provenance.LineQuery{Repo: repo.ID, Path: strings.TrimSpace(in.Path), Line: in.Line,
				Commit: strings.TrimSpace(in.Commit), Chat: chatID, Text: in.Text})
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: renderBlame(b)}}}, nil, nil
		})
}

// blameRepo is the repo a code_blame names: by name, id or sid within projects; none named,
// the chat's issue's only repo (else its project's only repo).
func (h *Hub) blameRepo(ctx context.Context, chatID string, projects []string, ref string) (store.Repo, error) {
	var issueID, projectID string
	if chatID != "" {
		if cs, err := h.store.GetChatSession(ctx, chatID); err == nil {
			issueID, projectID = h.chatIssueID(ctx, cs), cs.ProjectID
		}
	}
	allowed := func(r store.Repo) bool {
		return len(projects) == 0 || slices.ContainsFunc(r.ProjectIDs, func(p string) bool { return slices.Contains(projects, p) })
	}
	if ref = strings.TrimSpace(ref); ref != "" {
		r, err := resolveRepoIn(ctx, h.store, projectID, ref)
		if err != nil || !allowed(r) {
			return store.Repo{}, fmt.Errorf("no repo %q here", ref)
		}
		return r, nil
	}
	var candidates []store.Repo
	if issueID != "" {
		if bindings, err := h.store.ListIssueRepoBindings(ctx, issueID); err == nil {
			for _, b := range bindings {
				if r, err := h.store.GetRepo(ctx, b.RepoID); err == nil {
					candidates = append(candidates, r)
				}
			}
		}
	}
	if len(candidates) == 0 && projectID != "" && projectID != store.DefaultProjectID {
		candidates, _ = h.store.ListRepos(ctx, projectID) //nolint:errcheck // none: the error below says to name one
	}
	candidates = slices.DeleteFunc(candidates, func(r store.Repo) bool { return !allowed(r) })
	if len(candidates) != 1 {
		return store.Repo{}, errors.New("name the repo (repo=)")
	}
	return candidates[0], nil
}

// blameTargetMsg is the error of inspect kind=blame without a line.
const blameTargetMsg = "inspect kind=blame needs repo= (or target) and path=<file>:<line>"

// inspectBlame answers inspect kind=blame: who wrote a line (target or repo: the repo;
// path: file:line), read at the repo's newest recorded merge.
func (s *FleetService) inspectBlame(ctx context.Context, req InspectRequest) (InspectResult, error) {
	prov := s.hub.mods.provenance
	if prov == nil {
		return InspectResult{}, &inspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub keeps no provenance"}
	}
	path, lineText, ok := strings.Cut(req.Path, ":")
	line, err := strconv.Atoi(lineText)
	repoRef := cmp.Or(req.Repo, req.Target)
	if !ok || err != nil || line < 1 || repoRef == "" {
		return InspectResult{}, &inspectFailure{Status: http.StatusBadRequest, Msg: blameTargetMsg}
	}
	repo, err := resolveRepoIn(ctx, s.hub.store, "", repoRef)
	if err != nil {
		return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: "no repo " + repoRef}
	}
	b, err := prov.BlameLine(ctx, provenance.LineQuery{Repo: repo.ID, Path: path, Line: line})
	if err != nil {
		switch {
		case errors.Is(err, provenance.ErrNotFound):
			return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: err.Error()}
		case errors.Is(err, provenance.ErrInvalid):
			return InspectResult{}, &inspectFailure{Status: http.StatusBadRequest, Msg: err.Error()}
		}
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: req.Kind, Repo: repo.Name, Path: req.Path}
	applyPage(&res, protocol.PageText(renderBlame(b), req.MaxLines, req.Offset))
	return res, nil
}
