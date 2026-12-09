package controller

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// inspectToolDescription is the shared MCP and orchestrator description of inspect.
const inspectToolDescription = "Read a capped page (200 lines default, max 2000) of a record; offset=next_offset pages on. target: an issue or task (placement, attempts; profile: or a work key); events, audit: a machine, task or none; rules: optional; pipeline, deploy, incident, runbook: a project or one of its records; blame: repo= and path=file:line."

// chatEventBatch is how many chat events a reader fetches at a time.
const chatEventBatch = 500

// eachChatEvent calls fn with every event of chatID in seq order, a batch at a time.
func eachChatEvent(ctx context.Context, st store.Store, chatID string, fn func(store.ChatEvent)) error {
	var after int64
	for {
		batch, err := st.ListChatEvents(ctx, chatID, after, chatEventBatch)
		if err != nil {
			return err
		}
		for _, e := range batch {
			after = e.Seq
			fn(e)
		}
		if len(batch) < chatEventBatch {
			return nil
		}
	}
}

// Inspect returns one capped page of an issue or task artifact. digest and transcript
// come from the hub. diff, diff_stat, file, stderr, and log are read from the daemon
// that ran the work, which enforces the byte cap.
func (s *FleetService) Inspect(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	req.Target = strings.TrimSpace(req.Target)
	req.Kind = protocol.InspectKind(strings.ToLower(strings.TrimSpace(string(req.Kind))))
	req.Repo = strings.TrimSpace(req.Repo)
	req.Path = strings.TrimSpace(req.Path)
	if req.Offset < 0 {
		req.Offset = 0
	}
	switch req.Kind {
	case protocol.InspectKindEvents:
		return s.inspectEvents(ctx, req)
	case protocol.InspectKindAudit:
		return s.inspectAudit(ctx, req)
	case protocol.InspectKindProfile:
		return s.inspectProfile(ctx, req)
	case protocol.InspectKindAttempts:
		return s.inspectAttempts(ctx, req)
	case protocol.InspectKindRules:
		return s.inspectRules(ctx, req)
	case protocol.InspectKindPipeline:
		return s.inspectPipeline(ctx, req)
	case protocol.InspectKindDeploy:
		return s.inspectDeploy(ctx, req)
	case protocol.InspectKindIncident:
		return s.inspectIncident(ctx, req)
	case protocol.InspectKindSnapshot:
		return s.inspectSnapshot(ctx, req)
	case protocol.InspectKindBlame:
		return s.inspectBlame(ctx, req)
	case protocol.InspectKindRunbook:
		return s.inspectRunbook(ctx, req)
	case protocol.InspectKindPlacement, protocol.InspectKindResult, protocol.InspectKindDigest, protocol.InspectKindTranscript,
		protocol.InspectKindDiff, protocol.InspectKindDiffStat, protocol.InspectKindFile, protocol.InspectKindStderr, protocol.InspectKindLog:
		return s.inspectRun(ctx, req)
	}
	return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: fmt.Sprintf("unknown inspect kind %q", req.Kind)}
}

// noRun is the failure for a run artifact of an issue that never ran.
var noRun = &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no run recorded for this issue"}

// inspectRun answers the kinds about one run of an issue or task: its placement,
// result, digest and transcript from the hub; its diff, files, stderr and log from the
// daemon that ran it.
func (s *FleetService) inspectRun(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	if req.Target == "" {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "target is required"}
	}
	task, issueID, err := s.resolveInspectTarget(ctx, req.Target)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	res := fleetapi.InspectResult{
		Target:   req.Target,
		Kind:     req.Kind,
		TaskID:   task.ID,
		TaskSID:  task.SID,
		IssueID:  issueID,
		WorkerID: task.WorkerID,
		Repo:     req.Repo,
		Path:     req.Path,
	}
	switch req.Kind {
	case protocol.InspectKindPlacement:
		return s.inspectPlacement(ctx, req, task, issueID)
	case protocol.InspectKindDigest:
		return s.inspectDigest(ctx, req, res, task, issueID), nil
	case protocol.InspectKindTranscript:
		if task.ID == "" && issueID == "" {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no transcript for this session"}
		}
		return s.inspectTranscript(ctx, req, res, task, issueID)
	case protocol.InspectKindResult:
		if task.ID == "" {
			return fleetapi.InspectResult{}, noRun
		}
		tr, rErr := s.GetTaskResult(ctx, task.ID, false, 0)
		if rErr != nil {
			return fleetapi.InspectResult{}, rErr
		}
		if err := pageJSON(&res, tr, req); err != nil {
			return fleetapi.InspectResult{}, err
		}
		return res, nil
	case protocol.InspectKindDiff, protocol.InspectKindDiffStat, protocol.InspectKindFile:
		if task.ID == "" {
			return fleetapi.InspectResult{}, noRun
		}
		if task.CheckoutsCleanedAt != nil {
			msg := "checkout was cleaned up"
			if req.Repo != "" {
				msg = "checkout for " + req.Repo + " was cleaned up"
			}
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusConflict, Msg: msg}
		}
		wt, wErr := pickCheckout(task.Checkouts, req.Repo)
		if wErr != nil {
			return fleetapi.InspectResult{}, wErr
		}
		res.Repo = wt.RepoName
		if req.Kind == protocol.InspectKindFile && req.Path == "" {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "path is required for kind file"}
		}
		if strings.TrimSpace(wt.Path) == "" {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "no checkout recorded"}
		}
		return s.fetchEdge(ctx, res, task.WorkerID, "", wt.Path, req)
	case protocol.InspectKindStderr:
		if task.ID == "" {
			return fleetapi.InspectResult{}, noRun
		}
		cs, ok, cErr := s.inspectChat(ctx, task, issueID)
		if cErr != nil {
			return fleetapi.InspectResult{}, cErr
		}
		if !ok || cs.ID == "" {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no retained stderr for this session"}
		}
		workerID := task.WorkerID
		if cs.WorkerID != "" {
			workerID = cs.WorkerID
		}
		res.WorkerID = workerID
		return s.fetchEdge(ctx, res, workerID, cs.ID, "", req)
	case protocol.InspectKindLog:
		if task.ID == "" {
			return fleetapi.InspectResult{}, noRun
		}
		return s.fetchEdge(ctx, res, task.WorkerID, "", "", req)
	case protocol.InspectKindEvents, protocol.InspectKindAudit, protocol.InspectKindProfile, protocol.InspectKindAttempts,
		protocol.InspectKindRules, protocol.InspectKindPipeline, protocol.InspectKindDeploy, protocol.InspectKindIncident,
		protocol.InspectKindSnapshot, protocol.InspectKindBlame, protocol.InspectKindRunbook:
	}
	return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: fmt.Sprintf("inspect kind %q is not about a run", req.Kind)}
}

func (s *FleetService) inspectEvents(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	in := fleetapi.RecentEventsInput{Limit: req.MaxLines}
	if req.Target != "" {
		taskID := ids.Resolve(ctx, s.store, ids.Task, req.Target)
		if _, err := s.store.GetTask(ctx, taskID); err == nil {
			// One task's timeline: its own transitions matter, not only user-caused ones.
			in.TaskID, in.All = taskID, true
		} else {
			in.Machine = req.Target
		}
	}
	var chat *store.ChatSession
	if o, ok := cause.ChatOriginFrom(ctx); ok && o.ID != "" {
		if cs, err := s.store.GetChatSession(ctx, o.ID); err == nil {
			chat = &cs
		}
	}
	evRes, err := s.hub.RecentEvents(ctx, in, chat)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	res := fleetapi.InspectResult{Target: req.Target, Kind: req.Kind}
	if err := pageJSON(&res, evRes, req); err != nil {
		return fleetapi.InspectResult{}, err
	}
	return res, nil
}

func (s *FleetService) inspectAudit(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	in := fleetapi.ListAuditInput{Limit: req.MaxLines}
	if req.Target != "" {
		taskID := ids.Resolve(ctx, s.store, ids.Task, req.Target)
		if _, err := s.store.GetTask(ctx, taskID); err == nil {
			in.TaskID = taskID
		} else {
			workerID := s.hub.resolveMachine(ctx, req.Target)
			if _, err := s.store.GetWorker(ctx, workerID); err == nil {
				in.WorkerID = workerID
			} else {
				in.Action = req.Target
			}
		}
	}
	auRes, err := s.ListAudit(ctx, in)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	res := fleetapi.InspectResult{Target: req.Target, Kind: req.Kind}
	if err := pageJSON(&res, auRes, req); err != nil {
		return fleetapi.InspectResult{}, err
	}
	return res, nil
}

func (s *FleetService) resolveInspectTarget(ctx context.Context, target string) (store.Task, string, error) {
	taskID := ids.Resolve(ctx, s.store, ids.Task, target)
	task, err := s.store.GetTask(ctx, taskID)
	if err == nil {
		return task, task.IssueID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Task{}, "", err
	}
	issueID := ids.Resolve(ctx, s.store, ids.Issue, target)
	tk, err := s.store.GetIssue(ctx, issueID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Task{}, "", store.ErrNotFound
		}
		return store.Task{}, "", err
	}
	tasks, err := s.store.ListTasksByIssue(ctx, tk.ID)
	if err != nil {
		return store.Task{}, "", err
	}
	if len(tasks) == 0 {
		return store.Task{}, tk.ID, nil
	}
	return tasks[0], tk.ID, nil
}

func (s *FleetService) inspectDigest(ctx context.Context, req fleetapi.InspectRequest, res fleetapi.InspectResult, task store.Task, issueID string) fleetapi.InspectResult {
	text := ""
	if strings.TrimSpace(task.DigestJSON) != "" {
		var d protocol.RunDigest
		if json.Unmarshal([]byte(task.DigestJSON), &d, protocol.JSONOptions) == nil {
			text = d.Text()
		}
	}
	if table := s.attemptTable(ctx, issueID, task.ID); table != "" {
		if text != "" {
			text += "\n\n"
		}
		text += table
	}
	if strings.TrimSpace(text) == "" {
		res.MaxLines = protocol.ClampInspectMaxLines(req.MaxLines)
		res.Offset = req.Offset
		res.Note = "no digest yet"
		return res
	}
	applyPage(&res, protocol.PageText(text, req.MaxLines, req.Offset))
	return res
}

func (s *FleetService) inspectTranscript(ctx context.Context, req fleetapi.InspectRequest, res fleetapi.InspectResult, task store.Task, issueID string) (fleetapi.InspectResult, error) {
	cs, ok, err := s.inspectChat(ctx, task, issueID)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	if !ok || cs.ID == "" {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no transcript for this session"}
	}
	r := &transcriptReader{ctx: ctx, store: s.store, chatID: cs.ID}
	page := protocol.PageReader(r, req.MaxLines, req.Offset)
	if r.err != nil {
		return fleetapi.InspectResult{}, r.err
	}
	applyPage(&res, page)
	return res, nil
}

func (s *FleetService) inspectChat(ctx context.Context, task store.Task, issueID string) (store.ChatSession, bool, error) {
	if task.ID != "" {
		cs, err := s.store.GetChatSessionByTaskID(ctx, task.ID)
		if err == nil {
			return cs, true, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.ChatSession{}, false, err
		}
	}
	if issueID != "" {
		list, err := s.store.ListChatSessionsByIssue(ctx, issueID)
		if err != nil {
			return store.ChatSession{}, false, err
		}
		if len(list) > 0 {
			return list[0], true, nil
		}
	}
	if task.ParentChatID != "" {
		cs, err := s.store.GetChatSession(ctx, ids.Resolve(ctx, s.store, ids.Chat, task.ParentChatID))
		if err == nil {
			return cs, true, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.ChatSession{}, false, err
		}
	}
	return store.ChatSession{}, false, nil
}

// transcriptReader renders a chat's events as transcript lines on demand, a batch at a
// time, so a page reads only as far into the chat as it shows and every event of a
// long chat is reachable.
type transcriptReader struct {
	ctx    context.Context
	store  store.Store
	chatID string
	after  int64
	buf    []byte
	wrote  bool
	done   bool
	err    error
}

func (r *transcriptReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.done {
			return 0, io.EOF
		}
		batch, err := r.store.ListChatEvents(r.ctx, r.chatID, r.after, chatEventBatch)
		if err != nil {
			r.err = err
			continue
		}
		r.done = len(batch) < chatEventBatch
		for _, e := range batch {
			r.after = e.Seq
			line := renderTranscriptEvent(e)
			if line == "" {
				continue
			}
			if r.wrote {
				r.buf = append(r.buf, '\n')
			}
			r.buf = append(r.buf, line...)
			r.wrote = true
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func renderTranscriptEvent(e store.ChatEvent) string {
	var ev protocol.AgentChatEvent
	if e.JSON != "" {
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) != nil {
			ev = protocol.AgentChatEvent{Kind: e.Kind, Text: e.JSON}
		}
	}
	if ev.Kind == "" {
		ev.Kind = e.Kind
	}
	return compactEventLine(ev)
}

func compactEventLine(ev protocol.AgentChatEvent) string {
	switch ev.Kind {
	case protocol.EventUserMessage:
		return labeledLine("user", ev.Text)
	case protocol.EventSyreNote:
		return labeledLine("note", ev.Text)
	case protocol.EventMessage:
		return labeledLine("assistant", ev.Text)
	case protocol.EventToolCall:
		if ev.ToolCall == nil {
			return ""
		}
		switch ev.ToolCall.Status {
		case "", protocol.ToolCompleted, protocol.ToolFailed:
		case protocol.ToolPending, protocol.ToolRunning:
			return ""
		}
		name := flattenLine(ev.ToolCall.Name)
		title := flattenLine(ev.ToolCall.Title)
		if name == "" && title == "" {
			return ""
		}
		if title != "" {
			return "tool: " + strings.TrimSpace(name+" "+title)
		}
		return "tool: " + name
	case protocol.EventError:
		msg := ev.Text
		if ev.Error != nil && ev.Error.Message != "" {
			msg = ev.Error.Message
		}
		return labeledLine("error", msg)
	case protocol.EventElicitation:
		msg := ev.Text
		if ev.Elicitation != nil {
			msg = strings.TrimSpace(ev.Elicitation.Title + " " + ev.Elicitation.Detail)
			if strings.TrimSpace(msg) == "" {
				msg = ev.Text
			}
		}
		return labeledLine("elicitation", msg)
	case protocol.EventTurnEnd:
		if ev.StopReason == "" {
			return "turn_end"
		}
		return "turn_end: " + string(ev.StopReason)
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
		protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitationOK, protocol.EventUsage,
		protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventTitle,
		protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return ""
}

func labeledLine(label, text string) string {
	text = flattenLine(text)
	if text == "" {
		return ""
	}
	return label + ": " + text
}

func flattenLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func pickCheckout(wts []store.TaskCheckout, repo string) (store.TaskCheckout, error) {
	if len(wts) == 0 {
		return store.TaskCheckout{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "no checkout recorded"}
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		if len(wts) == 1 {
			return wts[0], nil
		}
		names := make([]string, 0, len(wts))
		for _, w := range wts {
			names = append(names, w.RepoName)
		}
		return store.TaskCheckout{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "repo is required when several bindings exist: " + strings.Join(names, ", ")}
	}
	for _, w := range wts {
		if strings.EqualFold(w.RepoName, repo) {
			return w, nil
		}
	}
	return store.TaskCheckout{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "no checkout recorded for repo " + repo}
}

func (s *FleetService) fetchEdge(ctx context.Context, res fleetapi.InspectResult, workerID, chatID, workdir string, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	if s.hub == nil || strings.TrimSpace(workerID) == "" || !s.hub.IsWorkerConnected(workerID) {
		return fleetapi.InspectResult{}, offlineFailure(ctx, s.hub, workerID)
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgArtifactFetch, protocol.ArtifactFetchRequest{
		TaskID:   res.TaskID,
		ChatID:   chatID,
		Kind:     req.Kind,
		Workdir:  workdir,
		Path:     req.Path,
		MaxLines: protocol.ClampInspectMaxLines(req.MaxLines),
		Offset:   req.Offset,
	})
	if err != nil {
		if errors.Is(err, errWorkerNotConnected) {
			return fleetapi.InspectResult{}, offlineFailure(ctx, s.hub, workerID)
		}
		return fleetapi.InspectResult{}, err
	}
	page, err := protocol.DecodePayload[protocol.ArtifactFetchResult](env)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	if page.Error != "" {
		status := http.StatusBadRequest
		if strings.Contains(page.Error, "cleaned up") {
			status = http.StatusConflict
		}
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: status, Msg: page.Error}
	}
	res.Text = page.Text
	res.Truncated = page.Truncated
	res.Offset = page.Offset
	res.NextOffset = page.NextOffset
	res.MaxLines = page.MaxLines
	res.Note = page.Note
	if res.MaxLines == 0 {
		res.MaxLines = protocol.ClampInspectMaxLines(req.MaxLines)
	}
	return res, nil
}

func offlineFailure(ctx context.Context, h *Hub, workerID string) error {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" || h == nil {
		return &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "the machine that ran this is offline"}
	}
	label := h.workerLabel(ctx, workerID)
	if label == "" || label == "(none)" {
		return &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "the machine that ran this is offline"}
	}
	return &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "machine " + label + " is offline"}
}

// pageJSON pages v as indented JSON: one value or field per line, so paging by
// line under the byte cap never cuts a record mid-JSON and later pages are not empty.
func pageJSON(res *fleetapi.InspectResult, v any, req fleetapi.InspectRequest) error {
	b, err := json.Marshal(v, protocol.JSONOptions, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	applyPage(res, protocol.PageText(string(b), req.MaxLines, req.Offset))
	return nil
}

func applyPage(res *fleetapi.InspectResult, page protocol.TextPage) {
	res.Text = page.Text
	res.Truncated = page.Truncated
	res.Offset = page.Offset
	res.NextOffset = page.NextOffset
	res.MaxLines = page.MaxLines
	res.Note = page.Note
}

func (s *Server) handleGetIssueInspect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	maxLines, _ := strconv.Atoi(q.Get("max_lines"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	res, err := s.service.Inspect(r.Context(), fleetapi.InspectRequest{
		Target:   r.PathValue("id"),
		Kind:     protocol.InspectKind(q.Get("kind")),
		Repo:     q.Get("repo"),
		Path:     q.Get("path"),
		MaxLines: maxLines,
		Offset:   offset,
	})
	if err != nil {
		var fail *fleetapi.InspectFailure
		if errors.As(err, &fail) && fail.Status != 0 {
			hubapi.WriteJSON(w, fail.Status, map[string]string{"error": fail.Msg})
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}
