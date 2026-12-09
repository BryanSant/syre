package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Operator labels, machine groups and Orchestrator chat scope (SYR-FJA2T).
//
// An Orchestrator chat's scope is a hard limit on where it may send work: the hub refuses a
// dispatch to a machine outside it, places unpinned work only on machines inside it, and
// the scheduler holds to it for work the chat queued. Offline machines stay in a scope
// and are skipped at dispatch like anywhere else.

// errOutOfScope is a dispatch to a machine outside a chat's scope or an issue's Run on.
type errOutOfScope struct {
	machine string
	sc      machineScope
}

func (e *errOutOfScope) Error() string {
	if e.sc.issue != "" {
		return fmt.Sprintf("%s is outside issue %s's Run on (%s); pick a machine it allows or ask the user to change the issue's Run on", e.machine, e.sc.issue, e.sc.label)
	}
	return fmt.Sprintf("%s is outside this chat's machines (%s); pick a machine in scope or ask the user to change the chat's machines", e.machine, e.sc.label)
}

// machineScope is a resolved target: the machine IDs it names now and how to say it.
type machineScope struct {
	target store.MachineTarget
	ids    map[string]bool
	label  string
	// issue is the issue's short id when this is an issue's Run on (SYR-0M4QQ).
	issue string
}

func (m machineScope) all() bool { return m.target.IsAll() }

// in reports whether a machine is inside the scope.
func (m machineScope) in(workerID string) bool { return m.all() || m.ids[workerID] }

// resolveScope resolves t against the current fleet, labels and groups.
func (h *Hub) resolveScope(ctx context.Context, t store.MachineTarget) machineScope {
	sc := machineScope{target: t, ids: map[string]bool{}}
	if t.IsAll() {
		sc.label = "All machines"
		return sc
	}
	workers, _ := h.store.ListWorkers(ctx)
	workerIDs := make([]string, 0, len(workers))
	names := map[string]string{}
	for _, w := range workers {
		workerIDs = append(workerIDs, w.ID)
		names[w.ID] = w.Name
	}
	labels, _ := h.store.ListMachineLabels(ctx)
	groups := map[string][]string{}
	var groupName string
	if t.Kind == store.TargetGroup {
		if g, err := h.store.GetMachineGroup(ctx, t.ID); err == nil {
			groups[g.ID] = g.WorkerIDs
			groupName = g.Name
		}
	}
	for _, id := range store.ResolveTarget(t, workerIDs, labels, groups) {
		sc.ids[id] = true
	}
	switch t.Kind {
	case store.TargetMachine:
		sc.label = cmp.Or(names[t.ID], t.ID)
	case store.TargetMachines:
		sc.label = fmt.Sprintf("%d machines", len(t.IDs))
		if len(t.IDs) == 1 {
			sc.label = cmp.Or(names[t.IDs[0]], t.IDs[0])
		}
	case store.TargetGroup:
		sc.label = "group " + cmp.Or(groupName, "(deleted)")
	case store.TargetLabel:
		sc.label = "label " + t.Label
	}
	return sc
}

// chatScope returns the scope of the Orchestrator chat ctx comes from; all machines for
// anything else (an agent chat, the user, an issue run).
func (h *Hub) chatScope(ctx context.Context) machineScope {
	o, ok := cause.ChatOriginFrom(ctx)
	if !ok || !o.Orchestrator {
		return machineScope{target: store.MachineTarget{Kind: store.TargetAll}, label: "All machines"}
	}
	return h.scopeOfChat(ctx, o.ID)
}

// scopeOfChat returns a chat's stored scope, resolved.
func (h *Hub) scopeOfChat(ctx context.Context, chatID string) machineScope {
	t := store.MachineTarget{Kind: store.TargetAll}
	if chatID != "" {
		if st, err := h.store.GetChatScope(ctx, chatID); err == nil {
			t = st
		}
	}
	return h.resolveScope(ctx, t)
}

// orchestratorScope is the scope of chatID when it is an Orchestrator chat; all machines for
// any other chat.
func (h *Hub) orchestratorScope(ctx context.Context, chatID string) machineScope {
	if cs, err := h.store.GetChatSession(ctx, chatID); err == nil && cs.FleetTools {
		return h.scopeOfChat(ctx, chatID)
	}
	return h.resolveScope(ctx, store.MachineTarget{Kind: store.TargetAll})
}

// issueScope is an issue's Run on, resolved (all machines when it has none).
func (h *Hub) issueScope(ctx context.Context, issueID string) machineScope {
	t := store.MachineTarget{Kind: store.TargetAll}
	sid := issueID
	if issueID != "" {
		if st, err := h.store.GetIssueScope(ctx, issueID); err == nil {
			t = st
		}
		if tk, err := h.store.GetIssue(ctx, issueID); err == nil && tk.SID != "" {
			sid = tk.SID
		}
	}
	sc := h.resolveScope(ctx, t)
	sc.issue = sid
	return sc
}

// scopeOverlap reports whether a and b (both resolved) share a machine.
func scopeOverlap(a, b machineScope) bool {
	if a.all() || b.all() {
		return true
	}
	for id := range a.ids {
		if b.ids[id] {
			return true
		}
	}
	return false
}

// applyScopes refuses a selector outside either scope or scopes that cannot both hold,
// then drops machines outside them; the drops are returned as rejections.
func applyScopes(workers, candidates []store.Worker, sel fleetapi.WorkerSelector, scopes ...machineScope) ([]store.Worker, []fleetapi.Rejection, error) {
	var live []machineScope
	for _, sc := range scopes {
		if !sc.all() {
			live = append(live, sc)
		}
	}
	for _, sc := range live {
		if err := scopeAllowsSelector(sc, workers, sel); err != nil {
			return nil, nil, err
		}
		if len(sc.ids) == 0 {
			if sc.issue != "" {
				return nil, nil, fmt.Errorf("issue %s's Run on (%s) names no machine right now; ask the user to change it", sc.issue, sc.label)
			}
			return nil, nil, fmt.Errorf("this chat's machines (%s) name no machine right now; ask the user to change the chat's machines", sc.label)
		}
	}
	if len(live) == 2 && !scopeOverlap(live[0], live[1]) {
		return nil, nil, fmt.Errorf("this chat's machines (%s) and issue %s's Run on (%s) share no machine; ask the user to change one of them", live[0].label, live[1].issue, live[1].label)
	}
	var rejected []fleetapi.Rejection
	for _, sc := range live {
		var dropped []fleetapi.Rejection
		candidates, dropped = filterScope(candidates, sc)
		rejected = append(rejected, dropped...)
	}
	return candidates, rejected, nil
}

// filterScope drops machines outside sc, recording each as a rejection.
func filterScope(workers []store.Worker, sc machineScope) ([]store.Worker, []fleetapi.Rejection) {
	if sc.all() {
		return workers, nil
	}
	kept := make([]store.Worker, 0, len(workers))
	var rejected []fleetapi.Rejection
	for _, w := range workers {
		if sc.in(w.ID) {
			kept = append(kept, w)
			continue
		}
		reason := "user scope (" + sc.label + ")"
		if sc.issue != "" {
			reason = "user scope (issue: " + sc.label + ")"
		}
		rejected = append(rejected, fleetapi.Rejection{WorkerID: w.ID, WorkerName: w.Name, Reason: reason})
	}
	return kept, rejected
}

// scopeAllowsSelector refuses a selector that names a machine (by ID or name) outside sc.
func scopeAllowsSelector(sc machineScope, workers []store.Worker, sel fleetapi.WorkerSelector) error {
	for _, w := range workers {
		named := (sel.WorkerID != "" && w.ID == sel.WorkerID) || (sel.WorkerID == "" && sel.Name != "" && strings.EqualFold(w.Name, sel.Name))
		if named && !sc.in(w.ID) {
			return &errOutOfScope{machine: w.Name, sc: sc}
		}
	}
	return nil
}

// normalizeTarget checks t names machines and groups that exist, resolving machine
// names and short ids to machine IDs.
func (h *Hub) normalizeTarget(ctx context.Context, t store.MachineTarget) (store.MachineTarget, error) {
	t, err := t.Normalize()
	if err != nil {
		return t, err
	}
	machine := func(ref string) (string, error) {
		id := h.resolveMachine(ctx, ref)
		if _, err := h.store.GetWorker(ctx, id); err != nil {
			return "", fmt.Errorf("no machine %q", ref)
		}
		return id, nil
	}
	switch t.Kind {
	case store.TargetMachine:
		if t.ID, err = machine(t.ID); err != nil {
			return t, err
		}
	case store.TargetMachines:
		for i, ref := range t.IDs {
			if t.IDs[i], err = machine(ref); err != nil {
				return t, err
			}
		}
	case store.TargetGroup:
		g, err := h.findGroup(ctx, t.ID)
		if err != nil {
			return t, err
		}
		t.ID = g.ID
	}
	return t, nil
}

// findGroup finds a group by ID or name (any case).
func (h *Hub) findGroup(ctx context.Context, ref string) (store.MachineGroup, error) {
	ref = strings.TrimSpace(ref)
	if g, err := h.store.GetMachineGroup(ctx, ref); err == nil {
		return g, nil
	}
	groups, err := h.store.ListMachineGroups(ctx)
	if err != nil {
		return store.MachineGroup{}, err
	}
	for _, g := range groups {
		if strings.EqualFold(g.Name, ref) {
			return g, nil
		}
	}
	return store.MachineGroup{}, fmt.Errorf("no machine group %q", ref)
}

// broadcastMachineLabels sends one machine's labels to the browsers.
func (h *Hub) broadcastMachineLabels(ctx context.Context, workerID string) []string {
	all, _ := h.store.ListMachineLabels(ctx)
	labels := all[workerID]
	if labels == nil {
		labels = []string{}
	}
	h.broadcastFleetUpdate(protocol.FleetKindMachineLabels, machineLabelsUpdate{WorkerID: workerID, Labels: labels})
	return labels
}

type machineLabelsUpdate struct {
	WorkerID string   `json:"worker_id"`
	Labels   []string `json:"labels"`
}

// machineGroups lists the groups (never nil).
func (h *Hub) machineGroups(ctx context.Context) []store.MachineGroup {
	groups, _ := h.store.ListMachineGroups(ctx)
	if groups == nil {
		groups = []store.MachineGroup{}
	}
	return groups
}

func (h *Hub) broadcastMachineGroups(ctx context.Context) {
	h.broadcastFleetUpdate(protocol.FleetKindMachineGroups, h.machineGroups(ctx))
}

// labelMachine adds (or with remove, removes) labels on a machine.
func (h *Hub) labelMachine(ctx context.Context, workerID string, labels []string, remove bool) ([]string, error) {
	if _, err := h.store.GetWorker(ctx, workerID); err != nil {
		return nil, err
	}
	for _, raw := range labels {
		l, err := store.NormalizeLabel(raw)
		if err != nil {
			return nil, err
		}
		if remove {
			err = h.store.RemoveMachineLabel(ctx, workerID, l)
		} else {
			err = h.store.AddMachineLabel(ctx, workerID, l)
		}
		if err != nil {
			return nil, err
		}
	}
	return h.broadcastMachineLabels(ctx, workerID), nil
}

// saveGroup creates a group, or with id set renames it and replaces its members.
func (h *Hub) saveGroup(ctx context.Context, id, name string, machines []string) (store.MachineGroup, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return store.MachineGroup{}, errors.New("a group needs a name")
	}
	if len([]rune(name)) > 60 {
		return store.MachineGroup{}, errors.New("group name is longer than 60 characters")
	}
	members := make([]string, 0, len(machines))
	for _, ref := range machines {
		mid := h.resolveMachine(ctx, strings.TrimSpace(ref))
		if _, err := h.store.GetWorker(ctx, mid); err != nil {
			return store.MachineGroup{}, fmt.Errorf("no machine %q", ref)
		}
		if !slices.Contains(members, mid) {
			members = append(members, mid)
		}
	}
	var g store.MachineGroup
	var err error
	if id == "" {
		g, err = h.store.CreateMachineGroup(ctx, store.MachineGroup{Name: name, WorkerIDs: members, CreatedBy: cause.DescribeActor(cause.From(ctx))})
	} else {
		g, err = h.store.GetMachineGroup(ctx, id)
		if err == nil {
			g.Name, g.WorkerIDs = name, members
			err = h.store.UpdateMachineGroup(ctx, g)
		}
	}
	if errors.Is(err, store.ErrConflict) {
		return g, fmt.Errorf("a group named %q already exists", name)
	}
	if err != nil {
		return g, err
	}
	h.broadcastMachineGroups(ctx)
	return h.store.GetMachineGroup(ctx, g.ID)
}

// scopeSummary is fleet_status's view of the saved groups and, for an Orchestrator chat, the
// machines it may send work to.
func (h *Hub) scopeSummary(ctx context.Context, workers []fleetapi.WorkerStatusView) (groups []string, scope string) {
	names := map[string]string{}
	for _, w := range workers {
		names[w.ID] = w.Name
	}
	nameList := func(ids []string) string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			out = append(out, cmp.Or(names[id], id))
		}
		return strings.Join(out, ", ")
	}
	for _, g := range h.machineGroups(ctx) {
		groups = append(groups, g.Name+": "+cmp.Or(nameList(g.WorkerIDs), "(empty)"))
	}
	if o, ok := cause.ChatOriginFrom(ctx); ok && o.Orchestrator {
		sc := h.scopeOfChat(ctx, o.ID)
		if sc.all() {
			return groups, "All machines"
		}
		var in []string
		for _, w := range workers {
			if sc.in(w.ID) {
				in = append(in, w.ID)
			}
		}
		scope = fmt.Sprintf("%s: %s. Work goes only to these machines; the user changes them in the chat.", sc.label, cmp.Or(nameList(in), "no machines"))
	}
	return groups, scope
}

// --- REST ----------------------------------------------------------------------------

func (s *Server) registerMachineScopeRoutes() {
	s.mux.Handle("GET /api/machine-labels", s.requireBrowserAuth(s.handleListMachineLabels))
	s.mux.Handle("POST /api/workers/{id}/labels", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleAddMachineLabel)))
	s.mux.Handle("DELETE /api/workers/{id}/labels/{label}", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleRemoveMachineLabel)))
	s.mux.Handle("GET /api/machine-groups", s.requireBrowserAuth(s.handleListMachineGroups))
	s.mux.Handle("POST /api/machine-groups", s.requireBrowserAuth(s.handleSaveMachineGroup))
	s.mux.Handle("PUT /api/machine-groups/{id}", s.requireBrowserAuth(s.handleSaveMachineGroup))
	s.mux.Handle("DELETE /api/machine-groups/{id}", s.requireBrowserAuth(s.handleDeleteMachineGroup))
	s.mux.Handle("GET /api/chats/{id}/scope", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleGetChatScope)))
	s.mux.Handle("PUT /api/chats/{id}/scope", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSetChatScope)))
	s.mux.Handle("GET /api/issues/{id}/scope", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssueScope)))
	s.mux.Handle("PUT /api/issues/{id}/scope", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleSetIssueScope)))
}

func (s *Server) handleListMachineLabels(w http.ResponseWriter, r *http.Request) {
	labels, err := s.store.ListMachineLabels(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"labels": labels})
}

func (s *Server) handleAddMachineLabel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label string `json:"label"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	s.writeLabels(w, r, []string{body.Label}, false)
}

func (s *Server) handleRemoveMachineLabel(w http.ResponseWriter, r *http.Request) {
	s.writeLabels(w, r, []string{r.PathValue("label")}, true)
}

func (s *Server) writeLabels(w http.ResponseWriter, r *http.Request, labels []string, remove bool) {
	id := s.hub.resolveMachine(r.Context(), r.PathValue("id"))
	got, err := s.hub.labelMachine(r.Context(), id, labels, remove)
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine not found"})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, machineLabelsUpdate{WorkerID: id, Labels: got})
	}
}

func (s *Server) handleListMachineGroups(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"groups": s.hub.machineGroups(r.Context())})
}

func (s *Server) handleSaveMachineGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string   `json:"name"`
		WorkerIDs []string `json:"worker_ids"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	id := r.PathValue("id")
	if id != "" {
		if _, err := s.store.GetMachineGroup(r.Context(), id); err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine group not found"})
			return
		}
	}
	g, err := s.hub.saveGroup(r.Context(), id, body.Name, body.WorkerIDs)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "already exists") {
			code = http.StatusConflict
		}
		hubapi.WriteJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	status := http.StatusOK
	if id == "" {
		status = http.StatusCreated
	}
	hubapi.WriteJSON(w, status, g)
}

func (s *Server) handleDeleteMachineGroup(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteMachineGroup(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine group not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastMachineGroups(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// chatScopeView is a chat's scope with what it names now.
type chatScopeView struct {
	ChatID     string              `json:"chat_id"`
	Scope      store.MachineTarget `json:"scope"`
	Label      string              `json:"label"`
	MachineIDs []string            `json:"machine_ids"`
}

func (h *Hub) chatScopeView(ctx context.Context, chatID string) chatScopeView {
	sc := h.scopeOfChat(ctx, chatID)
	v := chatScopeView{ChatID: chatID, Scope: sc.target, Label: sc.label, MachineIDs: []string{}}
	if sc.all() {
		return v
	}
	workers, _ := h.store.ListWorkers(ctx)
	for _, w := range workers {
		if sc.in(w.ID) {
			v.MachineIDs = append(v.MachineIDs, w.ID)
		}
	}
	return v
}

func (s *Server) handleGetChatScope(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetChatSession(r.Context(), id); err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.hub.chatScopeView(r.Context(), id))
}

func (s *Server) handleSetChatScope(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	cs, err := s.store.GetChatSession(ctx, id)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
		return
	}
	if !cs.FleetTools {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "only an Orchestrator chat has machines to choose; an agent chat runs on its own machine"})
		return
	}
	var body store.MachineTarget
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	t, err := s.hub.normalizeTarget(ctx, body)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.store.SetChatScope(ctx, id, t); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	v := s.hub.chatScopeView(ctx, id)
	s.hub.broadcastFleetUpdate(protocol.FleetKindChatScope, v)
	hubapi.WriteJSON(w, http.StatusOK, v)
}

// issueScopeView is an issue's Run on with what it names now (SYR-0M4QQ).
type issueScopeView struct {
	IssueID    string              `json:"issue_id"`
	Scope      store.MachineTarget `json:"scope"`
	Label      string              `json:"label"`
	MachineIDs []string            `json:"machine_ids"`
}

func (h *Hub) issueScopeView(ctx context.Context, issueID string) issueScopeView {
	sc := h.issueScope(ctx, issueID)
	v := issueScopeView{IssueID: issueID, Scope: sc.target, Label: sc.label, MachineIDs: []string{}}
	if sc.all() {
		return v
	}
	workers, _ := h.store.ListWorkers(ctx)
	for _, w := range workers {
		if sc.in(w.ID) {
			v.MachineIDs = append(v.MachineIDs, w.ID)
		}
	}
	return v
}

func (s *Server) handleGetIssueScope(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.hub.issueScopeView(r.Context(), id))
}

func (s *Server) handleSetIssueScope(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(ctx, id); err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "issue not found"})
		return
	}
	var body store.MachineTarget
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	t, err := s.hub.normalizeTarget(ctx, body)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.store.SetIssueScope(ctx, id, t); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	v := s.hub.issueScopeView(ctx, id)
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssueScope, v)
	// An issue that waited for a machine may fit one now.
	s.hub.kickScheduler()
	hubapi.WriteJSON(w, http.StatusOK, v)
}

// label is manage_work label and unlabel: it adds the item's labels to its machine,
// or removes them.
func (b *workBatch) label(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	m := strings.TrimSpace(item.Machine)
	if m == "" || len(item.Labels) == 0 {
		return nil, errors.New(string(b.action) + " needs machine and labels")
	}
	id := b.svc.hub.resolveMachine(ctx, m)
	labels, err := b.svc.hub.labelMachine(ctx, id, item.Labels, b.action == fleetapi.WorkActionUnlabel)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("no machine %q", m)
	}
	if err != nil {
		return nil, err
	}
	return machineLabelsUpdate{WorkerID: id, Labels: labels}, nil
}

// group is manage_work group: it creates a machine group, or replaces the one the
// item's id names.
func (b *workBatch) group(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	id := ""
	if ref := strings.TrimSpace(item.ID); ref != "" {
		g, err := b.svc.hub.findGroup(ctx, ref)
		if err != nil {
			return nil, err
		}
		id = g.ID
	}
	return b.svc.hub.saveGroup(ctx, id, item.Title, item.GroupMachines())
}

// ungroup is manage_work ungroup: it deletes the machine group the item's id or title names.
func (b *workBatch) ungroup(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	g, err := b.svc.hub.findGroup(ctx, cmp.Or(strings.TrimSpace(item.ID), strings.TrimSpace(item.Title)))
	if err != nil {
		return nil, err
	}
	if err := b.svc.store.DeleteMachineGroup(ctx, g.ID); err != nil {
		return nil, err
	}
	b.svc.hub.broadcastMachineGroups(ctx)
	return map[string]any{"ok": true, "deleted": g.Name}, nil
}
