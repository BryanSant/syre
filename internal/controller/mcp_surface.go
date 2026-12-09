package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- Inputs & Outputs for the consolidated Orchestrator + /mcp surface ---

type FleetStatusInput struct {
	Detail  string `json:"detail,omitempty"`
	Machine string `json:"machine,omitempty"`
	// Subject and Range pick a history series (detail=history): a session subject
	// ("task:<id>", "chat:<id>"), or the machine's agent and other load when only
	// Machine is set; Range is 1h, 12h (default), 24h, 3d or 1w.
	Subject string `json:"subject,omitempty"`
	Range   string `json:"range,omitempty"`
}

type FleetSummaryResult struct {
	Online      int                `json:"online"`
	Total       int                `json:"total"`
	ActiveTasks int                `json:"active_tasks"`
	Paused      bool               `json:"paused,omitzero"`
	Autopilot   AutopilotPlayState `json:"autopilot,omitempty"`
	Groups      []string           `json:"groups"`
	Directives  []string           `json:"directives,omitempty"`
	Holds       []string           `json:"holds,omitempty"`
	// MachineGroups are the user's saved groups ("Lab: box-1, box-2"); Scope is where
	// this Orchestrator chat may send work, set by the user (SYR-FJA2T).
	MachineGroups []string       `json:"machine_groups,omitempty"`
	Scope         string         `json:"scope,omitempty"`
	Capacity      *FleetCapacity `json:"capacity,omitzero"`
}

type MachineDetailRow struct {
	WorkerID    string                 `json:"worker_id"`
	WorkerSID   string                 `json:"worker_sid"`
	WorkerName  string                 `json:"worker_name"`
	Labels      []string               `json:"labels,omitempty"`
	Status      store.WorkerStatus     `json:"status"`
	OS          string                 `json:"os"`
	Arch        string                 `json:"arch"`
	Agents      []string               `json:"agents,omitempty"`
	ActiveTasks int                    `json:"active_tasks"`
	Drained     bool                   `json:"drained,omitzero"`
	Facts       *protocol.MachineFacts `json:"facts,omitzero"`
	// Policy is the machine policy the user set (read-only here).
	Policy *protocol.MachinePolicy `json:"policy,omitzero"`
	// Load is the latest split of its processes: per session, agent vs other, the
	// busiest other processes, how long the user has been idle.
	Load *protocol.MachineLoad `json:"load,omitzero"`
	// Headroom is the estimated room for new work (online machines; SYR-0AANJ).
	Headroom  *capacity.Headroom      `json:"headroom,omitzero"`
	Admission *WorkerAdmission        `json:"admission,omitzero"`
	Share     *policy.ShareResolution `json:"share,omitzero"`
}

// machineRow is a fleet_status machine row.
func machineRow(w WorkerStatusView) MachineDetailRow {
	r := MachineDetailRow{
		WorkerID: w.ID, WorkerSID: w.SID, WorkerName: w.Name, Labels: w.Labels, Status: w.Status,
		OS: w.OS, Arch: w.Arch, Agents: w.Agents, ActiveTasks: w.ActiveTasks,
		Drained: w.Drained, Facts: w.Facts, Policy: w.Policy,
		Headroom: w.Headroom, Admission: w.Admission, Share: w.Share,
	}
	if w.Metrics != nil {
		r.Load = w.Metrics.Load
	}
	return r
}

// historySubjects resolves fleet_status detail=history to subjects (or a worker).
func historySubjects(in FleetStatusInput, workers []WorkerStatusView) (subjects []string, worker string, err error) {
	if sub := strings.TrimSpace(in.Subject); sub != "" {
		return []string{sub}, "", nil
	}
	machine := strings.TrimSpace(in.Machine)
	for _, w := range workers {
		if machine != "" && (w.ID == machine || w.SID == machine || strings.EqualFold(w.Name, machine)) {
			return []string{agentSubject(w.ID), otherSubject(w.ID)}, "", nil
		}
	}
	return nil, "", fmt.Errorf("detail=history needs a subject (task:<id>, chat:<id>) or a known machine")
}

type BacklogInput struct {
	Project string `json:"project,omitempty"`
	Parent  string `json:"parent,omitempty"`
	Status  string `json:"status,omitempty"`
	Limit   int    `json:"limit,omitzero"`
}

type BacklogProjectRow struct {
	SID       string   `json:"sid"`
	Name      string   `json:"name"`
	Autopilot bool     `json:"autopilot,omitzero"`
	Repos     []string `json:"repos,omitempty"`
}

type BacklogIssueRow struct {
	SID      string   `json:"sid"`
	ID       string   `json:"id"`
	Project  string   `json:"project,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Title    string   `json:"title"`
	Status   string   `json:"status"`
	Priority string   `json:"priority,omitempty"`
	Lease    string   `json:"lease,omitempty"`
	Blockers []string `json:"blockers,omitempty"`
}

type BacklogTaskRow struct {
	SID       string `json:"sid"`
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status"`
	Machine   string `json:"machine,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Milestone string `json:"milestone,omitempty"`
}

type BacklogResult struct {
	Projects []BacklogProjectRow `json:"projects,omitempty"`
	Issues   []BacklogIssueRow   `json:"issues"`
	Tasks    []BacklogTaskRow    `json:"tasks,omitempty"`
}

type ManageWorkInput struct {
	Action string          `json:"action"`
	Items  []WorkItemInput `json:"items"`
}

type WorkItemInput struct {
	ID            string            `json:"id,omitempty"`
	Project       string            `json:"project,omitempty"`
	Parent        string            `json:"parent,omitempty"`
	Kind          string            `json:"kind,omitempty"`
	Title         string            `json:"title,omitempty"`
	Body          string            `json:"body,omitempty"`
	Status        string            `json:"status,omitempty"`
	Priority      string            `json:"priority,omitempty"`
	Acceptance    []string          `json:"acceptance,omitempty"`
	Labels        []string          `json:"labels,omitempty"`
	BlockedBy     []string          `json:"blocked_by,omitempty"`
	Repos         []string          `json:"repos,omitempty"`
	VerifyCmd     string            `json:"verify_cmd,omitempty"`
	Hints         *store.IssueHints `json:"hints,omitempty"`
	Note          string            `json:"note,omitempty"`
	Agent         string            `json:"agent,omitempty"`
	Model         string            `json:"model,omitempty"`
	Machine       string            `json:"machine,omitempty"`
	Machines      []string          `json:"machines,omitempty"`
	Repo          string            `json:"repo,omitempty"`
	Prompt        string            `json:"prompt,omitempty"`
	Mode          string            `json:"mode,omitempty"`
	RemoteURL     string            `json:"remote_url,omitempty"`
	DefaultBranch string            `json:"default_branch,omitempty"`
	DeliveryMode  string            `json:"delivery_mode,omitempty"`
	// WorkKey and Requirements apply to dispatch (Kind is then the kind of work).
	WorkKey      string            `json:"work_key,omitempty"`
	Requirements *WorkRequirements `json:"requirements,omitempty"`
}

// applyWorkItemHints merges item.Hints and top-level Agent/Model/Machine convenience
// fields into dst. If top-level Agent changes the agent without a new Model, any
// stale model hint from the previous agent is cleared.
func applyWorkItemHints(dst *store.IssueHints, item WorkItemInput) {
	prevAgent := dst.Agent
	if item.Hints != nil {
		*dst = *item.Hints
	}
	if a := strings.TrimSpace(item.Agent); a != "" {
		if !strings.EqualFold(a, prevAgent) && strings.TrimSpace(item.Model) == "" && (item.Hints == nil || strings.TrimSpace(item.Hints.Model) == "") {
			dst.Model = ""
			dst.Effort = ""
		}
		dst.Agent = a
	}
	if m := strings.TrimSpace(item.Model); m != "" {
		dst.Model = m
	}
	if mach := strings.TrimSpace(item.Machine); mach != "" {
		dst.Machine = mach
	}
}

// groupMachines is a group's members: machines, or machine as a comma-separated list
// (the schema documents only machine, to keep the Orchestrator's tool schemas small).
func (item WorkItemInput) groupMachines() []string {
	if len(item.Machines) > 0 {
		return item.Machines
	}
	var out []string
	for _, m := range strings.Split(item.Machine, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}

type ManageWorkResult struct {
	Action  string `json:"action"`
	Results []any  `json:"results"`
}

type ControlInput struct {
	Scope  string `json:"scope"`
	Target string `json:"target,omitempty"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	GraceS int    `json:"grace_s,omitzero"`
	// Minutes is how much longer a stalled session may wait (action allow_wait).
	Minutes int `json:"minutes,omitzero"`
}

type ReplyInput struct {
	Target  string `json:"target"`
	Message string `json:"message"`
	Resume  bool   `json:"resume,omitzero"`
}

type MemoryInput struct {
	Action  string `json:"action"`
	Scope   string `json:"scope,omitempty"`
	Key     string `json:"key,omitempty"`
	Summary string `json:"summary,omitempty"`
	Limit   int    `json:"limit,omitzero"`
}

// SurfaceBackend is the consolidated Orchestrator + /mcp tool backend.
type SurfaceBackend interface {
	FleetStatusView(ctx context.Context, in FleetStatusInput) (any, error)
	Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error)
	ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error)
	Control(ctx context.Context, in ControlInput, confirm confirmFunc) (any, error)
	Reply(ctx context.Context, in ReplyInput, confirm confirmFunc) (any, error)
	Memory(ctx context.Context, in MemoryInput) (any, error)
}

// --- Flat, compact JSON Schemas (shared by MCP and API-key Orchestrator) ---

// anySlice is a JSON Schema enum of values.
func anySlice[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

var (
	fleetStatusSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"detail":  map[string]any{"type": "string", "enum": []any{"summary", "machines", "history"}},
			"machine": map[string]any{"type": "string"},
			"subject": map[string]any{"type": "string", "description": "task:<id> or chat:<id>"},
			"range":   map[string]any{"type": "string", "enum": []any{"1h", "12h", "24h", "3d", "1w"}},
		},
	}

	backlogSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project": map[string]any{"type": "string"},
			"parent":  map[string]any{"type": "string"},
			"status":  map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer"},
		},
	}

	manageWorkSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []any{"create", "update", "cancel", "requeue", "dispatch", "explain", "migrate", "switch_machine", "create_project", "add_repo", "label", "unlabel", "group", "ungroup", "promote", "rollback", "apply_runbook"},
			},
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":             map[string]any{"type": "string"},
						"project":        map[string]any{"type": "string"},
						"parent":         map[string]any{"type": "string"},
						"kind":           map[string]any{"type": "string"},
						"title":          map[string]any{"type": "string"},
						"body":           map[string]any{"type": "string"},
						"status":         map[string]any{"type": "string"},
						"priority":       map[string]any{"type": "string"},
						"acceptance":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"labels":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"blocked_by":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"repos":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"verify_cmd":     map[string]any{"type": "string"},
						"hints":          map[string]any{"type": "object"},
						"note":           map[string]any{"type": "string"},
						"agent":          map[string]any{"type": "string"},
						"model":          map[string]any{"type": "string"},
						"machine":        map[string]any{"type": "string"},
						"repo":           map[string]any{"type": "string", "description": "Not for issues: they take repos"},
						"prompt":         map[string]any{"type": "string"},
						"mode":           map[string]any{"type": "string", "enum": []any{"oneshot", "interactive"}, "description": "dispatch: oneshot (default) runs to completion; interactive stays open to steer until the agent exits"},
						"remote_url":     map[string]any{"type": "string"},
						"default_branch": map[string]any{"type": "string"},
						"delivery_mode":  map[string]any{"type": "string"},
						"work_key":       map[string]any{"type": "string"},
						"requirements":   map[string]any{"type": "object", "description": "dispatch: os, arch, gpu, gpu_vendor, min_vram_gb, min_ram_gb, tools{name:min_ver}, auth[]"},
					},
				},
			},
		},
		"required": []any{"action", "items"},
	}

	controlSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"scope":   map[string]any{"type": "string", "enum": []any{"issue", "session", "machine", "project", "fleet"}},
			"target":  map[string]any{"type": "string"},
			"action":  map[string]any{"type": "string", "enum": []any{"pause", "resume", "stop", "drain", "undrain", "suspend", "veto", "allow_wait", "autopilot_play", "autopilot_pause"}},
			"reason":  map[string]any{"type": "string"},
			"grace_s": map[string]any{"type": "integer"},
			"minutes": map[string]any{"type": "integer"},
		},
		"required": []any{"scope", "action"},
	}

	replySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":  map[string]any{"type": "string"},
			"message": map[string]any{"type": "string"},
			"resume":  map[string]any{"type": "boolean"},
		},
		"required": []any{"target", "message"},
	}

	inspectSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":    map[string]any{"type": "string"},
			"kind":      map[string]any{"type": "string", "enum": []any{"digest", "diff_stat", "diff", "stderr", "log", "transcript", "file", "result", "events", "audit", "profile", "placement", "attempts", "rules", "pipeline", "deploy", "incident", "runbook", "snapshot", "blame"}},
			"repo":      map[string]any{"type": "string"},
			"path":      map[string]any{"type": "string"},
			"max_lines": map[string]any{"type": "integer"},
			"offset":    map[string]any{"type": "integer"},
		},
		"required": []any{"kind"},
	}

	memorySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []any{"save", "recall"}},
			"scope":   map[string]any{"type": "string"},
			"key":     map[string]any{"type": "string"},
			"summary": map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer"},
		},
		"required": []any{"action"},
	}

	requestOverrideSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"scope":            map[string]any{"type": "string", "enum": []any{"hold", "session", "machine", "policy"}},
			"target":           map[string]any{"type": "string", "description": "The hold, the task or chat, or the machine"},
			"rules":            map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": anySlice(policy.Rules)}},
			"duration_minutes": map[string]any{"type": "integer", "description": "1-1440, from approval"},
			"reason":           map[string]any{"type": "string"},
		},
		"required": []any{"scope", "target", "duration_minutes", "reason"},
	}

	setPolicySchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target":      map[string]any{"type": "string"},
			"directive":   map[string]any{"type": "string", "enum": []any{"machine.pause", "machine.throttle", "machine.drain", "machine.guardrails", "provider.disable", "autopilot.pause", "end"}},
			"until":       map[string]any{"type": "string", "description": "RFC3339 expiry"},
			"reason":      map[string]any{"type": "string"},
			"constraints": map[string]any{"type": "object"},
		},
		"required": []any{"target", "directive"},
	}
)

const (
	fleetStatusDesc     = "Fleet summary by capability with directives and holds; detail=machines (or machine set): facts, headroom, policy (read-only), load per session; detail=history: a subject's or machine's load."
	backlogDesc         = "Compact table of projects/repos, issues (sid, title, status, lease, blockers), and ad-hoc tasks."
	manageWorkDesc      = "Batch create/update/cancel/requeue issues or tasks. explain: dispatch dry run (where and why); migrate (id, machine, note) moves a task and its work; switch_machine (id=chat, machine) moves an idle chat itself; group: machine=a,b; promote/rollback/apply_runbook (project, id=environment, repo) only ask: a person approves."
	controlDesc         = "Act on an issue, session, machine, project or fleet. allow_wait: a stalled session may wait minutes more. Resume/undrain need the user's confirmation."
	replyDesc           = "Steer a running task, issue or chat with a message."
	memoryDesc          = "Save or recall concise fleet/project/session memory entries."
	requestOverrideDesc = "Break glass: ask the user for a time-boxed exception to holds or machine policy rules. Returns at once; applies only once the user approves."
	setPolicyDesc       = "Set a tightening policy directive. Loosening (end, with the directive as target; raising caps; a less strict guardrail mode) needs request_override."
)

// --- FleetService implementation of SurfaceBackend ---

func workerHasGPU(w WorkerStatusView) bool {
	if g := strings.ToLower(strings.TrimSpace(w.Tags["gpu"])); g != "" && g != "false" && g != "0" && g != "no" {
		return true
	}
	if w.Facts != nil {
		if hasComputeGPU(w.Facts) {
			return true
		}
		for _, k := range []string{"nvidia-smi", "rocm-smi", "cuda"} {
			if strings.TrimSpace(w.Facts.Tools[k]) != "" {
				return true
			}
		}
	}
	return false
}

// hasComputeGPU reports a GPU to place compute work on: any but a small integrated one.
func hasComputeGPU(f *protocol.MachineFacts) bool {
	for _, g := range f.GPUs {
		if !g.Integrated {
			return true
		}
	}
	return false
}

func workerCapabilityKey(w WorkerStatusView) string {
	osArch := strings.TrimSpace(w.OS)
	if w.Arch != "" {
		osArch += "/" + strings.TrimSpace(w.Arch)
	}
	if osArch == "" {
		osArch = "unknown"
	}
	parts := []string{osArch}
	if w.Facts != nil && w.Facts.RAMTotalMB > 0 {
		gb := (w.Facts.RAMTotalMB + 512) / 1024
		if gb > 0 {
			parts = append(parts, fmt.Sprintf("%dGB", gb))
		}
	}
	if workerHasGPU(w) {
		parts = append(parts, "GPU")
	}
	state := "idle"
	switch {
	case w.Status != store.WorkerOnline:
		state = "offline"
	case w.Drained:
		state = "drained"
	case w.ActiveTasks > 0:
		state = "busy"
	}
	parts = append(parts, state)
	return strings.Join(parts, " ")
}

func formatDirectiveLine(d store.Directive) string {
	s := fmt.Sprintf("%s %s %s", d.SID, d.Kind, d.Target)
	if d.Params.MaxConcurrency != nil {
		s += fmt.Sprintf(" max=%d", *d.Params.MaxConcurrency)
	}
	if d.Params.Fallback != "" {
		s += " fallback=" + d.Params.Fallback
	}
	if d.Until != nil {
		s += " until " + d.Until.UTC().Format("15:04Z")
	}
	return s
}

func (s *FleetService) FleetStatusView(ctx context.Context, in FleetStatusInput) (any, error) {
	fs, err := s.FleetStatus(ctx)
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
	switch detail {
	case "machines":
		out := make([]MachineDetailRow, 0, len(fs.Workers))
		for _, w := range fs.Workers {
			if machine != "" && w.ID != machine && w.SID != machine && !strings.EqualFold(w.Name, machine) {
				continue
			}
			out = append(out, machineRow(w))
		}
		return map[string]any{"machines": out}, nil
	case "history":
		subjects, worker, err := historySubjects(in, fs.Workers)
		if err != nil {
			return nil, err
		}
		rng := cmp.Or(in.Range, "12h")
		span, ok := metricRanges[rng]
		if !ok || s.hub == nil {
			return nil, fmt.Errorf("range must be 1h, 12h, 24h, 3d or 1w")
		}
		series, err := s.hub.MetricHistory(ctx, subjects, worker, span)
		if err != nil {
			return nil, err
		}
		return map[string]any{"range": rng, "series": series}, nil
	case "summary":
		counts := map[string]int{}
		online := 0
		for _, w := range fs.Workers {
			if w.Status == store.WorkerOnline {
				online++
			}
			counts[workerCapabilityKey(w)]++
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

		res := FleetSummaryResult{
			Online:      online,
			Total:       len(fs.Workers),
			ActiveTasks: fs.ActiveTasksCount,
			Paused:      fs.Pause.Paused,
			Groups:      groups,
			Capacity:    fs.Capacity.summary(),
		}
		if s.hub != nil {
			res.MachineGroups, res.Scope = s.hub.scopeSummary(ctx, fs.Workers)
			res.Autopilot = s.hub.AutopilotState(ctx).State
			now := s.hub.directiveClock()
			if dirs, err := s.store.ListDirectives(ctx, store.DirectiveFilter{ActiveOnly: true, Now: now, Limit: 20}); err == nil {
				for _, d := range dirs {
					if d.ActiveAt(now) {
						res.Directives = append(res.Directives, formatDirectiveLine(d))
					}
				}
			}
			if holds, err := s.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, Limit: 20}); err == nil {
				for _, hd := range holds {
					if hd.Active() {
						res.Holds = append(res.Holds, fmt.Sprintf("%s %s: %s", hd.SID, s.hub.holdScopeLabel(ctx, hd), oneLine(hd.Summary, 60)))
					}
				}
			}
			// Include exhausted usage windows as usage holds.
			if accts, err := s.hub.agentAccountViews(ctx); err == nil {
				for _, a := range accts {
					if u, exhausted := exhaustedWindow(a.AgentAccount, now); exhausted {
						res.Holds = append(res.Holds, fmt.Sprintf("usage:%s/%s (%s) until %s", a.Agent, a.ID, u.Window, u.ResetsAt))
					}
				}
			}
		}
		return res, nil
	default:
		return nil, fmt.Errorf("invalid detail %q (want summary or machines)", in.Detail)
	}
}

func (s *FleetService) Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var projID string
	if ref := strings.TrimSpace(in.Project); ref != "" {
		if p, err := s.hub.resolveProject(ctx, ref); err == nil {
			projID = p.ID
		} else {
			projID = resolveRef(ctx, s.store, ids.Project, ref)
		}
	}
	parentID := resolveRef(ctx, s.store, ids.Issue, strings.TrimSpace(in.Parent))

	projects, _ := s.store.ListProjects(ctx)
	projNames := map[string]string{}
	reposByProj := map[string][]string{}
	if repos, err := s.store.ListRepos(ctx, projID); err == nil {
		for _, r := range repos {
			for _, pid := range r.ProjectIDs {
				reposByProj[pid] = append(reposByProj[pid], r.SID+":"+r.Name)
			}
		}
	}
	out := BacklogResult{Issues: []BacklogIssueRow{}}
	for _, p := range projects {
		projNames[p.ID] = p.Name
		if projID != "" && p.ID != projID {
			continue
		}
		out.Projects = append(out.Projects, BacklogProjectRow{
			SID:       p.SID,
			Name:      p.Name,
			Autopilot: p.Autopilot,
			Repos:     reposByProj[p.ID],
		})
	}

	issues, err := s.store.ListIssues(ctx, store.IssueFilter{
		ProjectID: projID,
		ParentID:  parentID,
		Status:    strings.TrimSpace(in.Status),
		Limit:     limit,
	})
	if err != nil {
		return BacklogResult{}, err
	}
	edges, _ := s.store.ListIssueEdgesByProject(ctx, projID)
	issueSIDByID := map[string]string{}
	if allIssues, err := s.store.ListIssues(ctx, store.IssueFilter{ProjectID: projID, Limit: 500}); err == nil {
		for _, tk := range allIssues {
			issueSIDByID[tk.ID] = tk.SID
		}
	}
	blockersByIssue := map[string][]string{}
	for _, e := range edges {
		bRef := issueSIDByID[e.BlockedByID]
		if bRef == "" {
			bRef = e.BlockedByID
		}
		blockersByIssue[e.IssueID] = append(blockersByIssue[e.IssueID], bRef)
	}
	workerNames := map[string]string{}
	if workers, err := s.store.ListWorkers(ctx); err == nil {
		for _, w := range workers {
			workerNames[w.ID] = w.Name
		}
	}

	for _, tk := range issues {
		row := BacklogIssueRow{
			SID:      tk.SID,
			ID:       tk.ID,
			Project:  projNames[tk.ProjectID],
			Parent:   issueSIDByID[tk.ParentID],
			Kind:     tk.Kind,
			Title:    tk.Title,
			Status:   tk.Status,
			Priority: tk.Priority,
			Blockers: blockersByIssue[tk.ID],
		}
		if tk.Lease != nil {
			m := workerNames[tk.Lease.WorkerID]
			if m == "" {
				m = tk.Lease.WorkerID
			}
			agent := tk.Hints.Agent
			if tk.Lease.TaskID != "" {
				if t, err := s.store.GetTask(ctx, tk.Lease.TaskID); err == nil && t.Agent != "" {
					agent = t.Agent
				}
			}
			if agent != "" {
				row.Lease = m + "/" + agent
			} else {
				row.Lease = m
			}
		}
		out.Issues = append(out.Issues, row)
	}

	// Include ad-hoc tasks (no issue_id) when not filtering by a specific parent issue.
	if parentID == "" {
		tasks, err := s.ListTasks(ctx, strings.TrimSpace(in.Status), "", limit)
		if err == nil {
			for _, t := range tasks {
				raw, gErr := s.store.GetTask(ctx, t.TaskID)
				if gErr == nil {
					if raw.IssueID != "" {
						continue
					}
					if projID != "" && raw.ProjectID != projID {
						continue
					}
				}
				m := workerNames[t.WorkerID]
				if m == "" {
					m = t.WorkerSID
				}
				title := ""
				if gErr == nil {
					title = raw.Title
					if title == "" {
						title = oneLine(raw.Prompt, 60)
					}
				}
				out.Tasks = append(out.Tasks, BacklogTaskRow{
					SID:       t.TaskSID,
					ID:        t.TaskID,
					Title:     title,
					Status:    t.Status,
					Machine:   m,
					Agent:     t.Agent,
					Milestone: oneLine(t.LastMilestone, 80),
				})
			}
		}
	}
	return out, nil
}

func (s *FleetService) resolveRepoInProject(ctx context.Context, projectID, ref string) (store.Repo, error) {
	return resolveRepoIn(ctx, s.store, projectID, ref)
}

// resolveReposInProject resolves repo refs within projectID to repo ids.
func (s *FleetService) resolveReposInProject(ctx context.Context, projectID string, refs []string) ([]string, error) {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		repo, err := s.resolveRepoInProject(ctx, projectID, ref)
		if err != nil {
			return nil, err
		}
		out = append(out, repo.ID)
	}
	return out, nil
}

// linkIssue adds an issue's blocked_by edges and repo bindings.
func (s *FleetService) linkIssue(ctx context.Context, issueID string, blockers, repoIDs []string) error {
	for _, b := range blockers {
		if err := s.store.AddIssueEdge(ctx, issueID, b); err != nil {
			return err
		}
	}
	for _, repoID := range repoIDs {
		if err := s.store.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: issueID, RepoID: repoID}); err != nil {
			return err
		}
	}
	return nil
}

// resolveRepoIn finds a repo by id, sid, or name within projectID.
func resolveRepoIn(ctx context.Context, st store.Store, projectID, ref string) (store.Repo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Repo{}, store.ErrNotFound
	}
	if id, err := st.ResolveID(ctx, ids.Repo, ref); err == nil {
		return st.GetRepo(ctx, id)
	}
	if r, err := st.GetRepo(ctx, ref); err == nil {
		return r, nil
	}
	repos, err := st.ListRepos(ctx, projectID)
	if err != nil {
		return store.Repo{}, err
	}
	for _, r := range repos {
		if strings.EqualFold(r.Name, ref) {
			return r, nil
		}
	}
	return store.Repo{}, fmt.Errorf("%w: repo %q", store.ErrNotFound, ref)
}

func (s *FleetService) ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if len(in.Items) == 0 {
		return ManageWorkResult{}, errors.New("items must be non-empty")
	}
	out := ManageWorkResult{Action: action, Results: make([]any, 0, len(in.Items))}
	// Track issues created earlier in the same batch by title or SID so blocked_by can reference them.
	batchByRef := map[string]string{}

	resolveBlocker := func(ref string) string {
		ref = strings.TrimSpace(ref)
		if id, ok := batchByRef[ref]; ok {
			return id
		}
		return resolveRef(ctx, s.store, ids.Issue, ref)
	}

	// resolveBlockers resolves blocked_by refs to existing issues, before anything is written.
	resolveBlockers := func(refs []string) ([]string, error) {
		out := make([]string, 0, len(refs))
		for _, ref := range refs {
			id := resolveBlocker(ref)
			if _, err := s.store.GetIssue(ctx, id); err != nil {
				return nil, fmt.Errorf("blocked_by %q: %w", ref, err)
			}
			out = append(out, id)
		}
		return out, nil
	}

	resolveProjID := func(ref string) (string, error) {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return store.DefaultProjectID, nil
		}
		p, err := s.hub.resolveProject(ctx, ref)
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}

	if err := checkWorkItemFields(action, in.Items); err != nil {
		return out, err
	}

	switch action {
	case "create":
		for _, item := range in.Items {
			projID, err := resolveProjID(item.Project)
			if err != nil {
				return out, err
			}
			parentID := ""
			if strings.TrimSpace(item.Parent) != "" {
				parentID = resolveBlocker(item.Parent)
			}
			var acc []store.AcceptanceItem
			for _, line := range item.Acceptance {
				if line = strings.TrimSpace(line); line != "" {
					acc = append(acc, store.AcceptanceItem{Text: line})
				}
			}
			var hints store.IssueHints
			applyWorkItemHints(&hints, item)
			blockers, err := resolveBlockers(item.BlockedBy)
			if err != nil {
				return out, err
			}
			repoIDs, err := s.resolveReposInProject(ctx, projID, item.Repos)
			if err != nil {
				return out, err
			}
			tk, err := s.store.CreateIssue(ctx, store.Issue{
				ProjectID:  projID,
				ParentID:   parentID,
				Kind:       item.Kind,
				Title:      item.Title,
				Body:       item.Body,
				Acceptance: acc,
				Labels:     item.Labels,
				Priority:   item.Priority,
				Status:     item.Status,
				Hints:      hints,
				VerifyCmd:  strings.TrimSpace(item.VerifyCmd),
			})
			if err != nil {
				return out, err
			}
			batchByRef[tk.SID] = tk.ID
			batchByRef[tk.Title] = tk.ID
			if err := s.linkIssue(ctx, tk.ID, blockers, repoIDs); err != nil {
				return out, err
			}
			s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
			s.hub.pulseIssueDecompositionCheck(ctx, tk)
			if tk.Status == store.IssueStatusReady {
				s.hub.kickScheduler()
			}
			out.Results = append(out.Results, map[string]any{"id": tk.ID, "sid": tk.SID, "title": tk.Title, "status": tk.Status})
		}

	case "update":
		for _, item := range in.Items {
			id := resolveRef(ctx, s.store, ids.Issue, strings.TrimSpace(item.ID))
			if id == "" {
				return out, errors.New("id is required for update")
			}
			cur, err := s.store.GetIssue(ctx, id)
			if err != nil {
				return out, err
			}
			projID := cur.ProjectID
			if projRef := strings.TrimSpace(item.Project); projRef != "" {
				if projID, err = resolveProjID(projRef); err != nil {
					return out, err
				}
			}
			parentID := ""
			if item.Parent != "" {
				parentID = resolveBlocker(item.Parent)
			}
			blockers, err := resolveBlockers(item.BlockedBy)
			if err != nil {
				return out, err
			}
			repoIDs, err := s.resolveReposInProject(ctx, projID, item.Repos)
			if err != nil {
				return out, err
			}
			var acc []store.AcceptanceItem
			for _, line := range item.Acceptance {
				if line = strings.TrimSpace(line); line != "" {
					acc = append(acc, store.AcceptanceItem{Text: line})
				}
			}
			if item.Status != "" && !store.ValidIssueStatus(strings.ToLower(strings.TrimSpace(item.Status))) {
				return out, fmt.Errorf("%w: unknown status %q", store.ErrInvalidWork, item.Status)
			}
			var prevProjectID string
			updated, _, err := store.MutateIssue(ctx, s.store, id, func(tk *store.Issue) (bool, error) {
				prevProjectID = tk.ProjectID
				if strings.TrimSpace(item.Project) != "" {
					tk.ProjectID = projID
				}
				if item.Parent != "" {
					tk.ParentID = parentID
				}
				if item.Kind != "" {
					tk.Kind = item.Kind
				}
				if item.Title != "" {
					tk.Title = item.Title
				}
				if item.Body != "" {
					tk.Body = item.Body
				}
				if item.Priority != "" {
					tk.Priority = item.Priority
				}
				if item.VerifyCmd != "" {
					tk.VerifyCmd = strings.TrimSpace(item.VerifyCmd)
				}
				applyWorkItemHints(&tk.Hints, item)
				if len(item.Labels) > 0 {
					tk.Labels = item.Labels
				}
				if len(item.Acceptance) > 0 {
					tk.Acceptance = acc
				}
				return true, nil
			})
			if err != nil {
				return out, err
			}
			if err := s.linkIssue(ctx, updated.ID, blockers, repoIDs); err != nil {
				return out, err
			}
			s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
			if updated.ProjectID != prevProjectID {
				s.hub.broadcastMovedSubtree(ctx, updated)
			}
			if item.Status != "" {
				if updated, err = s.hub.setIssueStatus(ctx, updated.ID, item.Status, false); err != nil {
					return out, err
				}
			}
			s.hub.pulseIssueDecompositionCheck(ctx, updated)
			if updated.Status == store.IssueStatusReady {
				s.hub.kickScheduler()
			}
			out.Results = append(out.Results, map[string]any{"id": updated.ID, "sid": updated.SID, "title": updated.Title, "status": updated.Status})
		}

	case "cancel":
		for _, item := range in.Items {
			ref := strings.TrimSpace(item.ID)
			if ref == "" {
				return out, errors.New("id is required for cancel")
			}
			tkID := resolveRef(ctx, s.store, ids.Issue, ref)
			if _, err := s.store.GetIssue(ctx, tkID); err == nil {
				updated, err := s.hub.CancelIssue(ctx, tkID, item.Note)
				if err != nil {
					return out, err
				}
				out.Results = append(out.Results, map[string]any{"id": updated.ID, "sid": updated.SID, "status": updated.Status})
				continue
			}
			res, err := s.CancelTask(ctx, ref)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "requeue":
		for _, item := range in.Items {
			res, err := s.RequeueTask(ctx, item.ID, item.Note)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "dispatch", "explain":
		for _, item := range in.Items {
			projID, err := resolveProjID(item.Project)
			if err != nil {
				return out, err
			}
			req := s.dispatchRequestFor(ctx, projID, item)
			req.DryRun = action == "explain"
			res, err := s.DispatchTask(ctx, req)
			if err != nil {
				return out, err
			}
			if req.DryRun && res.Placement != nil {
				out.Results = append(out.Results, res.Placement)
				continue
			}
			out.Results = append(out.Results, res)
		}

	case "apply_runbook":
		for _, item := range in.Items {
			res, err := s.runbookRequest(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "promote", "rollback":
		for _, item := range in.Items {
			res, err := s.deployRequest(ctx, action, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "migrate":
		for _, item := range in.Items {
			res, err := s.migrateItem(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "switch_machine":
		for _, item := range in.Items {
			res, err := s.switchItem(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		}

	case "label", "unlabel":
		for _, item := range in.Items {
			m := strings.TrimSpace(item.Machine)
			if m == "" || len(item.Labels) == 0 {
				return out, errors.New(action + " needs machine and labels")
			}
			id := s.hub.resolveMachine(ctx, m)
			labels, err := s.hub.labelMachine(ctx, id, item.Labels, action == "unlabel")
			if errors.Is(err, store.ErrNotFound) {
				return out, fmt.Errorf("no machine %q", m)
			}
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, machineLabelsUpdate{WorkerID: id, Labels: labels})
		}

	case "group":
		for _, item := range in.Items {
			id := ""
			if ref := strings.TrimSpace(item.ID); ref != "" {
				g, err := s.hub.findGroup(ctx, ref)
				if err != nil {
					return out, err
				}
				id = g.ID
			}
			g, err := s.hub.saveGroup(ctx, id, item.Title, item.groupMachines())
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, g)
		}

	case "ungroup":
		for _, item := range in.Items {
			g, err := s.hub.findGroup(ctx, cmpOr(strings.TrimSpace(item.ID), strings.TrimSpace(item.Title)))
			if err != nil {
				return out, err
			}
			if err := s.store.DeleteMachineGroup(ctx, g.ID); err != nil {
				return out, err
			}
			s.hub.broadcastMachineGroups(ctx)
			out.Results = append(out.Results, map[string]any{"ok": true, "deleted": g.Name})
		}

	case "create_project":
		for _, item := range in.Items {
			name := strings.TrimSpace(item.Title)
			if name == "" {
				name = strings.TrimSpace(item.Project)
			}
			if name == "" {
				return out, errors.New("title (project name) is required for create_project")
			}
			deliveryMode := strings.TrimSpace(item.DeliveryMode)
			if !store.ValidDeliveryMode(deliveryMode) {
				return out, fmt.Errorf("invalid delivery_mode %q", deliveryMode)
			}
			sid, err := s.store.NewSID(ctx, ids.Project)
			if err != nil {
				return out, err
			}
			proj := store.Project{
				ID:           ids.UUID(),
				SID:          sid,
				Name:         name,
				DeliveryMode: deliveryMode,
				CreatedAt:    time.Now().UTC(),
			}
			if err := s.store.CreateProject(ctx, proj); err != nil {
				return out, err
			}
			s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
			s.hub.broadcastAutopilotUpdate(ctx)
			out.Results = append(out.Results, proj)
		}

	case "add_repo":
		for _, item := range in.Items {
			projID, err := resolveProjID(item.Project)
			if err != nil {
				return out, err
			}
			remoteURL := strings.TrimSpace(item.RemoteURL)
			if remoteURL == "" {
				return out, errors.New("remote_url is required for add_repo")
			}
			// If a repo with the same normalized remote_url already exists, link it to
			// projID instead of failing or duplicating.
			if existing, err := s.store.GetRepoByRemoteURL(ctx, remoteURL); err == nil {
				if err := s.store.LinkRepoToProject(ctx, projID, existing.ID); err != nil {
					return out, err
				}
				updated, err := s.store.GetRepo(ctx, existing.ID)
				if err != nil {
					return out, err
				}
				s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, updated)
				out.Results = append(out.Results, updated)
				continue
			} else if !errors.Is(err, store.ErrNotFound) {
				return out, err
			}
			name := strings.TrimSpace(item.Title)
			if name == "" {
				name = strings.TrimSpace(item.Repo)
			}
			if name == "" {
				name = deriveRepoName(remoteURL)
			}
			sid, err := s.store.NewSID(ctx, ids.Repo)
			if err != nil {
				return out, err
			}
			repo := store.Repo{
				ID:            ids.UUID(),
				SID:           sid,
				ProjectIDs:    []string{projID},
				Name:          name,
				RemoteURL:     remoteURL,
				DefaultBranch: strings.TrimSpace(item.DefaultBranch),
				DeliveryMode:  strings.TrimSpace(item.DeliveryMode),
				CreatedAt:     time.Now().UTC(),
			}
			if err := s.store.CreateRepo(ctx, repo); err != nil {
				return out, err
			}
			s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
			out.Results = append(out.Results, repo)
		}

	default:
		return out, fmt.Errorf("invalid manage_work action %q", in.Action)
	}
	return out, nil
}

func splitVetoReason(raw string) (reason, note string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "other", ""
	}
	if _, ok := vetoReasons[raw]; ok {
		return raw, ""
	}
	if head, tail, ok := strings.Cut(raw, ":"); ok {
		head = strings.TrimSpace(head)
		if _, known := vetoReasons[head]; known {
			return head, strings.TrimSpace(tail)
		}
	}
	return "other", raw
}

func (s *FleetService) Control(ctx context.Context, in ControlInput, confirm confirmFunc) (any, error) {
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	action := strings.ToLower(strings.TrimSpace(in.Action))
	target := strings.TrimSpace(in.Target)

	needConfirm := func(question string) error {
		if confirm == nil {
			return errNeedsUI
		}
		return confirm(ctx, question)
	}

	switch scope {
	case "fleet":
		switch action {
		case "pause":
			return s.hub.PauseEverything(ctx)
		case "stop":
			return s.hub.StopEverything(ctx, in.GraceS)
		case "resume":
			if err := needConfirm("Resume everything (restart dispatching and resume what Pause everything suspended)?"); err != nil {
				return nil, err
			}
			return s.hub.ResumeEverything(ctx)
		case "autopilot_play":
			return s.hub.Autopilot(ctx, AutopilotInput{Action: "play"})
		case "autopilot_pause":
			return s.hub.Autopilot(ctx, AutopilotInput{Action: "pause"})
		default:
			return nil, fmt.Errorf("unsupported action %q for scope fleet", in.Action)
		}

	case "project":
		switch action {
		case "autopilot_play":
			return s.hub.Autopilot(ctx, AutopilotInput{Project: target, Action: "play"})
		case "autopilot_pause", "pause":
			return s.hub.Autopilot(ctx, AutopilotInput{Project: target, Action: "pause"})
		case "stop":
			if target == "" {
				return nil, errors.New("target (project id, sid or name) is required for scope project stop")
			}
			return s.hub.StopProject(ctx, target, in.Reason, in.GraceS)
		default:
			return nil, fmt.Errorf("unsupported action %q for scope project", in.Action)
		}

	case "machine":
		if target == "" {
			return nil, errors.New("target (machine id, sid or name) is required for scope machine")
		}
		workerID := s.hub.resolveMachine(ctx, target)
		switch action {
		case "drain":
			return s.hub.DrainWorker(ctx, workerID, true)
		case "undrain":
			if err := needConfirm("Undrain " + target + " so it accepts new work again?"); err != nil {
				return nil, err
			}
			return s.hub.DrainWorker(ctx, workerID, false)
		case "suspend", "pause":
			return s.hub.SuspendAll(ctx, workerID)
		case "resume":
			if err := needConfirm("Resume suspended sessions on " + target + "?"); err != nil {
				return nil, err
			}
			return s.hub.ResumeAll(ctx, workerID)
		case "stop":
			return s.hub.StopAllWithGrace(ctx, workerID, in.GraceS)
		default:
			return nil, fmt.Errorf("unsupported action %q for scope machine", in.Action)
		}

	case "session":
		if target == "" {
			return nil, errors.New("target (task or chat id/sid) is required for scope session")
		}
		taskID := resolveRef(ctx, s.store, ids.Task, target)
		if action == "allow_wait" {
			chatID := resolveRef(ctx, s.store, ids.Chat, target)
			if cs, err := s.store.GetChatSessionByTaskID(ctx, taskID); err == nil {
				chatID = cs.ID
			}
			return s.hub.stallAllowWait(ctx, chatID, in.Minutes, in.Reason)
		}
		if t, err := s.store.GetTask(ctx, taskID); err == nil {
			switch action {
			case "suspend", "pause":
				return s.hub.suspendTask(ctx, t, store.SuspendedByUser)
			case "resume":
				if err := needConfirm("Resume suspended session " + target + "?"); err != nil {
					return nil, err
				}
				return s.hub.resumeTask(ctx, t)
			case "stop":
				return s.hub.cancelTaskWithGrace(ctx, t.ID, in.Reason, in.GraceS)
			case "veto":
				reason, note := splitVetoReason(in.Reason)
				return s.hub.VetoTask(ctx, t.ID, reason, note)
			default:
				return nil, fmt.Errorf("unsupported action %q for scope session", in.Action)
			}
		}
		chatID := resolveRef(ctx, s.store, ids.Chat, target)
		cs, err := s.store.GetChatSession(ctx, chatID)
		if err != nil {
			return nil, fmt.Errorf("session %q not found", target)
		}
		switch action {
		case "suspend", "pause":
			updated, err := s.hub.suspendChat(ctx, cs, store.SuspendedByUser)
			return chatActionResult(updated), err
		case "resume":
			if err := needConfirm("Resume suspended session " + target + "?"); err != nil {
				return nil, err
			}
			updated, err := s.hub.resumeChat(ctx, cs)
			return chatActionResult(updated), err
		case "stop":
			updated, err := s.hub.StopChatWithGrace(ctx, cs.ID, in.GraceS)
			return chatActionResult(updated), err
		case "veto":
			reason, note := splitVetoReason(in.Reason)
			updated, err := s.hub.VetoChat(ctx, cs.ID, reason, note)
			return chatActionResult(updated), err
		default:
			return nil, fmt.Errorf("unsupported action %q for scope session", in.Action)
		}

	case "issue":
		if target == "" {
			return nil, errors.New("target (issue id or sid) is required for scope issue")
		}
		tkID := resolveRef(ctx, s.store, ids.Issue, target)
		tk, err := s.store.GetIssue(ctx, tkID)
		if err != nil {
			return nil, err
		}
		switch action {
		case "allow_wait":
			if tk.Lease == nil || tk.Lease.TaskID == "" {
				return nil, fmt.Errorf("issue %s has no running session", tk.SID)
			}
			cs, err := s.store.GetChatSessionByTaskID(ctx, tk.Lease.TaskID)
			if err != nil {
				return nil, fmt.Errorf("issue %s runs no agent chat", tk.SID)
			}
			return s.hub.stallAllowWait(ctx, cs.ID, in.Minutes, in.Reason)
		case "stop":
			return s.hub.CancelIssueWithGrace(ctx, tk.ID, in.Reason, in.GraceS)
		case "pause", "suspend":
			if tk.Lease == nil || tk.Lease.TaskID == "" {
				return nil, fmt.Errorf("issue %s has no running session to suspend", tk.SID)
			}
			return s.hub.SuspendTask(ctx, tk.Lease.TaskID)
		case "resume":
			if tk.Lease == nil || tk.Lease.TaskID == "" {
				return nil, fmt.Errorf("issue %s has no suspended session to resume", tk.SID)
			}
			if err := needConfirm("Resume suspended issue " + tk.SID + "?"); err != nil {
				return nil, err
			}
			return s.hub.ResumeTask(ctx, tk.Lease.TaskID)
		case "veto":
			reason, note := splitVetoReason(in.Reason)
			if tk.Lease != nil && tk.Lease.TaskID != "" {
				if _, err := s.hub.VetoTask(ctx, tk.Lease.TaskID, reason, note); err != nil {
					return nil, err
				}
			}
			return s.hub.CancelIssue(ctx, tk.ID, in.Reason)
		default:
			return nil, fmt.Errorf("unsupported action %q for scope issue", in.Action)
		}

	default:
		return nil, fmt.Errorf("invalid scope %q (want issue, session, machine, project, or fleet)", in.Scope)
	}
}

func (s *FleetService) Reply(ctx context.Context, in ReplyInput, confirm confirmFunc) (any, error) {
	target := strings.TrimSpace(in.Target)
	msg := in.Message
	if target == "" {
		return nil, errors.New("target is required")
	}
	if strings.TrimSpace(msg) == "" {
		return nil, errors.New("message is required")
	}

	// 1. Question target: enforce answer_question delegation rules.
	qID := resolveRef(ctx, s.store, ids.Question, target)
	if q, err := s.store.GetQuestion(ctx, qID); err == nil {
		return s.replyToQuestion(ctx, q, msg)
	}

	// 2. Task target (direct or via issue).
	taskID := resolveRef(ctx, s.store, ids.Task, target)
	if t, err := s.store.GetTask(ctx, taskID); err == nil {
		return s.replyToTask(ctx, t, msg, in.Resume, confirm)
	}
	tkID := resolveRef(ctx, s.store, ids.Issue, target)
	if tk, err := s.store.GetIssue(ctx, tkID); err == nil {
		if tk.Lease != nil && tk.Lease.TaskID != "" {
			if t, tErr := s.store.GetTask(ctx, tk.Lease.TaskID); tErr == nil {
				return s.replyToTask(ctx, t, msg, in.Resume, confirm)
			}
		}
		return nil, fmt.Errorf("issue %s has no active task to reply to", tk.SID)
	}

	// 3. Chat target: check for pending question first, then resume if requested.
	chatID := resolveRef(ctx, s.store, ids.Chat, target)
	if cs, err := s.store.GetChatSession(ctx, chatID); err == nil {
		if qs, qErr := s.store.ListQuestions(ctx, store.QuestionFilter{Statuses: []string{store.QuestionOpen, store.QuestionDelegated}, Limit: 50}); qErr == nil {
			for _, q := range qs {
				if q.ChatID == cs.ID {
					return s.replyToQuestion(ctx, q, msg)
				}
			}
		}
		if cs.Status == protocol.ChatStatusSuspended && in.Resume {
			if confirm == nil {
				return nil, errNeedsUI
			}
			if err := confirm(ctx, "Resume suspended chat "+cs.SID+"?"); err != nil {
				return nil, err
			}
			// Send with the session as resumed, not the suspended copy read above.
			if cs, err = s.hub.resumeChat(ctx, cs); err != nil {
				return nil, err
			}
		}
		if err := s.hub.sendAgentChat(ctx, cs, chatSendRequest{SessionID: cs.ID, Content: msg}); err != nil {
			return nil, err
		}
		return chatActionResult(cs), nil
	}

	return nil, fmt.Errorf("target %q not found", target)
}

func (s *FleetService) replyToQuestion(ctx context.Context, q store.Question, msg string) (any, error) {
	o, ok := chatOriginFrom(ctx)
	if !ok || !o.orchestrator || o.id == "" {
		return nil, fmt.Errorf("question %s can only be answered by the user (or by the Orchestrator chat when delegated via 'Let the orchestrator decide')", q.SID)
	}
	in := answerQuestionInput{
		Question:  q.ID,
		Rationale: "Decided via reply: " + oneLine(msg, 160),
	}
	trimmed := strings.TrimSpace(msg)
	matchedOpt := false
	for i, opt := range q.Options {
		if strings.EqualFold(opt.Label, trimmed) || trimmed == strconv.Itoa(i+1) || strings.EqualFold(opt.ID, trimmed) {
			in.Option = trimmed
			matchedOpt = true
			break
		}
	}
	if !matchedOpt {
		in.Text = trimmed
	}
	out, err := s.hub.decideDelegated(ctx, o.id, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "question": q.SID, "message": out}, nil
}

func (s *FleetService) replyToTask(ctx context.Context, t store.Task, msg string, resume bool, confirm confirmFunc) (ActionResult, error) {
	if t.Status == protocol.TaskStatusSuspended && resume {
		if confirm == nil {
			return ActionResult{}, errNeedsUI
		}
		if err := confirm(ctx, "Resume suspended task "+t.SID+"?"); err != nil {
			return ActionResult{}, err
		}
		if _, err := s.hub.resumeTask(ctx, t); err != nil {
			return ActionResult{}, err
		}
	}
	return s.SteerTask(ctx, t.ID, msg, true)
}

func (s *FleetService) Memory(ctx context.Context, in MemoryInput) (any, error) {
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "save":
		key := strings.TrimSpace(in.Key)
		summary := strings.TrimSpace(in.Summary)
		if key == "" || summary == "" {
			return nil, errors.New("key and summary are required for memory save")
		}
		scope := strings.TrimSpace(in.Scope)
		if scope == "" {
			scope = "fleet"
		}
		if err := s.SaveMemory(ctx, scope, key, summary); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "scope": scope, "key": key}, nil
	case "recall":
		entries, err := s.RecallMemory(ctx, strings.TrimSpace(in.Scope), in.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"entries": entries}, nil
	default:
		return nil, fmt.Errorf("invalid memory action %q (want save or recall)", in.Action)
	}
}

// --- serverControlPlane audit-actor wrappers ---

func (b serverControlPlane) FleetStatusView(ctx context.Context, in FleetStatusInput) (any, error) {
	return b.FleetService.FleetStatusView(ctx, in)
}

func (b serverControlPlane) Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error) {
	return b.FleetService.Backlog(ctx, in)
}

func (b serverControlPlane) ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error) {
	return b.FleetService.ManageWork(withDefaultAuditActor(ctx, auditSourceMCP, auditSourceMCP), in)
}

func (b serverControlPlane) Control(ctx context.Context, in ControlInput, confirm confirmFunc) (any, error) {
	return b.FleetService.Control(withDefaultAuditActor(ctx, auditSourceMCP, auditSourceMCP), in, confirm)
}

func (b serverControlPlane) Reply(ctx context.Context, in ReplyInput, confirm confirmFunc) (any, error) {
	return b.FleetService.Reply(withDefaultAuditActor(ctx, auditSourceMCP, auditSourceMCP), in, confirm)
}

func (b serverControlPlane) Memory(ctx context.Context, in MemoryInput) (any, error) {
	return b.FleetService.Memory(ctx, in)
}

// --- RemoteFleetClient implementation of SurfaceBackend + InspectBackend ---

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
			out = append(out, machineRow(w))
		}
		return map[string]any{"machines": out}, nil
	}
	if detail == "history" {
		subjects, worker, err := historySubjects(in, fs.Workers)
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
		counts[workerCapabilityKey(w)]++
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
		Capacity:    fs.Capacity.summary(),
	}, nil
}

func (c *RemoteFleetClient) Backlog(ctx context.Context, in BacklogInput) (BacklogResult, error) {
	q := url.Values{}
	if in.Project != "" {
		q.Set("project_id", in.Project)
	}
	if in.Parent != "" {
		q.Set("parent_id", in.Parent)
	}
	if in.Status != "" {
		q.Set("status", in.Status)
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
	if tasks, err := c.ListTasks(ctx, in.Status, "", in.Limit); err == nil {
		for _, t := range tasks {
			out.Tasks = append(out.Tasks, BacklogTaskRow{
				SID: t.TaskSID, ID: t.TaskID, Status: t.Status,
				Machine: t.WorkerSID, Agent: t.Agent, Milestone: oneLine(t.LastMilestone, 80),
			})
		}
	}
	return out, nil
}

func (c *RemoteFleetClient) ManageWork(ctx context.Context, in ManageWorkInput) (ManageWorkResult, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	out := ManageWorkResult{Action: action, Results: make([]any, 0, len(in.Items))}
	if err := checkWorkItemFields(action, in.Items); err != nil {
		return out, err
	}
	for _, item := range in.Items {
		switch action {
		case "create":
			var tk store.Issue
			if err := c.doJSON(ctx, http.MethodPost, "/api/issues", map[string]any{
				"project_id": item.Project, "parent_id": item.Parent, "kind": item.Kind,
				"title": item.Title, "body": item.Body, "priority": item.Priority,
				"status": item.Status, "labels": item.Labels, "verify_cmd": item.VerifyCmd,
			}, &tk); err != nil {
				return out, err
			}
			out.Results = append(out.Results, tk)
		case "update":
			var tk store.Issue
			var h store.IssueHints
			if item.Hints != nil {
				h = *item.Hints
			}
			if item.Agent != "" || item.Model != "" || item.Machine != "" {
				applyWorkItemHints(&h, item)
				item.Hints = &h
			}
			// The REST patch moves an issue with project_id.
			patch := struct {
				WorkItemInput `json:",inline"`
				ProjectID     string `json:"project_id,omitempty"`
			}{item, item.Project}
			if err := c.doJSON(ctx, http.MethodPatch, "/api/issues/"+url.PathEscape(item.ID), patch, &tk); err != nil {
				return out, err
			}
			out.Results = append(out.Results, tk)
		case "cancel":
			var res any
			if err := c.doJSON(ctx, http.MethodPost, "/api/issues/"+url.PathEscape(item.ID)+"/cancel", map[string]string{"note": item.Note}, &res); err != nil {
				ar, tErr := c.CancelTask(ctx, item.ID)
				if tErr != nil {
					return out, err
				}
				res = ar
			}
			out.Results = append(out.Results, res)
		case "requeue":
			res, err := c.remoteRequeue(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		case "migrate":
			res, err := c.remoteMigrate(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		case "switch_machine":
			res, err := c.remoteSwitch(ctx, item)
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		case "promote", "rollback":
			if strings.TrimSpace(item.ID) == "" {
				return out, fmt.Errorf("%s needs id: the environment (and project when id is its name)", action)
			}
			q := ""
			if p := strings.TrimSpace(item.Project); p != "" {
				q = "?project=" + url.QueryEscape(p)
			}
			var v deploy.DeployView
			if err := c.doJSON(ctx, http.MethodPost, "/api/environments/"+url.PathEscape(strings.TrimSpace(item.ID))+"/"+action+q, map[string]any{}, &v); err != nil {
				return out, err
			}
			out.Results = append(out.Results, deployResult(v))
		case "apply_runbook":
			if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Repo) == "" {
				return out, errors.New(runbookRequestMsg)
			}
			var v runbook.ApplicationView
			path := "/api/projects/" + url.PathEscape(strings.TrimSpace(item.Project)) + "/runbooks/" + url.PathEscape(strings.TrimSpace(item.Repo)) + "/apply"
			if err := c.doJSON(ctx, http.MethodPost, path, map[string]any{"environment": strings.TrimSpace(item.ID)}, &v); err != nil {
				return out, err
			}
			out.Results = append(out.Results, runbookResult(v))
		case "dispatch", "explain":
			req := DispatchRequest{
				ProjectID:      item.Project,
				IssueID:        item.ID,
				Title:          item.Title,
				Agent:          item.Agent,
				Model:          item.Model,
				RepoPath:       firstNonEmpty(item.Repo, "~"),
				Prompt:         item.Prompt,
				Mode:           item.Mode,
				Kind:           item.Kind,
				WorkKey:        item.WorkKey,
				Requirements:   item.Requirements,
				WorkerSelector: WorkerSelector{WorkerID: item.Machine},
			}
			var res any
			var err error
			if action == "explain" {
				res, err = c.remoteExplain(ctx, req)
			} else {
				res, err = c.DispatchTask(ctx, req)
			}
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		case "create_project":
			var p store.Project
			if err := c.doJSON(ctx, http.MethodPost, "/api/projects", map[string]any{
				"name": firstNonEmpty(item.Title, item.Project), "delivery_mode": item.DeliveryMode,
			}, &p); err != nil {
				return out, err
			}
			out.Results = append(out.Results, p)
		case "add_repo":
			var r store.Repo
			proj := firstNonEmpty(item.Project, store.DefaultProjectID)
			if err := c.doJSON(ctx, http.MethodPost, "/api/projects/"+url.PathEscape(proj)+"/repos", map[string]any{
				"name": firstNonEmpty(item.Title, item.Repo), "remote_url": item.RemoteURL,
				"default_branch": item.DefaultBranch,
			}, &r); err != nil {
				return out, err
			}
			out.Results = append(out.Results, r)
		case "label", "unlabel":
			if strings.TrimSpace(item.Machine) == "" || len(item.Labels) == 0 {
				return out, errors.New(action + " needs machine and labels")
			}
			var res machineLabelsUpdate
			base := "/api/workers/" + url.PathEscape(strings.TrimSpace(item.Machine)) + "/labels"
			for _, l := range item.Labels {
				var err error
				if action == "label" {
					err = c.doJSON(ctx, http.MethodPost, base, map[string]string{"label": l}, &res)
				} else {
					err = c.doJSON(ctx, http.MethodDelete, base+"/"+url.PathEscape(l), nil, &res)
				}
				if err != nil {
					return out, err
				}
			}
			out.Results = append(out.Results, res)
		case "group", "ungroup":
			ref := strings.TrimSpace(item.ID)
			if action == "ungroup" {
				ref = firstNonEmpty(ref, strings.TrimSpace(item.Title))
			}
			id := ""
			if ref != "" {
				var list struct {
					Groups []store.MachineGroup `json:"groups"`
				}
				if err := c.doJSON(ctx, http.MethodGet, "/api/machine-groups", nil, &list); err != nil {
					return out, err
				}
				for _, g := range list.Groups {
					if g.ID == ref || strings.EqualFold(g.Name, ref) {
						id = g.ID
					}
				}
				if id == "" {
					return out, fmt.Errorf("no machine group %q", ref)
				}
			}
			var res any
			var err error
			switch {
			case action == "ungroup":
				err = c.doJSON(ctx, http.MethodDelete, "/api/machine-groups/"+url.PathEscape(id), nil, &res)
			case id == "":
				err = c.doJSON(ctx, http.MethodPost, "/api/machine-groups", map[string]any{"name": item.Title, "worker_ids": item.groupMachines()}, &res)
			default:
				err = c.doJSON(ctx, http.MethodPut, "/api/machine-groups/"+url.PathEscape(id), map[string]any{"name": item.Title, "worker_ids": item.groupMachines()}, &res)
			}
			if err != nil {
				return out, err
			}
			out.Results = append(out.Results, res)
		default:
			return out, fmt.Errorf("invalid manage_work action %q", in.Action)
		}
	}
	return out, nil
}

func (c *RemoteFleetClient) Control(ctx context.Context, in ControlInput, confirm confirmFunc) (any, error) {
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "resume" || action == "undrain" {
		if confirm == nil {
			return nil, errNeedsUI
		}
		if err := confirm(ctx, fmt.Sprintf("%s %s %s?", action, scope, in.Target)); err != nil {
			return nil, err
		}
	}
	switch scope {
	case "fleet":
		switch action {
		case "pause":
			return c.PauseEverything(ctx)
		case "stop":
			var res FleetPauseState
			return res, c.doJSON(ctx, http.MethodPost, "/api/fleet/stop", map[string]any{"grace_s": in.GraceS}, &res)
		case "resume":
			return c.ResumeEverything(ctx)
		case "autopilot_play":
			return c.Autopilot(ctx, AutopilotInput{Action: "play"})
		case "autopilot_pause":
			return c.Autopilot(ctx, AutopilotInput{Action: "pause"})
		}
	case "project":
		switch action {
		case "autopilot_play":
			return c.Autopilot(ctx, AutopilotInput{Project: in.Target, Action: "play"})
		case "autopilot_pause", "pause":
			return c.Autopilot(ctx, AutopilotInput{Project: in.Target, Action: "pause"})
		case "stop":
			var res ProjectStopResult
			return res, c.doJSON(ctx, http.MethodPost, "/api/projects/"+url.PathEscape(in.Target)+"/stop", map[string]any{"grace_s": in.GraceS, "reason": in.Reason}, &res)
		}
	case "machine":
		switch action {
		case "drain":
			t := true
			return c.DrainMachine(ctx, DrainInput{Machine: in.Target, Drained: &t})
		case "undrain":
			f := false
			return c.DrainMachine(ctx, DrainInput{Machine: in.Target, Drained: &f})
		case "stop":
			var res WorkerControlResult
			return res, c.doJSON(ctx, http.MethodPost, "/api/workers/"+url.PathEscape(in.Target)+"/stop-all", map[string]any{"grace_s": in.GraceS}, &res)
		}
	case "session":
		switch action {
		case "suspend", "pause":
			return c.SuspendSession(ctx, SessionRefInput{TaskID: in.Target})
		case "resume":
			return c.ResumeSession(ctx, SessionRefInput{TaskID: in.Target})
		case "stop":
			var res ActionResult
			if err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(in.Target)+"/cancel", map[string]any{"grace_s": in.GraceS}, &res); err == nil {
				return res, nil
			}
			var chatRes map[string]any
			return chatRes, c.doJSON(ctx, http.MethodPost, "/api/chats/"+url.PathEscape(in.Target)+"/stop", map[string]any{"grace_s": protocol.NormalizeStopGraceS(in.GraceS)}, &chatRes)
		case "veto":
			reason, note := splitVetoReason(in.Reason)
			return c.VetoTask(ctx, VetoInput{TaskID: in.Target, Reason: reason, Note: note})
		}
	case "issue":
		if action == "stop" {
			var res any
			return res, c.doJSON(ctx, http.MethodPost, "/api/issues/"+url.PathEscape(in.Target)+"/cancel", map[string]any{"note": in.Reason, "grace_s": in.GraceS}, &res)
		}
	}
	return nil, fmt.Errorf("unsupported control scope=%q action=%q", in.Scope, in.Action)
}

func (c *RemoteFleetClient) Reply(ctx context.Context, in ReplyInput, _ confirmFunc) (any, error) {
	return c.SteerTask(ctx, in.Target, in.Message, true)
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
		applyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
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
		applyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
		return res, nil
	case protocol.InspectKindAttempts:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errAttemptsTarget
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
			return InspectResult{}, errors.New(incidentTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindRunbook:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New(runbookTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindSnapshot:
		if strings.TrimSpace(req.Target) == "" {
			return InspectResult{}, errors.New(snapshotTargetMsg)
		}
		return c.remoteInspect(ctx, kind, req)
	case protocol.InspectKindBlame:
		if strings.TrimSpace(req.Path) == "" {
			return InspectResult{}, errors.New(blameTargetMsg)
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
		applyPage(&res, protocol.PageText(string(b), req.MaxLines, req.Offset))
		return res, nil
	case protocol.InspectKindDigest, protocol.InspectKindDiffStat, protocol.InspectKindDiff,
		protocol.InspectKindStderr, protocol.InspectKindLog, protocol.InspectKindTranscript,
		protocol.InspectKindFile, protocol.InspectKindProfile, protocol.InspectKindPlacement:
		// The hub's inspect route reads them.
	}
	return c.remoteInspect(ctx, kind, req)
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

// --- MCP Registration ---

func registerSurfaceToolsWithProfile(srv *mcp.Server, b SurfaceBackend, confirm confirmFunc, profile SurfaceProfile) {
	if profile.Allows("fleet_status") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "fleet_status",
			Description: fleetStatusDesc,
			InputSchema: fleetStatusSchema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in FleetStatusInput) (*mcp.CallToolResult, any, error) {
			res, err := b.FleetStatusView(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if profile.Allows("backlog") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "backlog",
			Description: backlogDesc,
			InputSchema: backlogSchema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in BacklogInput) (*mcp.CallToolResult, any, error) {
			res, err := b.Backlog(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if profile.Allows("manage_work") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "manage_work",
			Description: manageWorkDesc,
			InputSchema: manageWorkSchema,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in ManageWorkInput) (*mcp.CallToolResult, any, error) {
			res, err := b.ManageWork(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if profile.Allows("control") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "control",
			Description: controlDesc,
			InputSchema: controlSchema,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in ControlInput) (*mcp.CallToolResult, any, error) {
			res, err := b.Control(ctx, in, confirm)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if profile.Allows("reply") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "reply",
			Description: replyDesc,
			InputSchema: replySchema,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in ReplyInput) (*mcp.CallToolResult, any, error) {
			res, err := b.Reply(ctx, in, confirm)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if profile.Allows("memory") {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "memory",
			Description: memoryDesc,
			InputSchema: memorySchema,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in MemoryInput) (*mcp.CallToolResult, any, error) {
			res, err := b.Memory(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}
}

// checkWorkItemFields refuses fields an action would otherwise drop without a word: an
// issue create or update that sets repo (issues bind repos through repos, a list;
// repo is for dispatch, explain and add_repo), and verify_cmd on create_project or
// add_repo (only an issue has one; a repo's gate is its pipeline).
func checkWorkItemFields(action string, items []WorkItemInput) error {
	if action == "create_project" || action == "add_repo" {
		for _, item := range items {
			if strings.TrimSpace(item.VerifyCmd) != "" {
				return fmt.Errorf("%w: verify_cmd belongs to an issue; a repo's gate is its .syre/pipeline.toml (docs/design/factory.md)", store.ErrInvalidWork)
			}
		}
		return nil
	}
	if action != "create" && action != "update" {
		return nil
	}
	for _, item := range items {
		if strings.TrimSpace(item.Repo) != "" {
			return fmt.Errorf("%w: %s takes repos (a list) for an issue's repo bindings, not repo", store.ErrInvalidWork, action)
		}
	}
	return nil
}
