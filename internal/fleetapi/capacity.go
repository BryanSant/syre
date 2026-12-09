package fleetapi

import (
	"time"

	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/store"
)

// CapacityBottleneck is what limits the fleet's capacity (FleetCapacity.Bottleneck,
// SYR-R3J1R).
type CapacityBottleneck string

const (
	BottleneckNone           CapacityBottleneck = "none"
	BottleneckOffline        CapacityBottleneck = "offline"
	BottleneckRAM            CapacityBottleneck = "ram"
	BottleneckCPU            CapacityBottleneck = "cpu"
	BottleneckDisk           CapacityBottleneck = "disk"
	BottleneckPacing         CapacityBottleneck = "pacing"
	BottleneckCooldown       CapacityBottleneck = "cooldown"
	BottleneckConcurrencyCap CapacityBottleneck = "concurrency_cap"
	BottleneckPaused         CapacityBottleneck = "paused"
	BottleneckProviderQuota  CapacityBottleneck = "provider_quota"
)

// FleetCapacity aggregates compute headroom, smoothed fleet load, and AI provider
// quotas across the fleet into a single logical pool (SYR-R3J1R).
type FleetCapacity struct {
	// ActiveSessions is the sessions working on the online machines, whatever started them
	// (slotUse: Syre's work, chats mid-turn, observed sessions; never an Orchestrator chat).
	ActiveSessions int `json:"active_sessions"`
	// Load is the fleet's load on the machines' spectrum (fleetLoad); nil before any load
	// data.
	Load *FleetLoad `json:"load,omitzero"`
	// Accepting reports whether an online machine takes new automatic work now.
	Accepting bool `json:"accepting"`

	// Aggregate compute pool (Kubernetes Node Allocatable style).
	RAMTotalMB           int     `json:"ram_total_mb"`
	RAMUsedMB            int     `json:"ram_used_mb"`
	RAMSyreMB            int     `json:"ram_syre_mb"`
	RAMReservedMB        int     `json:"ram_reserved_mb"`
	RAMAllocatableFreeMB int     `json:"ram_allocatable_free_mb"`
	CPUTotalCores        int     `json:"cpu_total_cores"`
	CPUUsedCores         float64 `json:"cpu_used_cores"`
	CPUFreeCores         float64 `json:"cpu_free_cores"`

	// Counts of machines by admission state (accepting, pacing, holding, cooling_down, full, paused, offline).
	MachineStates map[string]int `json:"machine_states"`

	// Provider quota summary across all online machines' reported agent accounts.
	Providers []ProviderQuotaSummary `json:"providers,omitempty"`

	// Deterministic binding bottleneck for fleet throughput.
	Bottleneck        CapacityBottleneck `json:"bottleneck"`
	BottleneckSummary string             `json:"bottleneck_summary,omitempty"`

	// Per-machine drilldown.
	Nodes []NodeCapacitySummary `json:"nodes,omitempty"`
}

// Summary is fc for fleet_status's summary: the fleet's pool without the per-machine
// drilldown, which detail=machines carries (each machine's admission and headroom).
func (fc *FleetCapacity) Summary() *FleetCapacity {
	if fc == nil {
		return nil
	}
	out := *fc
	out.Nodes = nil
	return &out
}

// ProviderQuotaSummary aggregates remaining quota across all accounts of one agent/provider.
type ProviderQuotaSummary struct {
	Agent             string     `json:"agent"`
	AccountsTotal     int        `json:"accounts_total"`
	AccountsAvailable int        `json:"accounts_available"`
	AccountsExhausted int        `json:"accounts_exhausted"`
	MinRemainingPct   float64    `json:"min_remaining_pct"`
	MaxRemainingPct   float64    `json:"max_remaining_pct"`
	NextResetAt       *time.Time `json:"next_reset_at,omitzero"`
}

// NodeCapacitySummary is one machine's contribution to FleetCapacity.
type NodeCapacitySummary struct {
	WorkerID        string                  `json:"worker_id"`
	WorkerName      string                  `json:"worker_name"`
	Status          store.WorkerStatus      `json:"status"`
	Active          int                     `json:"active"`
	Load            *WorkerLoad             `json:"load,omitzero"`
	AdmissionState  string                  `json:"admission_state"`
	AdmissionReason string                  `json:"admission_reason,omitempty"`
	RAMTotalMB      int                     `json:"ram_total_mb"`
	RAMUsedMB       int                     `json:"ram_used_mb"`
	RAMSyreMB       int                     `json:"ram_syre_mb"`
	RAMReservedMB   int                     `json:"ram_reserved_mb"`
	RAMHeadroomMB   int                     `json:"ram_headroom_mb"`
	CPUCores        int                     `json:"cpu_cores"`
	CPUFreeCores    *float64                `json:"cpu_free_cores,omitzero"`
	Share           *policy.ShareResolution `json:"share,omitzero"`
}
