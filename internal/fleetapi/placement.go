package fleetapi

import (
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/placement"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// WorkerSelector filters eligible worker nodes using both identity/tags and cached Machine Facts.
type WorkerSelector struct {
	WorkerID       string                  `json:"worker_id,omitempty"`
	Name           string                  `json:"name,omitempty"` // named host match (e.g. "foo1")
	HostGroup      string                  `json:"host_group,omitempty"`
	OS             string                  `json:"os,omitempty"`   // "darwin"/"macos", "linux", "windows"
	Arch           string                  `json:"arch,omitempty"` // "amd64", "arm64", ...
	Virtualization protocol.Virtualization `json:"virtualization,omitempty"`
	RequiredTools  map[string]string       `json:"required_tools,omitempty"` // e.g. {"postgres": "18", "gcloud": ""}
	RequiredAuth   []string                `json:"required_auth,omitempty"`  // e.g. ["gcloud", "gh"]
	MinRAMMB       uint64                  `json:"min_ram_mb,omitzero"`
	MinDiskFreeGB  uint64                  `json:"min_disk_free_gb,omitzero"`
	TmpTmpfs       *bool                   `json:"tmp_tmpfs,omitzero"`
	Tags           map[string]string       `json:"tags,omitempty"`
	// GPU requires a GPU for compute work (not a small integrated one), of GPUVendor
	// (nvidia, amd, intel, apple) when set, with at least MinVRAMGB of memory (SYR-FSQP8).
	GPU       bool               `json:"gpu,omitzero"`
	GPUVendor protocol.GPUVendor `json:"gpu_vendor,omitempty"`
	MinVRAMGB int                `json:"min_vram_gb,omitzero"`
	// Container requires a container runtime for hermetic_container work: the project
	// names an image (Linux with Podman or Docker; SYR-4HJ5Q).
	Container bool `json:"container,omitzero"`
}

// WantsGPU reports a GPU requirement.
func (sel WorkerSelector) WantsGPU() bool {
	return sel.GPU || sel.GPUVendor != "" || sel.MinVRAMGB > 0
}

// WorkRequirements are hard requirements on the machine a task runs on.
type WorkRequirements struct {
	OS   string `json:"os,omitempty" jsonschema:"darwin, linux or windows"`
	Arch string `json:"arch,omitempty" jsonschema:"amd64, arm64, …"`
	// MinRAMGB is the machine's total memory; MinDiskFreeGB its free disk.
	MinRAMGB      int `json:"min_ram_gb,omitzero"`
	MinDiskFreeGB int `json:"min_disk_free_gb,omitzero"`
	// Tools maps a tool or SDK to its minimum version ("" any): {"go": "1.26", "docker": ""}.
	Tools map[string]string `json:"tools,omitempty"`
	// Auth lists logins the machine must have ready ("gh", "gcloud").
	Auth           []string                `json:"auth,omitempty"`
	Virtualization protocol.Virtualization `json:"virtualization,omitempty"`
	// GPU requires a GPU for compute work, of GPUVendor when set, with MinVRAMGB.
	GPU       bool               `json:"gpu,omitzero"`
	GPUVendor protocol.GPUVendor `json:"gpu_vendor,omitempty"`
	MinVRAMGB int                `json:"min_vram_gb,omitzero"`
}

// Empty reports whether r requires nothing of the machine.
func (r WorkRequirements) Empty() bool {
	return r.OS == "" && r.Arch == "" && r.MinRAMGB <= 0 && r.MinDiskFreeGB <= 0 && len(r.Tools) == 0 &&
		len(r.Auth) == 0 && r.Virtualization == "" && !r.GPU && r.GPUVendor == "" && r.MinVRAMGB <= 0
}

// Apply adds the requirements to sel; what the selector already names wins.
func (r WorkRequirements) Apply(sel *WorkerSelector) {
	if sel.OS == "" {
		sel.OS = strings.TrimSpace(r.OS)
	}
	if sel.Arch == "" {
		sel.Arch = strings.TrimSpace(r.Arch)
	}
	if sel.MinRAMMB == 0 && r.MinRAMGB > 0 {
		sel.MinRAMMB = uint64(r.MinRAMGB) * 1024
	}
	if sel.MinDiskFreeGB == 0 && r.MinDiskFreeGB > 0 {
		sel.MinDiskFreeGB = uint64(r.MinDiskFreeGB)
	}
	if len(r.Tools) > 0 {
		if sel.RequiredTools == nil {
			sel.RequiredTools = map[string]string{}
		}
		for k, v := range r.Tools {
			if _, set := sel.RequiredTools[k]; !set && strings.TrimSpace(k) != "" {
				sel.RequiredTools[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	for _, a := range r.Auth {
		if a = strings.TrimSpace(a); a != "" && !containsFold(sel.RequiredAuth, a) {
			sel.RequiredAuth = append(sel.RequiredAuth, a)
		}
	}
	if sel.Virtualization == "" {
		sel.Virtualization = protocol.Virtualization(strings.TrimSpace(string(r.Virtualization)))
	}
	sel.GPU = sel.GPU || r.GPU
	if sel.GPUVendor == "" {
		sel.GPUVendor = protocol.GPUVendor(strings.ToLower(strings.TrimSpace(string(r.GPUVendor))))
	}
	if sel.MinVRAMGB == 0 && r.MinVRAMGB > 0 {
		sel.MinVRAMGB = r.MinVRAMGB
	}
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// Rejection is a machine the hard filters or a require rule ruled out, and why.
type Rejection struct {
	WorkerID   string `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	Reason     string `json:"reason"`
}

// PlacementOutcome is what a placement saw: the candidates ranked best first, the
// machines ruled out, and the rules that applied.
type PlacementOutcome struct {
	Ranked   []placement.Scored    `json:"ranked"`
	Rejected []Rejection           `json:"rejected,omitempty"`
	Rules    []store.PlacementRule `json:"rules,omitempty"`
}

// RoutingDecision is the deterministic result of evaluating a RoutingPolicy for a stage.
type RoutingDecision struct {
	Matched      bool                `json:"matched"`
	Stage        string              `json:"stage,omitempty"`
	RuleName     string              `json:"rule_name,omitempty"`
	RuleIndex    int                 `json:"rule_index,omitzero"`
	Strategy     string              `json:"strategy,omitempty"`
	OnExhaustion string              `json:"on_exhaustion,omitempty"`
	Selected     store.RoutingEntry  `json:"selected,omitzero"`
	PoolIndex    int                 `json:"pool_index,omitzero"`
	WaitForReset bool                `json:"wait_for_reset,omitzero"`
	ResetsAt     *time.Time          `json:"resets_at,omitzero"`
	BlockedEntry *store.RoutingEntry `json:"blocked_entry,omitzero"`
	Reason       string              `json:"reason,omitempty"`
}

// EpicAffinityExplain summarizes the epic machine affinity factor for ExplainPlacement
// and placement logs (SYR-RMP1P).
type EpicAffinityExplain struct {
	Enabled        bool     `json:"enabled"`
	EpicID         string   `json:"epic_id,omitempty"`
	EpicSID        string   `json:"epic_sid,omitempty"`
	PreferredIDs   []string `json:"preferred_worker_ids,omitempty"`
	PreferredNames []string `json:"preferred_worker_names,omitempty"`
	Matched        bool     `json:"matched,omitzero"`
	Bonus          float64  `json:"bonus,omitzero"`
	Reason         string   `json:"reason,omitempty"`
}

// PlacementExplanation is a placement dry run's answer (SYR-QY2TG): the machine the
// work would go to ("" when it would queue), and why.
type PlacementExplanation struct {
	WorkerID     string               `json:"worker_id,omitempty"`
	WorkerName   string               `json:"worker_name,omitempty"`
	WorkKey      string               `json:"work_key"`
	DispatchUnit string               `json:"dispatch_unit,omitempty"`
	EpicAffinity *EpicAffinityExplain `json:"epic_affinity,omitzero"`
	Routing      *RoutingDecision     `json:"routing,omitzero"`
	Detail       PlacementDetail      `json:"detail"`
}

// PlacementDetail is a placement log entry's detail.
type PlacementDetail struct {
	PlacementOutcome
	PeakMB       uint64               `json:"peak_mb,omitzero"`
	Known        bool                 `json:"known,omitzero"`
	DispatchUnit string               `json:"dispatch_unit,omitempty"`
	EpicAffinity *EpicAffinityExplain `json:"epic_affinity,omitzero"`
	Routing      *RoutingDecision     `json:"routing,omitzero"`
}

// PlacementRules is the read-only rule listing: all active rules (all: ended and
// expired too), or the active rules that cover target's work.
type PlacementRules struct {
	Scope *PlacementRuleScope `json:"scope,omitzero"`
	Rules []PlacementRuleView `json:"rules"`
}

// PlacementRuleView is a placement rule with its machine's name.
type PlacementRuleView struct {
	store.PlacementRule `json:",inline"`
	TargetName          string `json:"target_name,omitempty"`
}

// PlacementRuleScope is the scope rules were matched against (inspect with a target).
type PlacementRuleScope struct {
	Project string `json:"project,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
	WorkKey string `json:"work_key,omitempty"`
}
