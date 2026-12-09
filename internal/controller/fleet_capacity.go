package controller

import (
	"context"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// computeFleetCapacity builds FleetCapacity from decorated WorkerStatusViews and the
// hub's reported agent accounts.
func (s *FleetService) computeFleetCapacity(ctx context.Context, views []fleetapi.WorkerStatusView, now time.Time) fleetapi.FleetCapacity {
	t := &capacityTally{
		fc: fleetapi.FleetCapacity{
			MachineStates: map[fleetapi.AdmissionState]int{},
			Bottleneck:    fleetapi.BottleneckNone,
		},
		seenAccts: map[capacityAcctKey]protocol.AgentAccount{},
	}
	for _, v := range views {
		node := nodeCapacity(v)
		if v.Status != store.WorkerOnline {
			t.fc.MachineStates[fleetapi.AdmissionOffline]++
			t.fc.Nodes = append(t.fc.Nodes, node)
			continue
		}
		t.addOnline(v, node)
		if s.hub != nil {
			t.addAccounts(s.hub.subscriptions.WorkerAccounts(ctx, v.ID))
		}
	}

	fc := &t.fc
	fc.CPUFreeCores = math.Round(t.cpuFreeSum*10) / 10
	fc.CPUUsedCores = math.Round(t.cpuUsedSum*10) / 10
	fc.Accepting = fc.MachineStates[fleetapi.AdmissionAccepting] > 0
	fc.Load = fleetLoadOf(views, fc.MachineStates, t.onlineCount)

	fc.Providers = providerQuotas(slices.Collect(maps.Values(t.seenAccts)), now)
	t.setBottleneck()
	return t.fc
}

// capacityAcctKey deduplicates accounts by (agent, accountID) across workers so shared
// accounts aren't double-counted.
type capacityAcctKey struct{ agent, id string }

// capacityTally is the fleet capacity as computeFleetCapacity sums it over the
// machines: the totals, the online count, the CPU sums, the holding machines by cause
// and the accounts seen.
type capacityTally struct {
	fc                                  fleetapi.FleetCapacity
	onlineCount                         int
	cpuFreeSum, cpuUsedSum              float64
	holdingRAM, holdingCPU, holdingDisk int
	seenAccts                           map[capacityAcctKey]protocol.AgentAccount
}

// nodeCapacity is one machine's capacity summary: its admission state and its RAM and
// CPU from metrics, facts and headroom (offline when the machine is not online).
func nodeCapacity(v fleetapi.WorkerStatusView) fleetapi.NodeCapacitySummary {
	node := fleetapi.NodeCapacitySummary{
		WorkerID:   v.ID,
		WorkerName: v.Name,
		Status:     v.Status,
		Active:     v.ActiveTasks,
		Load:       v.Load,
		Share:      v.Share,
	}
	if v.Status != store.WorkerOnline {
		node.AdmissionState = fleetapi.AdmissionOffline
		return node
	}
	if v.Admission != nil {
		node.AdmissionState = v.Admission.State
		node.AdmissionReason = v.Admission.Reason
	} else {
		node.AdmissionState = fleetapi.AdmissionAccepting
	}
	if v.Drained {
		node.AdmissionState = fleetapi.AdmissionPaused
		node.AdmissionReason = "machine is drained"
	}
	if v.Metrics != nil {
		node.RAMTotalMB = int(v.Metrics.MemTotalMB)
		node.RAMUsedMB = int(v.Metrics.MemUsedMB)
		if v.Metrics.Load != nil {
			for _, sess := range v.Metrics.Load.Sessions {
				if sess.TaskID != "" || sess.ChatID != "" {
					node.RAMSyreMB += int(sess.RSSMB)
				}
			}
		}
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
	return node
}

// addOnline adds an online machine's node to the totals, and counts it by cause when
// it is holding.
func (t *capacityTally) addOnline(v fleetapi.WorkerStatusView, node fleetapi.NodeCapacitySummary) {
	fc := &t.fc
	t.onlineCount++
	fc.ActiveSessions += v.ActiveTasks
	fc.MachineStates[node.AdmissionState]++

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
		t.cpuFreeSum += free
		if node.CPUCores > 0 {
			t.cpuUsedSum += math.Max(0, float64(node.CPUCores)-free)
		}
	}

	if node.AdmissionState == fleetapi.AdmissionHolding {
		switch {
		case v.Headroom != nil && !v.Headroom.DiskFits():
			t.holdingDisk++
		case v.Load != nil && v.Load.Cause == capacity.LoadCauseCPU:
			t.holdingCPU++
		default:
			t.holdingRAM++
		}
	}
	fc.Nodes = append(fc.Nodes, node)
}

// addAccounts records a machine's signed-in accounts, the first report of each
// (agent, account) winning.
func (t *capacityTally) addAccounts(accts []protocol.AgentAccount) {
	for _, acct := range accts {
		if acct.Auth.State == protocol.AuthLoggedOut {
			continue
		}
		k := capacityAcctKey{agent: strings.ToLower(acct.Agent), id: acct.ID}
		if _, exists := t.seenAccts[k]; !exists {
			t.seenAccts[k] = acct
		}
	}
}

// setBottleneck determines the binding bottleneck and its summary from the totals.
func (t *capacityTally) setBottleneck() {
	fc := &t.fc
	var exhaustedProviders []fleetapi.ProviderQuotaSummary
	for _, p := range fc.Providers {
		if p.AccountsTotal > 0 && p.AccountsAvailable == 0 {
			exhaustedProviders = append(exhaustedProviders, p)
		}
	}
	switch {
	case t.onlineCount == 0:
		fc.Bottleneck = fleetapi.BottleneckOffline
		fc.BottleneckSummary = "no machines online"
	case len(exhaustedProviders) > 0 && len(exhaustedProviders) == len(fc.Providers):
		fc.Bottleneck = fleetapi.BottleneckProviderQuota
		fc.BottleneckSummary = formatExhaustedSummary(exhaustedProviders)
	case fc.Accepting:
		if len(exhaustedProviders) > 0 {
			fc.Bottleneck = fleetapi.BottleneckProviderQuota
			fc.BottleneckSummary = formatExhaustedSummary(exhaustedProviders)
		} else {
			fc.Bottleneck = fleetapi.BottleneckNone
		}
	case fc.MachineStates[fleetapi.AdmissionPacing] > 0:
		fc.Bottleneck = fleetapi.BottleneckPacing
		fc.BottleneckSummary = "pacing recent launches for warmup"
	case fc.MachineStates[fleetapi.AdmissionCoolingDown] > 0:
		fc.Bottleneck = fleetapi.BottleneckCooldown
		fc.BottleneckSummary = "cooling down after memory-pressure shed"
	case t.holdingDisk > 0:
		fc.Bottleneck = fleetapi.BottleneckDisk
		fc.BottleneckSummary = "disk space low across online machines"
	case t.holdingRAM > 0:
		fc.Bottleneck = fleetapi.BottleneckRAM
		fc.BottleneckSummary = "RAM headroom tight across online machines"
	case t.holdingCPU > 0:
		fc.Bottleneck = fleetapi.BottleneckCPU
		fc.BottleneckSummary = "CPU load in hold band across online machines"
	case fc.MachineStates[fleetapi.AdmissionFull] > 0:
		fc.Bottleneck = fleetapi.BottleneckConcurrencyCap
		fc.BottleneckSummary = "at configured throttle limit"
	case fc.MachineStates[fleetapi.AdmissionPaused] == t.onlineCount:
		fc.Bottleneck = fleetapi.BottleneckPaused
		fc.BottleneckSummary = "all online machines paused or drained"
	default:
		fc.Bottleneck = fleetapi.BottleneckRAM
		fc.BottleneckSummary = "insufficient headroom for new tasks"
	}
}

func formatExhaustedSummary(ps []fleetapi.ProviderQuotaSummary) string {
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, status.Capacity)
}

// providerQuotas sums accounts' quota by provider, sorted by provider. An available
// account whose remaining share is unknown counts as 100% remaining toward the
// provider's maximum, whatever order the accounts come in.
func providerQuotas(accts []protocol.AgentAccount, now time.Time) []fleetapi.ProviderQuotaSummary {
	byAgent := map[string]*fleetapi.ProviderQuotaSummary{}
	for _, acct := range accts {
		ag := strings.ToLower(acct.Agent)
		ps, ok := byAgent[ag]
		if !ok {
			ps = &fleetapi.ProviderQuotaSummary{Agent: ag, MinRemainingPct: 100}
			byAgent[ag] = ps
		}
		ps.AccountsTotal++
		if u, exhausted := acct.ExhaustedWindow(now); exhausted {
			ps.AccountsExhausted++
			ps.MinRemainingPct = 0
			if u.ResetsAt != nil && (ps.NextResetAt == nil || u.ResetsAt.Before(*ps.NextResetAt)) {
				t := *u.ResetsAt
				ps.NextResetAt = &t
			}
			continue
		}
		ps.AccountsAvailable++
		pct := 100.0
		if rem, known := accountRemaining(acct); known {
			pct = math.Round(rem * 100)
			ps.MinRemainingPct = min(ps.MinRemainingPct, pct)
		}
		ps.MaxRemainingPct = max(ps.MaxRemainingPct, pct)
	}
	out := make([]fleetapi.ProviderQuotaSummary, 0, len(byAgent))
	for _, ps := range byAgent {
		if ps.AccountsAvailable == 0 {
			ps.MinRemainingPct = 0
			ps.MaxRemainingPct = 0
		}
		out = append(out, *ps)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Agent < out[j].Agent })
	return out
}
