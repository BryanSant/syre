package fleetapi

import (
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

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

// BacklogInput filters the backlog: IssueStatus the issues, TaskStatus the ad-hoc
// tasks (each list unfiltered when its status is empty).
type BacklogInput struct {
	Project     string              `json:"project,omitempty"`
	Parent      string              `json:"parent,omitempty"`
	IssueStatus store.IssueStatus   `json:"issue_status,omitempty"`
	Priority    string              `json:"priority,omitempty"`
	TaskStatus  protocol.TaskStatus `json:"task_status,omitempty"`
	Limit       int                 `json:"limit,omitzero"`
}

type BacklogResult struct {
	Projects []BacklogProjectRow `json:"projects,omitempty"`
	Issues   []BacklogIssueRow   `json:"issues"`
	Tasks    []BacklogTaskRow    `json:"tasks,omitempty"`
}

type BacklogProjectRow struct {
	SID       string   `json:"sid"`
	Name      string   `json:"name"`
	Autopilot bool     `json:"autopilot,omitzero"`
	Repos     []string `json:"repos,omitempty"`
}

type BacklogIssueRow struct {
	SID      string            `json:"sid"`
	ID       string            `json:"id"`
	Project  string            `json:"project,omitempty"`
	Parent   string            `json:"parent,omitempty"`
	Kind     store.IssueKind   `json:"kind,omitempty"`
	Title    string            `json:"title"`
	Status   store.IssueStatus `json:"status"`
	Priority string            `json:"priority,omitempty"`
	Lease    string            `json:"lease,omitempty"`
	Blockers []string          `json:"blockers,omitempty"`
}

type BacklogTaskRow struct {
	SID       string              `json:"sid"`
	ID        string              `json:"id"`
	Title     string              `json:"title,omitempty"`
	Status    protocol.TaskStatus `json:"status"`
	Machine   string              `json:"machine,omitempty"`
	Agent     string              `json:"agent,omitempty"`
	Milestone string              `json:"milestone,omitempty"`
}

// WorkAction is what a manage_work call does to its items.
type WorkAction string

const (
	WorkActionCreate        WorkAction = "create"
	WorkActionUpdate        WorkAction = "update"
	WorkActionCancel        WorkAction = "cancel"
	WorkActionRequeue       WorkAction = "requeue"
	WorkActionDispatch      WorkAction = "dispatch"
	WorkActionExplain       WorkAction = "explain"
	WorkActionApplyRunbook  WorkAction = "apply_runbook"
	WorkActionPromote       WorkAction = "promote"
	WorkActionRollback      WorkAction = "rollback"
	WorkActionMigrate       WorkAction = "migrate"
	WorkActionSwitchMachine WorkAction = "switch_machine"
	WorkActionLabel         WorkAction = "label"
	WorkActionUnlabel       WorkAction = "unlabel"
	WorkActionGroup         WorkAction = "group"
	WorkActionUngroup       WorkAction = "ungroup"
	WorkActionCreateProject WorkAction = "create_project"
	WorkActionAddRepo       WorkAction = "add_repo"
)

// BatchNotifyMode controls how completion pulses are delivered for a manage_work
// action=dispatch batch.
type BatchNotifyMode string

const (
	// BatchNotifyEach wakes the Orchestrator on every individual item transition (default).
	BatchNotifyEach BatchNotifyMode = "each"
	// BatchNotifyOnAllDoneOrFailure suppresses routine per-item completion pulses until
	// every dispatched item in the batch settles, emitting one coalesced summary pulse
	// (failures and awaiting_decision still wake immediately).
	BatchNotifyOnAllDoneOrFailure BatchNotifyMode = "on_all_done_or_failure"
)

// BatchNotifyModes lists every valid BatchNotifyMode.
var BatchNotifyModes = []BatchNotifyMode{
	BatchNotifyEach, BatchNotifyOnAllDoneOrFailure,
}

type ManageWorkInput struct {
	Action      WorkAction      `json:"action"`
	BatchNotify BatchNotifyMode `json:"batch_notify,omitempty"`
	Items       []WorkItemInput `json:"items"`
}

type WorkItemInput struct {
	ID            string             `json:"id,omitempty"`
	Project       string             `json:"project,omitempty"`
	Parent        string             `json:"parent,omitempty"`
	Kind          store.IssueKind    `json:"kind,omitempty"`
	Title         string             `json:"title,omitempty"`
	Body          string             `json:"body,omitempty"`
	Status        store.IssueStatus  `json:"status,omitempty"`
	Priority      string             `json:"priority,omitempty"`
	Acceptance    []string           `json:"acceptance,omitempty"`
	Labels        []string           `json:"labels,omitempty"`
	BlockedBy     []string           `json:"blocked_by,omitempty"`
	Repos         []string           `json:"repos,omitempty"`
	VerifyCmd     string             `json:"verify_cmd,omitempty"`
	Hints         *store.IssueHints  `json:"hints,omitempty"`
	Note          string             `json:"note,omitempty"`
	Agent         string             `json:"agent,omitempty"`
	Model         string             `json:"model,omitempty"`
	Machine       string             `json:"machine,omitempty"`
	Machines      []string           `json:"machines,omitempty"`
	Repo          string             `json:"repo,omitempty"`
	Prompt        string             `json:"prompt,omitempty"`
	Mode          string             `json:"mode,omitempty"`
	RemoteURL     string             `json:"remote_url,omitempty"`
	DefaultBranch string             `json:"default_branch,omitempty"`
	DeliveryMode  store.DeliveryMode `json:"delivery_mode,omitempty"`
	// WorkKind, WorkKey and Requirements apply to dispatch: the kind of work (build,
	// test, ml-train, review, …), appended to the derived work key (DispatchRequest.Kind).
	WorkKind     string            `json:"work_kind,omitempty"`
	WorkKey      string            `json:"work_key,omitempty"`
	Requirements *WorkRequirements `json:"requirements,omitempty"`
}

// GroupMachines is a group's members: machines, or machine as a comma-separated list
// (the schema documents only machine, to keep the Orchestrator's tool schemas small).
func (item WorkItemInput) GroupMachines() []string {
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
	Action  WorkAction `json:"action"`
	BatchID string     `json:"batch_id,omitempty"`
	Results []any      `json:"results"`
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

// MachineRow is a fleet_status machine row.
func MachineRow(w WorkerStatusView) MachineDetailRow {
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

// HistorySubjects resolves fleet_status detail=history to subjects (or a worker).
func HistorySubjects(in FleetStatusInput, workers []WorkerStatusView) (subjects []string, worker string, err error) {
	if sub := strings.TrimSpace(in.Subject); sub != "" {
		return []string{sub}, "", nil
	}
	machine := strings.TrimSpace(in.Machine)
	for _, w := range workers {
		if machine != "" && (w.ID == machine || w.SID == machine || strings.EqualFold(w.Name, machine)) {
			return []string{AgentSubject(w.ID), OtherSubject(w.ID)}, "", nil
		}
	}
	return nil, "", fmt.Errorf("detail=history needs a subject (task:<id>, chat:<id>) or a known machine")
}

// AgentSubject is the metric subject of the agents' share of machine w's load.
func AgentSubject(w string) string { return "agent:" + w }

// OtherSubject is the metric subject of the rest of machine w's load.
func OtherSubject(w string) string { return "other:" + w }
