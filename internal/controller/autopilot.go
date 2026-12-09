package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// autopilotGlobalSetting is the controller setting key for the global autopilot switch.
const autopilotGlobalSetting = "autopilot_global"

// AutopilotPlayState is whether autopilot plays (AutopilotState.State,
// AutopilotProjectState.State).
type AutopilotPlayState string

const (
	AutopilotStatePlaying  AutopilotPlayState = "playing"
	AutopilotStatePaused   AutopilotPlayState = "paused"
	AutopilotStateFinished AutopilotPlayState = "finished" // the project's work is all done
)

// autopilotRuntimeState tracks transient per-project completion state (finished) in memory
// until Play/Pause is toggled again.
type autopilotRuntimeState struct {
	mu       sync.Mutex
	finished map[string]bool
	// broadcastDue is a coalesced autopilot broadcast waiting to go out.
	broadcastDue bool
}

// autopilotBroadcastDelay coalesces the autopilot broadcasts a burst of issue updates
// asks for into one.
const autopilotBroadcastDelay = 150 * time.Millisecond

// AutopilotCounts summarizes issue counts relevant to the autopilot loop.
type AutopilotCounts struct {
	Dispatchable     int `json:"dispatchable"`
	Running          int `json:"running"`
	AwaitingDecision int `json:"awaiting_decision"`
	Review           int `json:"review"`
}

// AutopilotProjectState is the effective autopilot state and counts for one project.
type AutopilotProjectState struct {
	ProjectID       string `json:"project_id"`
	ProjectSID      string `json:"project_sid"`
	ProjectName     string `json:"project_name"`
	Play            bool   `json:"play"`
	Autopilot       bool   `json:"autopilot"`
	AutopilotPaused bool   `json:"autopilot_paused"`
	Global          bool   `json:"global"`
	FleetPaused     bool   `json:"fleet_paused"`
	// DirectivePaused is an active autopilot.pause directive on this project.
	DirectivePaused bool               `json:"directive_paused,omitempty"`
	State           AutopilotPlayState `json:"state"`
	Counts          AutopilotCounts    `json:"counts"`
}

// AutopilotState is the fleet-wide autopilot snapshot (global switch + every project).
type AutopilotState struct {
	Global      bool                    `json:"global"`
	FleetPaused bool                    `json:"fleet_paused"`
	State       AutopilotPlayState      `json:"state"`
	Counts      AutopilotCounts         `json:"counts"`
	Projects    []AutopilotProjectState `json:"projects"`
}

// AutopilotInput is the reusable input for autopilot control (exposed now via the MCP
// `autopilot` tool and reusable when folded into control/manage_work in A7).
type AutopilotInput struct {
	Project string `json:"project,omitempty" jsonschema:"Project id, sid (p…) or name; omit for global autopilot"`
	Action  string `json:"action" jsonschema:"Action: play, pause, or status"`
}

// AutopilotBackend is implemented by MCP backends that expose autopilot control.
type AutopilotBackend interface {
	Autopilot(ctx context.Context, in AutopilotInput) (any, error)
}

// autopilotGlobal reports whether the global autopilot switch (autopilot_global) is on.
func (h *Hub) autopilotGlobal(ctx context.Context) bool {
	if h == nil || h.store == nil {
		return false
	}
	raw, _, err := h.store.GetSetting(ctx, autopilotGlobalSetting)
	return err == nil && strings.EqualFold(strings.TrimSpace(raw), "true")
}

// isProjectAutopilotPlaying evaluates whether a project is allowed to dispatch issues
// under the autopilot precedence order:
//
//	fleet paused > project paused/directive > global/project play
//
// Specifically:
//  1. If Pause everything (fleet pause) is active, nothing dispatches even when playing.
//  2. If the project is explicitly paused (project.AutopilotPaused) or an
//     autopilot.pause directive is active, it does not dispatch even when
//     autopilot_global is on.
//  3. Otherwise, dispatch is enabled when either autopilot_global or project.Autopilot is on.
func isProjectAutopilotPlaying(proj store.Project, globalOn, fleetPaused, directivePaused bool) bool {
	if fleetPaused || proj.AutopilotPaused || directivePaused {
		return false
	}
	return globalOn || proj.Autopilot
}

func (h *Hub) isProjectAutopilotFinished(projectID string) bool {
	h.autopilot.mu.Lock()
	defer h.autopilot.mu.Unlock()
	return h.autopilot.finished[projectID]
}

func (h *Hub) setProjectAutopilotFinished(projectID string, finished bool) {
	if projectID == "" {
		return
	}
	h.autopilot.mu.Lock()
	defer h.autopilot.mu.Unlock()
	if h.autopilot.finished == nil {
		h.autopilot.finished = map[string]bool{}
	}
	if finished {
		h.autopilot.finished[projectID] = true
	} else {
		delete(h.autopilot.finished, projectID)
	}
}

func (h *Hub) clearAllAutopilotFinished() {
	h.autopilot.mu.Lock()
	clear(h.autopilot.finished)
	h.autopilot.mu.Unlock()
}

// workIssueCounts is CountWorkIssuesByStatus (none when the store cannot count).
func (h *Hub) workIssueCounts(ctx context.Context) map[string]map[string]int {
	counts, err := h.store.CountWorkIssuesByStatus(ctx)
	if err != nil {
		h.logger.Warn("count issues by status failed", "err", err)
	}
	return counts
}

// projectAutopilotCounts is a project's autopilot counts, from its work issues counted
// by status.
func (h *Hub) projectAutopilotCounts(ctx context.Context, projectID string, byStatus map[string]int) AutopilotCounts {
	c := AutopilotCounts{
		Running:          byStatus[store.IssueStatusRunning],
		AwaitingDecision: byStatus[store.IssueStatusAwaitingDecision],
		Review:           byStatus[store.IssueStatusReview],
	}
	if byStatus[store.IssueStatusReady] > 0 {
		if disp, err := h.store.ListDispatchableIssues(ctx, projectID, 1000); err == nil {
			c.Dispatchable = len(disp)
		}
	}
	return c
}

func (h *Hub) buildProjectAutopilotState(ctx context.Context, proj store.Project, globalOn, fleetPaused bool, byStatus map[string]int) AutopilotProjectState {
	directivePaused := h.projectDirectivePaused(ctx, proj.ID)
	playing := isProjectAutopilotPlaying(proj, globalOn, fleetPaused, directivePaused)
	state := AutopilotStatePaused
	switch {
	case fleetPaused:
		state = AutopilotStatePaused
	case playing:
		state = AutopilotStatePlaying
	case h.isProjectAutopilotFinished(proj.ID):
		state = AutopilotStateFinished
	default:
		state = AutopilotStatePaused
	}
	return AutopilotProjectState{
		ProjectID:       proj.ID,
		ProjectSID:      proj.SID,
		ProjectName:     proj.Name,
		Play:            playing,
		Autopilot:       proj.Autopilot,
		AutopilotPaused: proj.AutopilotPaused,
		Global:          globalOn,
		FleetPaused:     fleetPaused,
		DirectivePaused: directivePaused,
		State:           state,
		Counts:          h.projectAutopilotCounts(ctx, proj.ID, byStatus),
	}
}

// ProjectAutopilotState returns the effective autopilot state and issue counts for projectID.
func (h *Hub) ProjectAutopilotState(ctx context.Context, projectID string) (AutopilotProjectState, error) {
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return AutopilotProjectState{}, err
	}
	return h.buildProjectAutopilotState(ctx, proj, h.autopilotGlobal(ctx), h.fleetPaused(ctx), h.workIssueCounts(ctx)[proj.ID]), nil
}

// AutopilotState returns the fleet-wide autopilot state (global switch + all projects).
func (h *Hub) AutopilotState(ctx context.Context) AutopilotState {
	globalOn := h.autopilotGlobal(ctx)
	fleetPaused := h.fleetPaused(ctx)
	projects, _ := h.store.ListProjects(ctx)
	counts := h.workIssueCounts(ctx)
	out := AutopilotState{
		Global:      globalOn,
		FleetPaused: fleetPaused,
		State:       AutopilotStatePaused,
		Projects:    make([]AutopilotProjectState, 0, len(projects)),
	}
	anyPlaying := false
	anyFinished := false
	for _, proj := range projects {
		ps := h.buildProjectAutopilotState(ctx, proj, globalOn, fleetPaused, counts[proj.ID])
		out.Projects = append(out.Projects, ps)
		out.Counts.Dispatchable += ps.Counts.Dispatchable
		out.Counts.Running += ps.Counts.Running
		out.Counts.AwaitingDecision += ps.Counts.AwaitingDecision
		out.Counts.Review += ps.Counts.Review
		if ps.Play {
			anyPlaying = true
		}
		if ps.State == AutopilotStateFinished {
			anyFinished = true
		}
	}
	switch {
	case fleetPaused:
		out.State = AutopilotStatePaused
	case globalOn || anyPlaying:
		out.State = AutopilotStatePlaying
	case anyFinished:
		out.State = AutopilotStateFinished
	default:
		out.State = AutopilotStatePaused
	}
	return out
}

// broadcastAutopilotUpdate pushes the current AutopilotState to connected browsers,
// once per autopilotBroadcastDelay however many updates ask for it meanwhile.
func (h *Hub) broadcastAutopilotUpdate(context.Context) {
	if h == nil || h.store == nil {
		return
	}
	h.mu.RLock()
	hasClients := len(h.clients) > 0
	h.mu.RUnlock()
	if !hasClients {
		return
	}
	h.autopilot.mu.Lock()
	due := h.autopilot.broadcastDue
	h.autopilot.broadcastDue = true
	h.autopilot.mu.Unlock()
	if due {
		return
	}
	time.AfterFunc(autopilotBroadcastDelay, func() {
		h.autopilot.mu.Lock()
		h.autopilot.broadcastDue = false
		h.autopilot.mu.Unlock()
		if h.ctx.Err() != nil {
			return
		}
		h.broadcastFleetUpdate(protocol.FleetKindAutopilot, h.AutopilotState(h.ctx))
	})
}

// SetProjectAutopilot turns autopilot Play on or off for one project, recording an
// attributed audit + fleet event and waking the scheduler when turned on.
func (h *Hub) SetProjectAutopilot(ctx context.Context, projectID string, play bool) (AutopilotProjectState, error) {
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return AutopilotProjectState{}, err
	}
	proj.Autopilot = play
	proj.AutopilotPaused = !play
	if err := h.store.UpdateProject(ctx, proj); err != nil {
		return AutopilotProjectState{}, err
	}
	h.setProjectAutopilotFinished(proj.ID, false)

	causedBy := cause.From(ctx)
	auditAction := audit.AutopilotPause
	eventAction := "autopilot_pause"
	verb := "paused"
	if play {
		auditAction = audit.AutopilotPlay
		eventAction = "autopilot_play"
		verb = "started"
	}
	msg := fmt.Sprintf("%s %s autopilot for project %s (%s)", textutil.Capitalize(cause.DescribeActor(causedBy)), verb, proj.Name, proj.SID)
	meta := audit.Meta(map[string]any{
		"scope":        "project",
		"project_id":   proj.ID,
		"project_sid":  proj.SID,
		"project_name": proj.Name,
		"play":         play,
	})
	h.recordAudit(ctx, store.AuditEvent{
		Action:   auditAction,
		Message:  msg,
		MetaJSON: meta,
	})
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind:     store.EventKindAction,
		Action:   eventAction,
		Cause:    causedBy,
		Summary:  msg,
		MetaJSON: meta,
	})
	h.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	h.broadcastAutopilotUpdate(ctx)
	if play && !h.fleetPaused(ctx) {
		h.kickScheduler()
	}
	return h.buildProjectAutopilotState(ctx, proj, h.autopilotGlobal(ctx), h.fleetPaused(ctx), h.workIssueCounts(ctx)[proj.ID]), nil
}

// SetGlobalAutopilot turns the global autopilot switch (autopilot_global) on or off,
// recording an attributed audit + fleet event and waking the scheduler when turned on.
func (h *Hub) SetGlobalAutopilot(ctx context.Context, play bool) (AutopilotState, error) {
	if err := h.store.SetSettings(ctx, map[string]string{
		autopilotGlobalSetting: strconv.FormatBool(play),
	}); err != nil {
		return AutopilotState{}, err
	}
	if play {
		h.clearAllAutopilotFinished()
	}

	causedBy := cause.From(ctx)
	auditAction := audit.AutopilotPause
	eventAction := "autopilot_global_pause"
	verb := "paused"
	if play {
		auditAction = audit.AutopilotPlay
		eventAction = "autopilot_global_play"
		verb = "started"
	}
	msg := fmt.Sprintf("%s %s global autopilot", textutil.Capitalize(cause.DescribeActor(causedBy)), verb)
	meta := audit.Meta(map[string]any{
		"scope": "global",
		"play":  play,
	})
	h.recordAudit(ctx, store.AuditEvent{
		Action:   auditAction,
		Message:  msg,
		MetaJSON: meta,
	})
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind:     store.EventKindAction,
		Action:   eventAction,
		Cause:    causedBy,
		Summary:  msg,
		MetaJSON: meta,
	})
	state := h.AutopilotState(ctx)
	h.broadcastFleetUpdate(protocol.FleetKindAutopilot, state)
	if play && !h.fleetPaused(ctx) {
		h.kickScheduler()
	}
	return state, nil
}

// finishProjectAutopilot turns Play off automatically for proj when no dispatchable,
// running, or awaiting_decision issues remain, and records an audit + fleet event. It
// reports false, having recorded nothing, when Play could not be stored off.
func (h *Hub) finishProjectAutopilot(ctx context.Context, proj store.Project) bool {
	wctx := context.WithoutCancel(ctx)
	globalOn := h.autopilotGlobal(wctx)
	proj.Autopilot = false
	if globalOn {
		// Global autopilot is on, so explicitly pause this project so Play actually turns off for it.
		proj.AutopilotPaused = true
	}
	if err := h.store.UpdateProject(wctx, proj); err != nil {
		h.logger.Warn("auto-disable autopilot on idle failed", "project_id", proj.ID, "err", err)
		return false
	}
	h.setProjectAutopilotFinished(proj.ID, true)
	h.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	h.broadcastAutopilotUpdate(wctx)

	sysCtx := cause.With(
		audit.WithActor(wctx, "system", "autopilot"),
		store.Cause{Actor: store.ActorSystem, Source: "autopilot", Confidence: store.ConfidenceCertain},
	)
	msg := fmt.Sprintf("Autopilot finished for project %s (%s)", proj.Name, proj.SID)
	meta := audit.Meta(map[string]any{
		"project_id":   proj.ID,
		"project_sid":  proj.SID,
		"project_name": proj.Name,
	})
	h.recordAudit(sysCtx, store.AuditEvent{
		Action:   audit.AutopilotFinish,
		Message:  msg,
		MetaJSON: meta,
	})
	h.recordFleetEvent(sysCtx, store.FleetEvent{
		Kind:     store.EventKindNotice,
		Action:   "autopilot_finished",
		Summary:  msg,
		MetaJSON: meta,
	})
	return true
}

// resolveProject resolves a project reference by UUID, SID (p…), or case-insensitive name.
func (h *Hub) resolveProject(ctx context.Context, ref string) (store.Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Project{}, store.ErrNotFound
	}
	if id, err := h.store.ResolveID(ctx, ids.Project, ref); err == nil {
		return h.store.GetProject(ctx, id)
	}
	if p, err := h.store.GetProject(ctx, ref); err == nil {
		return p, nil
	}
	projects, err := h.store.ListProjects(ctx)
	if err != nil {
		return store.Project{}, err
	}
	for _, p := range projects {
		if strings.EqualFold(p.Name, ref) {
			return p, nil
		}
	}
	return store.Project{}, fmt.Errorf("%w: project %q", store.ErrNotFound, ref)
}

// Autopilot is the reusable handler for play/pause/status across global or per-project
// autopilot. Used by the MCP `autopilot` tool and ready to fold into control/manage_work.
func (h *Hub) Autopilot(ctx context.Context, in AutopilotInput) (any, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "play", "pause", "status":
	default:
		return nil, fmt.Errorf("invalid autopilot action %q (want play, pause, or status)", in.Action)
	}

	projRef := strings.TrimSpace(in.Project)
	if projRef == "" {
		switch action {
		case "status":
			return h.AutopilotState(ctx), nil
		case "play":
			return h.SetGlobalAutopilot(ctx, true)
		case "pause":
			return h.SetGlobalAutopilot(ctx, false)
		}
	}

	proj, err := h.resolveProject(ctx, projRef)
	if err != nil {
		return nil, err
	}
	switch action {
	case "status":
		return h.ProjectAutopilotState(ctx, proj.ID)
	case "play":
		return h.SetProjectAutopilot(ctx, proj.ID, true)
	case "pause":
		return h.SetProjectAutopilot(ctx, proj.ID, false)
	}
	return nil, nil
}

// --- FleetService & RemoteFleetClient & serverControlPlane ---

func (s *FleetService) Autopilot(ctx context.Context, in AutopilotInput) (any, error) {
	return s.hub.Autopilot(ctx, in)
}

func (b serverControlPlane) Autopilot(ctx context.Context, in AutopilotInput) (any, error) {
	return b.FleetService.Autopilot(audit.WithDefaultActor(ctx, audit.SourceMCP, audit.SourceMCP), in)
}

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

// --- REST handlers ---

func (s *Server) handleGetAutopilot(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.hub.AutopilotState(r.Context()))
}

func (s *Server) handleGetProjectAutopilot(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ProjectAutopilotState(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetProjectAutopilot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Play *bool `json:"play"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Play == nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "play is required"})
		return
	}
	res, err := s.hub.SetProjectAutopilot(r.Context(), r.PathValue("id"), *body.Play)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// registerAutopilotRoutes registers the autopilot routes: state, policy and per-project autopilot.
func (s *Server) registerAutopilotRoutes() {
	s.mux.Handle("GET /api/autopilot", s.requireBrowserAuth(s.handleGetAutopilot))
	s.mux.Handle("GET /api/autopilot/policy", s.requireBrowserAuth(s.handleGetAutopilotPolicy))
	s.mux.Handle("PUT /api/autopilot/policy", s.requireBrowserAuth(s.handlePutAutopilotPolicy))
	s.mux.Handle("GET /api/projects/{id}/autopilot", s.requireBrowserAuth(s.byRef(ids.Project, s.handleGetProjectAutopilot)))
	s.mux.Handle("POST /api/projects/{id}/autopilot", s.requireBrowserAuth(s.byRef(ids.Project, s.handleSetProjectAutopilot)))
}
