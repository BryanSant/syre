package controller

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
)

// Bottleneck classifications for FleetCapacity (SYR-R3J1R).
const (
	BottleneckNone           = "none"
	BottleneckOffline        = "offline"
	BottleneckRAM            = "ram"
	BottleneckCPU            = "cpu"
	BottleneckDisk           = "disk"
	BottleneckPacing         = "pacing"
	BottleneckCooldown       = "cooldown"
	BottleneckConcurrencyCap = "concurrency_cap"
	BottleneckPaused         = "paused"
	BottleneckProviderQuota  = "provider_quota"
)

// FleetCapacity aggregates compute headroom, dynamic concurrency ceilings, and AI
// provider quotas across the fleet into a single logical pool (SYR-R3J1R).
type FleetCapacity struct {
	// Logical task capacity across all online machines.
	ActiveSessions        int `json:"active_sessions"`
	ObservedSessions      int `json:"observed_sessions,omitzero"`
	AdmittableNow         int `json:"admittable_now"`
	AdmittableAfterPacing int `json:"admittable_after_pacing"`
	EffectiveCeiling      int `json:"effective_ceiling"`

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
	Bottleneck        string `json:"bottleneck"`
	BottleneckSummary string `json:"bottleneck_summary,omitempty"`

	// Per-machine drilldown.
	Nodes []NodeCapacitySummary `json:"nodes,omitempty"`
}

// summary is fc for fleet_status's summary: the fleet's pool without the per-machine
// drilldown, which detail=machines carries (each machine's admission and headroom).
func (fc *FleetCapacity) summary() *FleetCapacity {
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
	WorkerID              string                  `json:"worker_id"`
	WorkerName            string                  `json:"worker_name"`
	Status                string                  `json:"status"`
	Active                int                     `json:"active"`
	Observed              int                     `json:"observed,omitzero"`
	AdmittableNow         int                     `json:"admittable_now"`
	AdmittableAfterPacing int                     `json:"admittable_after_pacing"`
	EffectiveMax          int                     `json:"effective_max"`
	AdmissionState        string                  `json:"admission_state"`
	AdmissionReason       string                  `json:"admission_reason,omitempty"`
	RAMTotalMB            int                     `json:"ram_total_mb"`
	RAMUsedMB             int                     `json:"ram_used_mb"`
	RAMSyreMB             int                     `json:"ram_syre_mb"`
	RAMReservedMB         int                     `json:"ram_reserved_mb"`
	RAMHeadroomMB         int                     `json:"ram_headroom_mb"`
	CPUCores              int                     `json:"cpu_cores"`
	CPUFreeCores          *float64                `json:"cpu_free_cores,omitzero"`
	Share                 *policy.ShareResolution `json:"share,omitzero"`
}

// computeFleetCapacity builds FleetCapacity from decorated WorkerStatusViews and the
// hub's reported agent accounts.
func (s *FleetService) computeFleetCapacity(ctx context.Context, views []WorkerStatusView, now time.Time) FleetCapacity {
	fc := FleetCapacity{
		MachineStates: map[string]int{},
		Bottleneck:    BottleneckNone,
	}
	standardTaskMB := capacity.UnknownTaskPeakMB
	onlineCount := 0
	var cpuFreeSum, cpuUsedSum float64
	holdingRAM, holdingCPU, holdingDisk := 0, 0, 0

	// Deduplicate accounts by (agent, accountID) across workers so shared accounts aren't double-counted.
	type acctKey struct{ agent, id string }
	seenAccts := map[acctKey]protocol.AgentAccount{}

	for _, v := range views {
		node := NodeCapacitySummary{
			WorkerID:   v.ID,
			WorkerName: v.Name,
			Status:     v.Status,
			Active:     v.ActiveTasks,
			Share:      v.Share,
		}
		if v.Status != "online" {
			node.AdmissionState = "offline"
			fc.MachineStates["offline"]++
			fc.Nodes = append(fc.Nodes, node)
			continue
		}
		onlineCount++
		fc.ActiveSessions += v.ActiveTasks

		if v.Admission != nil {
			node.AdmissionState = v.Admission.State
			node.AdmissionReason = v.Admission.Reason
			node.EffectiveMax = v.Admission.EffectiveMax
		} else {
			node.AdmissionState = AdmissionAccepting
			node.EffectiveMax = initialSlowStartCeiling(v.Facts, 0)
		}
		if v.Drained {
			node.AdmissionState = AdmissionPaused
			node.AdmissionReason = "machine is drained"
		}
		fc.MachineStates[node.AdmissionState]++
		fc.EffectiveCeiling += node.EffectiveMax

		if v.Metrics != nil {
			node.RAMTotalMB = int(v.Metrics.MemTotalMB)
			node.RAMUsedMB = int(v.Metrics.MemUsedMB)
			if v.Metrics.Load != nil {
				for _, sess := range v.Metrics.Load.Sessions {
					if sess.TaskID != "" || sess.ChatID != "" {
						node.RAMSyreMB += int(sess.RSSMB)
					} else if sess.ExternalID != "" {
						node.Observed++
					}
				}
			}
			fc.ObservedSessions += node.Observed
		} else if v.Facts != nil {
			node.RAMTotalMB = int(v.Facts.RAMTotalMB)
		}
		if v.Facts != nil {
			node.CPUCores = v.Facts.CPUCores
		}
		if v.Headroom != nil {
			if node.RAMTotalMB == 0 {
				node.RAMTotalMB = v.Headroom.TotalRAMMB
			}
			if node.CPUCores == 0 {
				node.CPUCores = v.Headroom.CPUs
			}
			node.RAMReservedMB = v.Headroom.SurvivalReserveMB + v.Headroom.PolicyReserveMB
			node.RAMHeadroomMB = v.Headroom.RAMMB
			node.CPUFreeCores = v.Headroom.CPU
		}

		fc.RAMTotalMB += node.RAMTotalMB
		fc.RAMUsedMB += node.RAMUsedMB
		fc.RAMSyreMB += node.RAMSyreMB
		fc.RAMReservedMB += node.RAMReservedMB
		if node.RAMHeadroomMB > 0 {
			fc.RAMAllocatableFreeMB += node.RAMHeadroomMB
		}
		fc.CPUTotalCores += node.CPUCores
		if node.CPUFreeCores != nil {
			free := math.Max(0, *node.CPUFreeCores)
			cpuFreeSum += free
			if node.CPUCores > 0 {
				cpuUsedSum += math.Max(0, float64(node.CPUCores)-free)
			}
		}

		// Estimate how many standard tasks this node can admit.
		ceilingRoom := max(0, node.EffectiveMax-node.Active)
		ramRoom := ceilingRoom
		if v.Headroom != nil {
			if v.Headroom.RAMMB <= 0 || !v.Headroom.DiskFits() {
				ramRoom = 0
			} else {
				ramRoom = min(ceilingRoom, v.Headroom.RAMMB/standardTaskMB)
			}
		}
		switch node.AdmissionState {
		case AdmissionAccepting:
			node.AdmittableNow = ramRoom
			node.AdmittableAfterPacing = ramRoom
		case AdmissionPacing:
			node.AdmittableNow = 0
			node.AdmittableAfterPacing = ramRoom
		case AdmissionHolding:
			switch {
			case v.Headroom != nil && !v.Headroom.DiskFits():
				holdingDisk++
			case v.Load != nil && v.Load.Cause == LoadCauseCPU:
				holdingCPU++
			default:
				holdingRAM++
			}
		}
		fc.AdmittableNow += node.AdmittableNow
		fc.AdmittableAfterPacing += node.AdmittableAfterPacing
		fc.Nodes = append(fc.Nodes, node)

		if s.hub != nil {
			for _, acct := range s.hub.workerAccounts(ctx, v.ID) {
				if acct.Auth.State == protocol.AuthLoggedOut {
					continue
				}
				k := acctKey{agent: strings.ToLower(acct.Agent), id: acct.ID}
				if _, exists := seenAccts[k]; !exists {
					seenAccts[k] = acct
				}
			}
		}
	}

	fc.CPUFreeCores = math.Round(cpuFreeSum*10) / 10
	fc.CPUUsedCores = math.Round(cpuUsedSum*10) / 10

	// Aggregate provider quotas.
	byAgent := map[string]*ProviderQuotaSummary{}
	for _, acct := range seenAccts {
		ag := strings.ToLower(acct.Agent)
		ps, ok := byAgent[ag]
		if !ok {
			ps = &ProviderQuotaSummary{Agent: ag, MinRemainingPct: 100}
			byAgent[ag] = ps
		}
		ps.AccountsTotal++
		if u, exhausted := exhaustedWindow(acct, now); exhausted {
			ps.AccountsExhausted++
			ps.MinRemainingPct = 0
			if u.ResetsAt != nil && (ps.NextResetAt == nil || u.ResetsAt.Before(*ps.NextResetAt)) {
				t := *u.ResetsAt
				ps.NextResetAt = &t
			}
		} else {
			ps.AccountsAvailable++
			if rem, known := accountRemaining(acct); known {
				pct := math.Round(rem * 100)
				if pct < ps.MinRemainingPct {
					ps.MinRemainingPct = pct
				}
				if pct > ps.MaxRemainingPct {
					ps.MaxRemainingPct = pct
				}
			} else if ps.MaxRemainingPct == 0 {
				ps.MaxRemainingPct = 100
			}
		}
	}
	for _, ps := range byAgent {
		if ps.AccountsAvailable == 0 {
			ps.MinRemainingPct = 0
			ps.MaxRemainingPct = 0
		}
		fc.Providers = append(fc.Providers, *ps)
	}
	sort.Slice(fc.Providers, func(i, j int) bool { return fc.Providers[i].Agent < fc.Providers[j].Agent })

	// Determine binding bottleneck.
	var exhaustedProviders []ProviderQuotaSummary
	for _, p := range fc.Providers {
		if p.AccountsTotal > 0 && p.AccountsAvailable == 0 {
			exhaustedProviders = append(exhaustedProviders, p)
		}
	}
	switch {
	case onlineCount == 0:
		fc.Bottleneck = BottleneckOffline
		fc.BottleneckSummary = "no machines online"
	case len(exhaustedProviders) > 0 && len(exhaustedProviders) == len(fc.Providers):
		fc.Bottleneck = BottleneckProviderQuota
		fc.BottleneckSummary = formatExhaustedSummary(exhaustedProviders)
	case fc.AdmittableNow > 0:
		if len(exhaustedProviders) > 0 {
			fc.Bottleneck = BottleneckProviderQuota
			fc.BottleneckSummary = formatExhaustedSummary(exhaustedProviders)
		} else {
			fc.Bottleneck = BottleneckNone
		}
	case fc.AdmittableAfterPacing > 0:
		fc.Bottleneck = BottleneckPacing
		fc.BottleneckSummary = "pacing recent launches for warmup"
	case fc.MachineStates[AdmissionCoolingDown] > 0:
		fc.Bottleneck = BottleneckCooldown
		fc.BottleneckSummary = "cooling down after memory-pressure shed"
	case holdingDisk > 0:
		fc.Bottleneck = BottleneckDisk
		fc.BottleneckSummary = "disk space low across online machines"
	case holdingRAM > 0:
		fc.Bottleneck = BottleneckRAM
		fc.BottleneckSummary = "RAM headroom tight across online machines"
	case holdingCPU > 0:
		fc.Bottleneck = BottleneckCPU
		fc.BottleneckSummary = "CPU load in hold band across online machines"
	case fc.MachineStates[AdmissionFull] > 0:
		fc.Bottleneck = BottleneckConcurrencyCap
		fc.BottleneckSummary = fmt.Sprintf("at dynamic concurrency ceiling (%d/%d)", fc.ActiveSessions, fc.EffectiveCeiling)
	case fc.MachineStates[AdmissionPaused] == onlineCount:
		fc.Bottleneck = BottleneckPaused
		fc.BottleneckSummary = "all online machines paused or drained"
	default:
		fc.Bottleneck = BottleneckRAM
		fc.BottleneckSummary = "insufficient headroom for new tasks"
	}

	return fc
}

func formatExhaustedSummary(ps []ProviderQuotaSummary) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		s := p.Agent + " quota exhausted"
		if p.NextResetAt != nil {
			s += " until " + p.NextResetAt.UTC().Format("15:04 UTC")
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func (s *Server) handleFleetCapacity(w http.ResponseWriter, r *http.Request) {
	status, err := s.service.FleetStatus(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, status.Capacity)
}
