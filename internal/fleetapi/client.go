package fleetapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

func (c *RemoteFleetClient) Autopilot(ctx context.Context, in AutopilotInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "play", "pause", "status":
	default:
		return nil, fmt.Errorf("invalid autopilot action %q (want play, pause, or status)", in.Action)
	}
	projRef := strings.TrimSpace(in.Project)
	if projRef != "" {
		var out AutopilotProjectState
		path := "/api/projects/" + url.PathEscape(projRef) + "/autopilot"
		if action == "status" {
			return out, c.doJSON(ctx, http.MethodGet, path, nil, &out)
		}
		return out, c.doJSON(ctx, http.MethodPost, path, map[string]bool{"play": action == "play"}, &out)
	}
	if action != "status" {
		if err := c.doJSON(ctx, http.MethodPut, "/api/settings", map[string]any{"autopilot_global": action == "play"}, nil); err != nil {
			return nil, err
		}
	}
	var out AutopilotState
	return out, c.doJSON(ctx, http.MethodGet, "/api/autopilot", nil, &out)
}

// GitSSH asks the hub about its git SSH server (GET /api/git/ssh): ok false when it
// serves none.
func (c *RemoteFleetClient) GitSSH(ctx context.Context) (githost.SSHInfo, bool, error) {
	var v struct {
		Enabled         bool `json:"enabled"`
		githost.SSHInfo `json:",inline"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/git/ssh", nil, &v); err != nil {
		return githost.SSHInfo{}, false, err
	}
	return v.SSHInfo, v.Enabled, nil
}

// RotateMachineCredentials asks the hub to rotate the credentials of every manually
// joined machine, or only machine's (an id or m- sid) when it is not empty.
func (c *RemoteFleetClient) RotateMachineCredentials(ctx context.Context, machine string) (RotationResponse, error) {
	var res RotationResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/machines/credentials/rotate", map[string]string{"machine": machine}, &res)
	return res, err
}

// SetWorkerPolicy replaces a machine's policy over PUT /api/workers/{id}/policy (the
// CLI's syre policy; an empty policy clears it).
func (c *RemoteFleetClient) SetWorkerPolicy(ctx context.Context, workerID string, p protocol.MachinePolicy) (protocol.MachinePolicy, error) {
	var res struct {
		Policy protocol.MachinePolicy `json:"policy"`
	}
	err := c.doJSON(ctx, http.MethodPut, "/api/workers/"+url.PathEscape(workerID)+"/policy", p, &res)
	return res.Policy, err
}

// RemoteFleetClient implements FleetBackend over the syre REST API (for `syre mcp`, `syred mcp`, & CLI commands).
type RemoteFleetClient struct {
	BaseURL string
	Token   string
	Client  *http.Client
	// Source optionally labels this client (audit.SourceCLI or audit.SourceMCP) in the
	// hub's audit log via the X-Syre-Client header. Identity still comes from Token.
	Source audit.Source
	// UserAgent, when set, identifies this client (shown in Settings → Devices).
	UserAgent string
}

func (c *RemoteFleetClient) RecentEvents(ctx context.Context, in RecentEventsInput) (RecentEventsResult, error) {
	q := url.Values{}
	if in.Machine != "" {
		q.Set("machine", in.Machine)
	}
	if in.TaskID != "" {
		q.Set("task_id", in.TaskID)
	}
	if in.SinceMinutes > 0 {
		q.Set("since_minutes", fmt.Sprint(in.SinceMinutes))
	}
	if in.Limit > 0 {
		q.Set("limit", fmt.Sprint(in.Limit))
	}
	if in.All {
		q.Set("all", "1")
	}
	var res RecentEventsResult
	err := c.doJSON(ctx, http.MethodGet, "/api/events/recent?"+q.Encode(), nil, &res)
	return res, err
}

func (c *RemoteFleetClient) SuspendSession(ctx context.Context, in SessionRefInput) (any, error) {
	var out map[string]any
	if in.TaskID != "" {
		return out, c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(in.TaskID)+"/suspend", nil, &out)
	}
	if in.ChatID != "" {
		return out, c.doJSON(ctx, http.MethodPost, "/api/chats/"+url.PathEscape(in.ChatID)+"/suspend", nil, &out)
	}
	return nil, errors.New("task_id or chat_id is required")
}

// RequestOverride is POST /api/overrides.
func (c *RemoteFleetClient) RequestOverride(ctx context.Context, in RequestOverrideInput) (store.Override, error) {
	var o store.Override
	err := c.doJSON(ctx, http.MethodPost, "/api/overrides", in, &o)
	return o, err
}

func (c *RemoteFleetClient) ResumeSession(ctx context.Context, in SessionRefInput) (any, error) {
	var out map[string]any
	if in.TaskID != "" {
		return out, c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(in.TaskID)+"/resume", nil, &out)
	}
	if in.ChatID != "" {
		return out, c.doJSON(ctx, http.MethodPost, "/api/chats/"+url.PathEscape(in.ChatID)+"/resume", nil, &out)
	}
	return nil, errors.New("task_id or chat_id is required")
}

// remoteRules is GET /api/placement/rules (inspect kind=rules with no target).
func (c *RemoteFleetClient) remoteRules(ctx context.Context, req InspectRequest) (InspectResult, error) {
	var rules PlacementRules
	if err := c.doJSON(ctx, http.MethodGet, "/api/placement/rules", nil, &rules); err != nil {
		return InspectResult{}, err
	}
	b, err := json.Marshal(rules, protocol.JSONOptions)
	if err != nil {
		return InspectResult{}, err
	}
	res := InspectResult{Target: req.Target, Kind: protocol.InspectKindRules}
	ApplyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
	return res, nil
}

func (c *RemoteFleetClient) VetoTask(ctx context.Context, in VetoInput) (ActionResult, error) {
	var res ActionResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(in.TaskID)+"/veto", map[string]string{"reason": in.Reason, "note": in.Note}, &res)
	return res, err
}

// DoJSON sends a JSON request to the hub's REST API and decodes the JSON reply into
// out (when non-nil). A non-2xx reply is an *APIError.
func (c *RemoteFleetClient) DoJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	return c.doJSON(ctx, method, path, reqBody, out)
}

func (c *RemoteFleetClient) DrainMachine(ctx context.Context, in DrainInput) (WorkerControlResult, error) {
	var res WorkerControlResult
	drained := in.Drained == nil || *in.Drained
	err := c.doJSON(ctx, http.MethodPost, "/api/workers/"+url.PathEscape(in.Machine)+"/drain", map[string]bool{"drained": drained}, &res)
	return res, err
}

func (c *RemoteFleetClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody, protocol.JSONOptions)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil || (method != http.MethodGet && method != http.MethodHead) {
		// The hub's CSRF guard requires a JSON body type or X-Syre-Request on
		// state-changing /api requests; send both.
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Syre-Request", "1")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Source != "" {
		req.Header.Set(audit.ClientKindHeader, string(c.Source))
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		var eb struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
			msg = eb.Error
		}
		return &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Message: msg}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *RemoteFleetClient) PauseEverything(ctx context.Context) (FleetPauseState, error) {
	var res FleetPauseState
	err := c.doJSON(ctx, http.MethodPost, "/api/fleet/pause", nil, &res)
	return res, err
}

func (c *RemoteFleetClient) FleetStatusView(ctx context.Context, in FleetStatusInput) (any, error) {
	fs, err := c.FleetStatus(ctx)
	if err != nil {
		return nil, err
	}
	detail := strings.ToLower(strings.TrimSpace(in.Detail))
	machine := strings.TrimSpace(in.Machine)
	if detail == "" {
		if machine != "" {
			detail = "machines"
		} else {
			detail = "summary"
		}
	}
	if detail == "machines" {
		out := make([]MachineDetailRow, 0, len(fs.Workers))
		for _, w := range fs.Workers {
			if machine != "" && w.ID != machine && w.SID != machine && !strings.EqualFold(w.Name, machine) {
				continue
			}
			out = append(out, MachineRow(w))
		}
		return map[string]any{"machines": out}, nil
	}
	if detail == "history" {
		subjects, worker, err := HistorySubjects(in, fs.Workers)
		if err != nil {
			return nil, err
		}
		q := url.Values{"subject": {strings.Join(subjects, ",")}, "range": {cmp.Or(in.Range, "12h")}}
		if worker != "" {
			q.Set("worker", worker)
		}
		var res map[string]any
		err = c.doJSON(ctx, http.MethodGet, "/api/metrics?"+q.Encode(), nil, &res)
		return res, err
	}
	counts := map[string]int{}
	online := 0
	for _, w := range fs.Workers {
		if w.Status == store.WorkerOnline {
			online++
		}
		counts[WorkerCapabilityKey(w)]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	groups := make([]string, 0, len(keys))
	for _, k := range keys {
		groups = append(groups, fmt.Sprintf("%dx %s", counts[k], k))
	}
	return FleetSummaryResult{
		Online:      online,
		Total:       len(fs.Workers),
		ActiveTasks: fs.ActiveTasksCount,
		Paused:      fs.Pause.Paused,
		Groups:      groups,
		Capacity:    fs.Capacity.Summary(),
	}, nil
}

func (c *RemoteFleetClient) FleetStatus(ctx context.Context) (FleetStatusResult, error) {
	var res FleetStatusResult
	err := c.doJSON(ctx, http.MethodGet, "/api/fleet", nil, &res)
	return res, err
}

func (c *RemoteFleetClient) ResumeEverything(ctx context.Context) (FleetPauseState, error) {
	var res FleetPauseState
	err := c.doJSON(ctx, http.MethodPost, "/api/fleet/resume", nil, &res)
	return res, err
}

func (c *RemoteFleetClient) Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error) {
	q := url.Values{}
	if in.Project != "" {
		q.Set("project_id", in.Project)
	}
	if in.Parent != "" {
		q.Set("parent_id", in.Parent)
	}
	if in.IssueStatus != "" {
		q.Set("status", string(in.IssueStatus))
	}
	if in.Limit > 0 {
		q.Set("limit", strconv.Itoa(in.Limit))
	}
	var resp struct {
		Issues []store.Issue     `json:"issues"`
		Edges  []store.IssueEdge `json:"edges"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/issues?"+q.Encode(), nil, &resp); err != nil {
		return BacklogResult{}, err
	}
	blockers := map[string][]string{}
	for _, e := range resp.Edges {
		blockers[e.IssueID] = append(blockers[e.IssueID], e.BlockedByID)
	}
	out := BacklogResult{Issues: make([]BacklogIssueRow, 0, len(resp.Issues))}
	for _, tk := range resp.Issues {
		out.Issues = append(out.Issues, BacklogIssueRow{
			SID: tk.SID, ID: tk.ID, Kind: tk.Kind, Title: tk.Title,
			Status: tk.Status, Priority: tk.Priority, Blockers: blockers[tk.ID],
		})
	}
	if tasks, err := c.ListTasks(ctx, in.TaskStatus, "", in.Limit); err == nil {
		for _, t := range tasks {
			out.Tasks = append(out.Tasks, BacklogTaskRow{
				SID: t.TaskSID, ID: t.TaskID, Status: t.Status,
				Machine: t.WorkerSID, Agent: t.Agent, Milestone: textutil.Clip(t.LastMilestone, 80),
			})
		}
	}
	return out, nil
}

// WorkerDaemonStatus asks the hub why machine id's syred is not running
// (GET /api/workers/{id}/daemon).
func (c *RemoteFleetClient) WorkerDaemonStatus(ctx context.Context, id string) (MachineDaemonStatus, error) {
	var res MachineDaemonStatus
	err := c.doJSON(ctx, http.MethodGet, "/api/workers/"+url.PathEscape(id)+"/daemon", nil, &res)
	return res, err
}

// ManageWork, Control and Reply forward their input whole to the hub's FleetService
// (POST /api/surface/...), so a remote client takes every input the shared schema
// advertises, exactly as the hub's own /mcp does. Undoing what the user did needs the
// user's confirmation there too: a remote client has none to give (errNeedsUI).
// The forwarders keep the hub's results as raw JSON, so the tool output is the
// hub's bytes rather than a re-encoding of decoded maps.
func (c *RemoteFleetClient) ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error) {
	var raw struct {
		Action  WorkAction       `json:"action"`
		Results []jsontext.Value `json:"results"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/surface/manage_work", in, &raw); err != nil {
		return ManageWorkResult{}, err
	}
	out := ManageWorkResult{Action: raw.Action, Results: make([]any, len(raw.Results))}
	for i, r := range raw.Results {
		out.Results[i] = r
	}
	return out, nil
}

func (c *RemoteFleetClient) DispatchTask(ctx context.Context, req DispatchRequest) (DispatchResult, error) {
	var res DispatchResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks", req, &res)
	return res, err
}

func (c *RemoteFleetClient) Control(ctx context.Context, in ControlInput, _ ConfirmFunc) (any, error) {
	var out jsontext.Value
	err := c.doJSON(ctx, http.MethodPost, "/api/surface/control", in, &out)
	return out, err
}

func (c *RemoteFleetClient) ListTasks(ctx context.Context, statusFilter protocol.TaskStatus, workerID string, limit int) ([]TaskListItem, error) {
	q := "/api/tasks?" + url.Values{"status": {string(statusFilter)}, "worker_id": {workerID}, "limit": {strconv.Itoa(limit)}}.Encode()
	var resp struct {
		Tasks []TaskListItem `json:"tasks"`
	}
	err := c.doJSON(ctx, http.MethodGet, q, nil, &resp)
	return resp.Tasks, err
}

func (c *RemoteFleetClient) Reply(ctx context.Context, in ReplyInput, _ ConfirmFunc) (any, error) {
	var out jsontext.Value
	err := c.doJSON(ctx, http.MethodPost, "/api/surface/reply", in, &out)
	return out, err
}

func (c *RemoteFleetClient) GetTaskResult(ctx context.Context, taskID string, wait bool, timeoutSeconds int) (TaskResult, error) {
	q := fmt.Sprintf("/api/tasks/%s?wait=%t&timeout=%d", url.PathEscape(taskID), wait, timeoutSeconds)
	var res TaskResult
	err := c.doJSON(ctx, http.MethodGet, q, nil, &res)
	return res, err
}

func (c *RemoteFleetClient) Memory(ctx context.Context, in MemoryInput) (any, error) {
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "save":
		scope := strings.TrimSpace(in.Scope)
		if scope == "" {
			scope = "fleet"
		}
		if err := c.SaveMemory(ctx, scope, in.Key, in.Summary); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "scope": scope, "key": in.Key}, nil
	case "recall":
		entries, err := c.RecallMemory(ctx, in.Scope, in.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"entries": entries}, nil
	default:
		return nil, fmt.Errorf("invalid memory action %q", in.Action)
	}
}

func (c *RemoteFleetClient) SteerTask(ctx context.Context, taskID, inputText string, appendNewline bool) (ActionResult, error) {
	var res ActionResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/steer", map[string]any{
		"input_text":     inputText,
		"append_newline": appendNewline,
	}, &res)
	return res, err
}

func (c *RemoteFleetClient) Inspect(ctx context.Context, req InspectRequest) (InspectResult, error) {
	kind := protocol.InspectKind(strings.ToLower(strings.TrimSpace(string(req.Kind))))
	switch kind {
	case protocol.InspectKindEvents:
		ev, err := c.RecentEvents(ctx, RecentEventsInput{Machine: req.Target, Limit: req.MaxLines})
		if err != nil {
			return InspectResult{}, err
		}
		b, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			return InspectResult{}, err
		}
		res := InspectResult{Target: req.Target, Kind: kind}
		ApplyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
		return res, nil
	case protocol.InspectKindAudit:
		au, err := c.ListAudit(ctx, ListAuditInput{TaskID: req.Target, Limit: req.MaxLines})
		if err != nil {
			return InspectResult{}, err
		}
		b, err := json.Marshal(au, protocol.JSONOptions)
		if err != nil {
			return InspectResult{}, err
		}
		res := InspectResult{Target: req.Target, Kind: kind}
		ApplyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
		return res, nil
	case protocol.InspectKindAttempts:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, ErrAttemptsTarget
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindRules:
		if strings.TrimSpace(req.Target) == "" {
			return c.remoteRules(ctx, req)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindPipeline:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New("inspect kind=pipeline needs a target: a project, a repo or a run")
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindDeploy:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New("inspect kind=deploy needs a target: a project, a deploy or a release")
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindIncident:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New(IncidentTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindRunbook:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New(RunbookTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindSnapshot:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New(SnapshotTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindBlame:
		if strings.TrimSpace(req.Path) == "" {
			return InspectResult{}, errors.New(BlameTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindResult:
		tr, err := c.GetTaskResult(ctx, req.Target, false, 0)
		if err != nil {
			return InspectResult{}, err
		}
		b, err := json.Marshal(tr, protocol.JSONOptions)
		if err != nil {
			return InspectResult{}, err
		}
		res := InspectResult{Target: req.Target, Kind: kind, TaskID: tr.TaskID, TaskSID: tr.TaskSID}
		ApplyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
		return res, nil
	case protocol.InspectKindDigest, protocol.InspectKindDiffStat, protocol.InspectKindDiff,
		protocol.InspectKindStderr, protocol.InspectKindLog, protocol.InspectKindTranscript,
		protocol.InspectKindFile, protocol.InspectKindProfile, protocol.InspectKindPlacement:
		// The hub's inspect route reads them.
	}
	return c.remoteInspect(ctx, kind, req)
}

func (c *RemoteFleetClient) CancelTask(ctx context.Context, taskID string) (ActionResult, error) {
	var res ActionResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/cancel", nil, &res)
	return res, err
}

// remoteInspect is GET /api/issues/{target}/inspect (the target may be an issue or a task).
func (c *RemoteFleetClient) remoteInspect(ctx context.Context, kind protocol.InspectKind, req InspectRequest) (InspectResult, error) {
	q := url.Values{}
	q.Set("kind", string(kind))
	if req.Repo != "" {
		q.Set("repo", req.Repo)
	}
	if req.Path != "" {
		q.Set("path", req.Path)
	}
	if req.MaxLines > 0 {
		q.Set("max_lines", strconv.Itoa(req.MaxLines))
	}
	if req.Offset > 0 {
		q.Set("offset", strconv.Itoa(req.Offset))
	}
	var res InspectResult
	err := c.doJSON(ctx, http.MethodGet, "/api/issues/"+url.PathEscape(req.Target)+"/inspect?"+q.Encode(), nil, &res)
	return res, err
}

// ListAudit implements AuditBackend over GET /api/audit.
func (c *RemoteFleetClient) ListAudit(ctx context.Context, in ListAuditInput) (AuditListResponse, error) {
	var resp AuditListResponse
	err := c.doJSON(ctx, http.MethodGet, "/api/audit?"+url.Values(in.Query()).Encode(), nil, &resp)
	return resp, err
}

func (c *RemoteFleetClient) ListTaskEvents(ctx context.Context, taskID string, afterID int64) ([]store.TaskEvent, error) {
	var resp struct {
		Events []store.TaskEvent `json:"events"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%s/events?after_id=%d", url.PathEscape(taskID), afterID), nil, &resp)
	return resp.Events, err
}

func (c *RemoteFleetClient) SaveMemory(ctx context.Context, scope, key, summary string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/orchestrator/memory", map[string]string{
		"scope":   scope,
		"key":     key,
		"summary": summary,
	}, nil)
}

func (c *RemoteFleetClient) SetPolicy(ctx context.Context, in SetPolicyInput) (SetPolicyResult, error) {
	var res SetPolicyResult
	err := c.doJSON(ctx, http.MethodPost, "/api/policy", in, &res)
	return res, err
}

func (c *RemoteFleetClient) RecallMemory(ctx context.Context, scope string, limit int) ([]store.MemoryEntry, error) {
	var resp struct {
		Entries []store.MemoryEntry `json:"entries"`
	}
	q := url.Values{"scope": {scope}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	err := c.doJSON(ctx, http.MethodGet, "/api/orchestrator/memory?"+q.Encode(), nil, &resp)
	return resp.Entries, err
}

// NewRemoteFleetClient returns a client of the hub at baseURL that sends token.
func NewRemoteFleetClient(baseURL, token string) *RemoteFleetClient {
	return &RemoteFleetClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		Client:  &http.Client{},
	}
}

// APIError is a non-2xx response from the syre REST API.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	// Message is the server's {"error": ...} text, or the raw body if it was not JSON.
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("syre API %s %s failed (HTTP %d): %s", e.Method, e.Path, e.StatusCode, e.Message)
}
