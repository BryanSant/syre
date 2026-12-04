package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/placement"
	"github.com/BryanSant/syre/internal/store"
)

const (
	// dispatchUnitSetting is the fleet default for scheduling granularity:
	// "initiative" | "epic" (default) | "ticket" (SYR-RMP1P).
	dispatchUnitSetting = "dispatch_unit"
	// epicAffinitySetting is the fleet default for epic machine affinity (default true; SYR-RMP1P).
	epicAffinitySetting = "epic_affinity"

	epicAffinityScoreActive = 1.0
	epicAffinityScoreRecent = 0.8
)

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

func (h *Hub) fleetDispatchUnit(ctx context.Context) string {
	if h == nil || h.store == nil {
		return store.DispatchUnitEpic
	}
	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return store.DispatchUnitEpic
	}
	return fleetDispatchUnitFromMap(saved)
}

func fleetDispatchUnitFromMap(saved map[string]string) string {
	if v := store.NormalizeDispatchUnit(saved[dispatchUnitSetting]); store.ValidDispatchUnit(v) {
		return v
	}
	return store.DispatchUnitEpic
}

func (h *Hub) fleetEpicAffinity(ctx context.Context) bool {
	if h == nil || h.store == nil {
		return true
	}
	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return true
	}
	return fleetEpicAffinityFromMap(saved)
}

func fleetEpicAffinityFromMap(saved map[string]string) bool {
	return !strings.EqualFold(strings.TrimSpace(saved[epicAffinitySetting]), "false")
}

func effectiveDispatchUnitForProject(fleetDefault string, proj store.Project) string {
	if v := store.NormalizeDispatchUnit(proj.DispatchUnit); store.ValidDispatchUnit(v) {
		return v
	}
	if store.ValidDispatchUnit(fleetDefault) {
		return store.NormalizeDispatchUnit(fleetDefault)
	}
	return store.DispatchUnitEpic
}

func effectiveEpicAffinityForProject(fleetDefault bool, proj store.Project) bool {
	if proj.EpicAffinity != nil {
		return *proj.EpicAffinity
	}
	return fleetDefault
}

func (h *Hub) effectiveDispatchUnit(ctx context.Context, projectID string) string {
	fleet := h.fleetDispatchUnit(ctx)
	if h == nil || h.store == nil || strings.TrimSpace(projectID) == "" {
		return fleet
	}
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return fleet
	}
	return effectiveDispatchUnitForProject(fleet, proj)
}

func (h *Hub) effectiveEpicAffinity(ctx context.Context, projectID string) bool {
	fleet := h.fleetEpicAffinity(ctx)
	if h == nil || h.store == nil || strings.TrimSpace(projectID) == "" {
		return fleet
	}
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return fleet
	}
	return effectiveEpicAffinityForProject(fleet, proj)
}

// resolveTicketAncestors walks ParentID links from tk upward (with a cycle guard)
// and returns the nearest epic ancestor and nearest initiative ancestor.
func resolveTicketAncestors(tk store.Ticket, byID map[string]store.Ticket) (epic *store.Ticket, initiative *store.Ticket) {
	seen := map[string]bool{tk.ID: true}
	cur := tk.ParentID
	for cur != "" {
		if seen[cur] {
			break
		}
		seen[cur] = true
		parent, ok := byID[cur]
		if !ok {
			break
		}
		if epic == nil && parent.Kind == store.TicketKindEpic {
			p := parent
			epic = &p
		}
		if initiative == nil && parent.Kind == store.TicketKindInitiative {
			p := parent
			initiative = &p
		}
		if epic != nil && initiative != nil {
			break
		}
		cur = parent.ParentID
	}
	return epic, initiative
}

func ticketPriorityRank(p string) int {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "P0":
		return 0
	case "P1":
		return 1
	case "P2":
		return 2
	case "P3":
		return 3
	default:
		return 2
	}
}

func isWorkInProgressStatus(status string) bool {
	switch status {
	case store.TicketStatusRunning, store.TicketStatusAwaitingDecision, store.TicketStatusReview, store.TicketStatusDone:
		return true
	default:
		return false
	}
}

func isContainerActiveStatus(status string) bool {
	switch status {
	case store.TicketStatusRunning, store.TicketStatusAwaitingDecision, store.TicketStatusReview:
		return true
	default:
		return false
	}
}

type dispatchSortKey struct {
	pinned         bool
	queueRank      int
	inProgress     bool
	groupPrio      int
	groupCreatedAt time.Time
	groupID        string
	subInProgress  bool
	subPrio        int
	subCreatedAt   time.Time
	subID          string
	ticketPrio     int
	ticketCreated  time.Time
	ticketID       string
}

func dispatchSortKeyLess(a, b dispatchSortKey) bool {
	if a.pinned != b.pinned {
		return a.pinned
	}
	if a.pinned && a.queueRank != b.queueRank {
		return a.queueRank < b.queueRank
	}
	if a.inProgress != b.inProgress {
		return a.inProgress
	}
	if a.groupPrio != b.groupPrio {
		return a.groupPrio < b.groupPrio
	}
	if !a.groupCreatedAt.Equal(b.groupCreatedAt) {
		return a.groupCreatedAt.Before(b.groupCreatedAt)
	}
	if a.groupID != b.groupID {
		return a.groupID < b.groupID
	}
	if a.subInProgress != b.subInProgress {
		return a.subInProgress
	}
	if a.subPrio != b.subPrio {
		return a.subPrio < b.subPrio
	}
	if !a.subCreatedAt.Equal(b.subCreatedAt) {
		return a.subCreatedAt.Before(b.subCreatedAt)
	}
	if a.subID != b.subID {
		return a.subID < b.subID
	}
	if a.ticketPrio != b.ticketPrio {
		return a.ticketPrio < b.ticketPrio
	}
	if !a.ticketCreated.Equal(b.ticketCreated) {
		return a.ticketCreated.Before(b.ticketCreated)
	}
	return a.ticketID < b.ticketID
}

// orderDispatchableTickets orders ready tickets deterministically according to each
// project's effective dispatch_unit ("initiative" | "epic" | "ticket").
//
//   - epic (default): prioritizes tickets in epics already in progress, then highest-priority
//     active epics, keeping sibling tickets of an epic together before spreading across unrelated epics.
//   - initiative: prioritizes tickets in initiatives already in progress (sub-grouped by epic),
//     then highest-priority initiatives.
//   - ticket: orders strictly by global ticket priority (P0..P3), then created_at, then id.
func orderDispatchableTickets(
	ready []store.Ticket,
	allByProject map[string][]store.Ticket,
	unitForProject func(projectID string) string,
) []store.Ticket {
	if len(ready) <= 1 {
		out := make([]store.Ticket, len(ready))
		copy(out, ready)
		return out
	}

	type projectIndex struct {
		byID          map[string]store.Ticket
		epicInProg    map[string]bool
		initInProg    map[string]bool
		epicBestPrio  map[string]int
		initBestPrio  map[string]int
		effectiveUnit string
	}
	projIdx := make(map[string]*projectIndex, len(allByProject))

	getIndex := func(projectID string) *projectIndex {
		if idx, ok := projIdx[projectID]; ok {
			return idx
		}
		all := allByProject[projectID]
		byID := make(map[string]store.Ticket, len(all))
		for _, t := range all {
			byID[t.ID] = t
		}
		epicInProg := map[string]bool{}
		initInProg := map[string]bool{}
		epicBestPrio := map[string]int{}
		initBestPrio := map[string]int{}

		for _, t := range all {
			switch t.Kind {
			case store.TicketKindEpic:
				epicBestPrio[t.ID] = ticketPriorityRank(t.Priority)
				if isContainerActiveStatus(t.Status) {
					epicInProg[t.ID] = true
				}
			case store.TicketKindInitiative:
				initBestPrio[t.ID] = ticketPriorityRank(t.Priority)
				if isContainerActiveStatus(t.Status) {
					initInProg[t.ID] = true
				}
			default:
				if isWorkInProgressStatus(t.Status) {
					epic, init := resolveTicketAncestors(t, byID)
					if epic != nil {
						epicInProg[epic.ID] = true
					}
					if init != nil {
						initInProg[init.ID] = true
					}
				}
			}
		}

		unit := store.DispatchUnitEpic
		if unitForProject != nil {
			if u := store.NormalizeDispatchUnit(unitForProject(projectID)); store.ValidDispatchUnit(u) {
				unit = u
			}
		}
		idx := &projectIndex{
			byID:          byID,
			epicInProg:    epicInProg,
			initInProg:    initInProg,
			epicBestPrio:  epicBestPrio,
			initBestPrio:  initBestPrio,
			effectiveUnit: unit,
		}
		projIdx[projectID] = idx
		return idx
	}

	// Fold ready tickets' priorities into their parent epic/initiative group priority so
	// an epic containing a P0 ticket ranks ahead of a P2 epic even when both epics are P2.
	for _, tk := range ready {
		idx := getIndex(tk.ProjectID)
		if _, ok := idx.byID[tk.ID]; !ok {
			idx.byID[tk.ID] = tk
		}
		prio := ticketPriorityRank(tk.Priority)
		epic, init := resolveTicketAncestors(tk, idx.byID)
		if epic != nil {
			if cur, ok := idx.epicBestPrio[epic.ID]; !ok || prio < cur {
				idx.epicBestPrio[epic.ID] = prio
			}
		}
		if init != nil {
			if cur, ok := idx.initBestPrio[init.ID]; !ok || prio < cur {
				idx.initBestPrio[init.ID] = prio
			}
		}
	}

	type keyed struct {
		ticket store.Ticket
		key    dispatchSortKey
	}
	items := make([]keyed, 0, len(ready))
	for _, tk := range ready {
		idx := getIndex(tk.ProjectID)
		prio := ticketPriorityRank(tk.Priority)
		k := dispatchSortKey{
			pinned:         tk.QueueRank > 0,
			queueRank:      tk.QueueRank,
			groupPrio:      prio,
			groupCreatedAt: tk.CreatedAt,
			groupID:        tk.ID,
			subPrio:        prio,
			subCreatedAt:   tk.CreatedAt,
			subID:          tk.ID,
			ticketPrio:     prio,
			ticketCreated:  tk.CreatedAt,
			ticketID:       tk.ID,
		}
		switch idx.effectiveUnit {
		case store.DispatchUnitEpic:
			if epic, _ := resolveTicketAncestors(tk, idx.byID); epic != nil {
				k.inProgress = idx.epicInProg[epic.ID]
				k.groupPrio = idx.epicBestPrio[epic.ID]
				k.groupCreatedAt = epic.CreatedAt
				k.groupID = epic.ID
			}
		case store.DispatchUnitInitiative:
			epic, init := resolveTicketAncestors(tk, idx.byID)
			if init != nil {
				k.inProgress = idx.initInProg[init.ID]
				k.groupPrio = idx.initBestPrio[init.ID]
				k.groupCreatedAt = init.CreatedAt
				k.groupID = init.ID
				if epic != nil {
					k.subInProgress = idx.epicInProg[epic.ID]
					k.subPrio = idx.epicBestPrio[epic.ID]
					k.subCreatedAt = epic.CreatedAt
					k.subID = epic.ID
				}
			} else if epic != nil {
				k.inProgress = idx.epicInProg[epic.ID]
				k.groupPrio = idx.epicBestPrio[epic.ID]
				k.groupCreatedAt = epic.CreatedAt
				k.groupID = epic.ID
			}
		case store.DispatchUnitTicket:
			// Already initialized to pure ticket priority + created_at + id.
		}
		items = append(items, keyed{ticket: tk, key: k})
	}

	sort.SliceStable(items, func(i, j int) bool {
		return dispatchSortKeyLess(items[i].key, items[j].key)
	})

	out := make([]store.Ticket, len(items))
	for i, it := range items {
		out[i] = it.ticket
	}
	return out
}

type epicAffinityPlan struct {
	enabled        bool
	epicID         string
	epicSID        string
	workerScores   map[string]float64
	preferredIDs   []string
	preferredNames []string
}

func (p epicAffinityPlan) score(w store.Worker) float64 {
	if !p.enabled || len(p.workerScores) == 0 {
		return 0
	}
	return p.workerScores[w.ID]
}

func (p epicAffinityPlan) explain(chosen store.Worker, ok bool) *EpicAffinityExplain {
	ex := &EpicAffinityExplain{
		Enabled:        p.enabled,
		EpicID:         p.epicID,
		EpicSID:        p.epicSID,
		PreferredIDs:   p.preferredIDs,
		PreferredNames: p.preferredNames,
	}
	if !p.enabled {
		ex.Reason = "epic_affinity disabled"
		return ex
	}
	if p.epicID == "" {
		ex.Reason = "ticket has no epic parent"
		return ex
	}
	if len(p.preferredIDs) == 0 {
		ex.Reason = "no sibling tickets in this epic have run yet"
		return ex
	}
	if ok {
		if sc := p.workerScores[chosen.ID]; sc > 0 {
			ex.Matched = true
			ex.Bonus = placement.WeightEpicAffinity * sc
			ex.Reason = fmt.Sprintf("placed on preferred epic machine %s (sibling ticket active or recently hosted there)", chosen.Name)
			return ex
		}
		ex.Reason = fmt.Sprintf("preferred epic machine(s) [%s] unavailable or outranked; fell back to %s", strings.Join(p.preferredNames, ", "), chosen.Name)
		return ex
	}
	ex.Reason = fmt.Sprintf("preferred epic machine(s) [%s]; no eligible machine available", strings.Join(p.preferredNames, ", "))
	return ex
}

func (h *Hub) epicAffinityForTicket(ctx context.Context, projectID, ticketID string) (epicAffinityPlan, func(store.Worker) float64) {
	if h == nil || h.store == nil {
		return epicAffinityPlan{enabled: true}, nil
	}
	if strings.TrimSpace(ticketID) != "" && strings.TrimSpace(projectID) == "" {
		if tk, err := h.store.GetTicket(ctx, ticketID); err == nil {
			projectID = tk.ProjectID
		}
	}
	var allTickets []store.Ticket
	if strings.TrimSpace(projectID) != "" && strings.TrimSpace(ticketID) != "" {
		allTickets, _ = h.store.ListTickets(ctx, store.TicketFilter{ProjectID: projectID, Limit: 2000})
	}
	return h.epicAffinityForTicketWithTickets(ctx, projectID, ticketID, allTickets, nil)
}

func (h *Hub) epicAffinityForTicketWithTickets(
	ctx context.Context,
	projectID, ticketID string,
	projectTickets []store.Ticket,
	passEpicWorkers map[string]string,
) (epicAffinityPlan, func(store.Worker) float64) {
	enabled := h.effectiveEpicAffinity(ctx, projectID)
	plan := epicAffinityPlan{enabled: enabled}
	if !enabled || strings.TrimSpace(ticketID) == "" {
		return plan, nil
	}

	byID := make(map[string]store.Ticket, len(projectTickets))
	for _, t := range projectTickets {
		byID[t.ID] = t
	}
	tk, ok := byID[ticketID]
	if !ok {
		var err error
		tk, err = h.store.GetTicket(ctx, ticketID)
		if err != nil {
			return plan, nil
		}
		byID[tk.ID] = tk
	}

	epic, _ := resolveTicketAncestors(tk, byID)
	if epic == nil {
		return plan, nil
	}
	plan.epicID = epic.ID
	plan.epicSID = epic.SID

	scores := map[string]float64{}
	setScore := func(workerID string, sc float64) {
		workerID = strings.TrimSpace(workerID)
		if workerID == "" {
			return
		}
		if sc > scores[workerID] {
			scores[workerID] = sc
		}
	}

	// If another sibling of this epic was just claimed in the current scheduler pass,
	// treat that worker as actively hosting the epic.
	if wid := passEpicWorkers[epic.ID]; wid != "" {
		setScore(wid, epicAffinityScoreActive)
	}

	for _, sib := range projectTickets {
		if sib.ID == tk.ID || store.IsContainerKind(sib.Kind) {
			continue
		}
		sibEpic, _ := resolveTicketAncestors(sib, byID)
		if sibEpic == nil || sibEpic.ID != epic.ID {
			continue
		}
		if sib.Lease != nil && strings.TrimSpace(sib.Lease.WorkerID) != "" {
			setScore(sib.Lease.WorkerID, epicAffinityScoreActive)
			continue
		}
		if sib.Attempt > 0 {
			if attempts, err := h.store.ListAttempts(ctx, sib.ID, ""); err == nil {
				for i := len(attempts) - 1; i >= 0; i-- {
					if wid := strings.TrimSpace(attempts[i].WorkerID); wid != "" {
						setScore(wid, epicAffinityScoreRecent)
						break
					}
				}
			}
		}
	}

	if len(scores) == 0 {
		return plan, nil
	}

	ids := make([]string, 0, len(scores))
	for wid := range scores {
		ids = append(ids, wid)
	}
	sort.Slice(ids, func(i, j int) bool {
		if scores[ids[i]] != scores[ids[j]] {
			return scores[ids[i]] > scores[ids[j]]
		}
		return ids[i] < ids[j]
	})
	names := make([]string, 0, len(ids))
	for _, wid := range ids {
		names = append(names, h.workerLabel(ctx, wid))
	}

	plan.workerScores = scores
	plan.preferredIDs = ids
	plan.preferredNames = names
	return plan, plan.score
}
