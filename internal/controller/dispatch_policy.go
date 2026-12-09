package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/placement"
	"github.com/BryanSant/syre/internal/store"
)

const (
	// dispatchUnitSetting is the fleet default for scheduling granularity:
	// "initiative" | "epic" (default) | "issue" (SYR-RMP1P).
	dispatchUnitSetting = "dispatch_unit"
	// epicAffinitySetting is the fleet default for epic machine affinity (default true; SYR-RMP1P).
	epicAffinitySetting = "epic_affinity"

	epicAffinityScoreActive = 1.0
	epicAffinityScoreRecent = 0.8
)

func (h *Hub) fleetDispatchUnit(ctx context.Context) string {
	if h == nil || h.store == nil {
		return store.DispatchUnitEpic
	}
	raw, _, err := h.store.GetSetting(ctx, dispatchUnitSetting)
	if err != nil {
		return store.DispatchUnitEpic
	}
	return parseDispatchUnit(raw)
}

// parseDispatchUnit is the fleet dispatch unit a stored dispatch_unit value names.
func parseDispatchUnit(raw string) string {
	if v := store.NormalizeDispatchUnit(raw); store.ValidDispatchUnit(v) {
		return v
	}
	return store.DispatchUnitEpic
}

func (h *Hub) fleetEpicAffinity(ctx context.Context) bool {
	if h == nil || h.store == nil {
		return true
	}
	raw, _, err := h.store.GetSetting(ctx, epicAffinitySetting)
	if err != nil {
		return true
	}
	return parseEpicAffinity(raw)
}

// parseEpicAffinity is whether a stored epic_affinity value leaves affinity on.
func parseEpicAffinity(raw string) bool {
	return !strings.EqualFold(strings.TrimSpace(raw), "false")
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

// resolveIssueAncestors walks ParentID links from tk upward (with a cycle guard)
// and returns the nearest epic ancestor and nearest initiative ancestor.
func resolveIssueAncestors(tk store.Issue, byID map[string]store.Issue) (epic *store.Issue, initiative *store.Issue) {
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
		if epic == nil && parent.Kind == store.IssueKindEpic {
			p := parent
			epic = &p
		}
		if initiative == nil && parent.Kind == store.IssueKindInitiative {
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

func issuePriorityRank(p string) int {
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

func isWorkInProgressStatus(status store.IssueStatus) bool {
	switch status {
	case store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview, store.IssueStatusDone:
		return true
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusFailed, store.IssueStatusCanceled:
		fallthrough
	default:
		return false
	}
}

func isContainerActiveStatus(status store.IssueStatus) bool {
	switch status {
	case store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview:
		return true
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
		fallthrough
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
	issuePrio      int
	issueCreated   time.Time
	issueID        string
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
	if a.issuePrio != b.issuePrio {
		return a.issuePrio < b.issuePrio
	}
	if !a.issueCreated.Equal(b.issueCreated) {
		return a.issueCreated.Before(b.issueCreated)
	}
	return a.issueID < b.issueID
}

// orderDispatchableIssues orders ready issues deterministically according to each
// project's effective dispatch_unit ("initiative" | "epic" | "issue").
//
//   - epic (default): prioritizes issues in epics already in progress, then highest-priority
//     active epics, keeping sibling issues of an epic together before spreading across unrelated epics.
//   - initiative: prioritizes issues in initiatives already in progress (sub-grouped by epic),
//     then highest-priority initiatives.
//   - issue: orders strictly by global issue priority (P0..P3), then created_at, then id.
func orderDispatchableIssues(
	ready []store.Issue,
	allByProject map[string][]store.Issue,
	unitForProject func(projectID string) string,
) []store.Issue {
	if len(ready) <= 1 {
		out := make([]store.Issue, len(ready))
		copy(out, ready)
		return out
	}
	o := &issueOrdering{
		allByProject:   allByProject,
		unitForProject: unitForProject,
		projIdx:        make(map[string]*dispatchProjectIndex, len(allByProject)),
	}

	// Fold ready issues' priorities into their parent epic/initiative group priority so
	// an epic containing a P0 issue ranks ahead of a P2 epic even when both epics are P2.
	for _, tk := range ready {
		o.index(tk.ProjectID).foldReady(tk)
	}

	type keyed struct {
		issue store.Issue
		key   dispatchSortKey
	}
	items := make([]keyed, 0, len(ready))
	for _, tk := range ready {
		items = append(items, keyed{issue: tk, key: o.index(tk.ProjectID).sortKey(tk)})
	}

	sort.SliceStable(items, func(i, j int) bool {
		return dispatchSortKeyLess(items[i].key, items[j].key)
	})

	out := make([]store.Issue, len(items))
	for i, it := range items {
		out[i] = it.issue
	}
	return out
}

// issueOrdering is one orderDispatchableIssues call: every project's issues, its
// dispatch unit, and the per-project indexes built so far.
type issueOrdering struct {
	allByProject   map[string][]store.Issue
	unitForProject func(projectID string) string
	projIdx        map[string]*dispatchProjectIndex
}

// dispatchProjectIndex is what ordering needs of one project: its issues by id, the
// epics and initiatives in progress, their best priorities, and its dispatch unit.
type dispatchProjectIndex struct {
	byID          map[string]store.Issue
	epicInProg    map[string]bool
	initInProg    map[string]bool
	epicBestPrio  map[string]int
	initBestPrio  map[string]int
	effectiveUnit string
}

// index is the project's index, built on first use.
func (o *issueOrdering) index(projectID string) *dispatchProjectIndex {
	if idx, ok := o.projIdx[projectID]; ok {
		return idx
	}
	unit := store.DispatchUnitEpic
	if o.unitForProject != nil {
		if u := store.NormalizeDispatchUnit(o.unitForProject(projectID)); store.ValidDispatchUnit(u) {
			unit = u
		}
	}
	idx := newDispatchProjectIndex(o.allByProject[projectID], unit)
	o.projIdx[projectID] = idx
	return idx
}

// newDispatchProjectIndex indexes a project's issues: epics' and initiatives' own
// priorities, and which of them are active or hold work in progress.
func newDispatchProjectIndex(all []store.Issue, unit string) *dispatchProjectIndex {
	idx := &dispatchProjectIndex{
		byID:          make(map[string]store.Issue, len(all)),
		epicInProg:    map[string]bool{},
		initInProg:    map[string]bool{},
		epicBestPrio:  map[string]int{},
		initBestPrio:  map[string]int{},
		effectiveUnit: unit,
	}
	for _, t := range all {
		idx.byID[t.ID] = t
	}
	for _, t := range all {
		switch t.Kind {
		case store.IssueKindEpic:
			idx.epicBestPrio[t.ID] = issuePriorityRank(t.Priority)
			if isContainerActiveStatus(t.Status) {
				idx.epicInProg[t.ID] = true
			}
		case store.IssueKindInitiative:
			idx.initBestPrio[t.ID] = issuePriorityRank(t.Priority)
			if isContainerActiveStatus(t.Status) {
				idx.initInProg[t.ID] = true
			}
		case store.IssueKindFeature, store.IssueKindBug, store.IssueKindChore, store.IssueKindSpike:
			fallthrough
		default:
			if isWorkInProgressStatus(t.Status) {
				epic, init := resolveIssueAncestors(t, idx.byID)
				if epic != nil {
					idx.epicInProg[epic.ID] = true
				}
				if init != nil {
					idx.initInProg[init.ID] = true
				}
			}
		}
	}
	return idx
}

// foldReady adds a ready issue to the index and folds its priority into its epic's and
// initiative's best priority.
func (idx *dispatchProjectIndex) foldReady(tk store.Issue) {
	if _, ok := idx.byID[tk.ID]; !ok {
		idx.byID[tk.ID] = tk
	}
	prio := issuePriorityRank(tk.Priority)
	epic, init := resolveIssueAncestors(tk, idx.byID)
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

// sortKey is a ready issue's sort key under the project's dispatch unit: grouped by
// its epic, by its initiative then epic, or by the issue alone.
func (idx *dispatchProjectIndex) sortKey(tk store.Issue) dispatchSortKey {
	prio := issuePriorityRank(tk.Priority)
	k := dispatchSortKey{
		pinned:         tk.QueueRank > 0,
		queueRank:      tk.QueueRank,
		groupPrio:      prio,
		groupCreatedAt: tk.CreatedAt,
		groupID:        tk.ID,
		subPrio:        prio,
		subCreatedAt:   tk.CreatedAt,
		subID:          tk.ID,
		issuePrio:      prio,
		issueCreated:   tk.CreatedAt,
		issueID:        tk.ID,
	}
	switch idx.effectiveUnit {
	case store.DispatchUnitEpic:
		if epic, _ := resolveIssueAncestors(tk, idx.byID); epic != nil {
			idx.groupByEpic(&k, epic)
		}
	case store.DispatchUnitInitiative:
		epic, init := resolveIssueAncestors(tk, idx.byID)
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
			idx.groupByEpic(&k, epic)
		}
	case store.DispatchUnitIssue:
		// Already initialized to pure issue priority + created_at + id.
	}
	return k
}

// groupByEpic sets the key's group to the epic.
func (idx *dispatchProjectIndex) groupByEpic(k *dispatchSortKey, epic *store.Issue) {
	k.inProgress = idx.epicInProg[epic.ID]
	k.groupPrio = idx.epicBestPrio[epic.ID]
	k.groupCreatedAt = epic.CreatedAt
	k.groupID = epic.ID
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

func (p epicAffinityPlan) explain(chosen store.Worker, ok bool) *fleetapi.EpicAffinityExplain {
	ex := &fleetapi.EpicAffinityExplain{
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
		ex.Reason = "issue has no epic parent"
		return ex
	}
	if len(p.preferredIDs) == 0 {
		ex.Reason = "no sibling issues in this epic have run yet"
		return ex
	}
	if ok {
		if sc := p.workerScores[chosen.ID]; sc > 0 {
			ex.Matched = true
			ex.Bonus = placement.WeightEpicAffinity * sc
			ex.Reason = fmt.Sprintf("placed on preferred epic machine %s (sibling issue active or recently hosted there)", chosen.Name)
			return ex
		}
		ex.Reason = fmt.Sprintf("preferred epic machine(s) [%s] unavailable or outranked; fell back to %s", strings.Join(p.preferredNames, ", "), chosen.Name)
		return ex
	}
	ex.Reason = fmt.Sprintf("preferred epic machine(s) [%s]; no eligible machine available", strings.Join(p.preferredNames, ", "))
	return ex
}

func (h *Hub) epicAffinityForIssue(ctx context.Context, projectID, issueID string) (epicAffinityPlan, func(store.Worker) float64) {
	if h == nil || h.store == nil {
		return epicAffinityPlan{enabled: true}, nil
	}
	if strings.TrimSpace(issueID) != "" && strings.TrimSpace(projectID) == "" {
		if tk, err := h.store.GetIssue(ctx, issueID); err == nil {
			projectID = tk.ProjectID
		}
	}
	var allIssues []store.Issue
	if strings.TrimSpace(projectID) != "" && strings.TrimSpace(issueID) != "" {
		allIssues, _ = h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Limit: 2000})
	}
	return h.epicAffinityForIssueWithIssues(ctx, projectID, issueID, allIssues, nil)
}

func (h *Hub) epicAffinityForIssueWithIssues(
	ctx context.Context,
	projectID, issueID string,
	projectIssues []store.Issue,
	passEpicWorkers map[string]string,
) (epicAffinityPlan, func(store.Worker) float64) {
	enabled := h.effectiveEpicAffinity(ctx, projectID)
	plan := epicAffinityPlan{enabled: enabled}
	if !enabled || strings.TrimSpace(issueID) == "" {
		return plan, nil
	}

	byID := make(map[string]store.Issue, len(projectIssues))
	for _, t := range projectIssues {
		byID[t.ID] = t
	}
	tk, ok := byID[issueID]
	if !ok {
		var err error
		tk, err = h.store.GetIssue(ctx, issueID)
		if err != nil {
			return plan, nil
		}
		byID[tk.ID] = tk
	}

	epic, _ := resolveIssueAncestors(tk, byID)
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

	for _, sib := range projectIssues {
		if sib.ID == tk.ID || store.IsContainerKind(sib.Kind) {
			continue
		}
		sibEpic, _ := resolveIssueAncestors(sib, byID)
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
