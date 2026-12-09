package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/branchtpl"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// workPart is the Hub state of the work core: checkouts, review serialization, shed
// cooldowns and the lease, verification and retention overrides.
type workPart struct {
	// shedCooldown keeps issue runs off a machine that just shed one (guardrails.go).
	shedCooldown shedCooldowns
	// reviewMu serializes review read-modify-writes (reviews.go).
	reviewMu  sync.Mutex
	checkouts checkoutState
	// checkoutSweeping is set while a checkout cleanup sweep runs (issue_checkouts.go).
	checkoutSweeping atomic.Bool
	// IssueLeaseTTL overrides the issue lease TTL (0 uses controller setting / 10m default).
	IssueLeaseTTL time.Duration
	// VerifyTimeout overrides the issue verification command timeout (0 uses controller setting / 20m default).
	VerifyTimeout time.Duration
	// CheckoutRetention overrides the failed/canceled issue checkout retention period
	// (0 uses checkout_retention_days setting / 7 days default).
	CheckoutRetention time.Duration
}

// init registers the issue tools of a chat's MCP server.
func (*workPart) init(h *Hub) { h.addChatTools(h.addWorkChatTools) }

// addWorkChatTools registers a chat's issue tools: an issue-bound chat's scoped tools,
// else (a managed chat that is not an Orchestrator) the issue bus and its resources,
// scoped to the chat's project when it has one.
func (h *Hub) addWorkChatTools(srv *mcp.Server, c chatMCPContext) {
	cs := c.cs
	if c.issueID != "" {
		h.addChatIssueTools(srv, cs)
		return
	}
	if cs.FleetTools {
		return
	}
	var allowedProjects []string
	if cs.ProjectID != "" && cs.ProjectID != store.DefaultProjectID {
		allowedProjects = []string{cs.ProjectID}
	}
	busOpts := IssueMCPOptions{
		DefaultActor:    cs.SID,
		AllowedProjects: allowedProjects,
		IncludeSignals:  true,
	}
	h.AddIssueBusTools(srv, busOpts)
	h.AddIssueBusResources(srv, busOpts)
}

func deriveRepoName(remoteURL string) string {
	trimmed := strings.TrimSpace(remoteURL)
	trimmed = strings.TrimRight(trimmed, "/\\")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	if i := strings.LastIndexAny(trimmed, "/:\\"); i >= 0 && i+1 < len(trimmed) {
		return trimmed[i+1:]
	}
	return trimmed
}

// normalizeAutonomy normalizes an autonomy policy from a request in place, and says
// which of its fields is invalid.
func normalizeAutonomy(a *store.AutonomyPolicy) error {
	a.ApprovalMode = strings.ToLower(strings.TrimSpace(a.ApprovalMode))
	if !store.ValidAutonomyApprovalMode(a.ApprovalMode) {
		return errors.New("invalid autonomy.approval_mode")
	}
	a.QuestionAutonomy = store.NormalizeQuestionAutonomy(a.QuestionAutonomy)
	if !store.ValidQuestionAutonomy(a.QuestionAutonomy) {
		return errors.New("invalid autonomy.question_autonomy")
	}
	return nil
}

// normalizeDeliveryMode is a request's delivery_mode, or why it is invalid.
func normalizeDeliveryMode(mode store.DeliveryMode) (store.DeliveryMode, error) {
	if !store.ValidDeliveryMode(mode) {
		return "", errors.New("invalid delivery_mode")
	}
	return mode, nil
}

func writeWorkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, store.ErrCycle), errors.Is(err, store.ErrDuplicate), errors.Is(err, store.ErrAmbiguousRef):
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, store.ErrInvalidWork), errors.Is(err, store.ErrProtectedDefault):
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func (s *Server) handleSessionDefaults(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := s.service.ResolveSessionDefaults(r.Context(), q.Get("worker_id"), q.Get("agent"), q.Get("model"))
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// --- Projects ---

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListProjects(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"projects": list})
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name           string                `json:"name"`
		Autonomy       store.AutonomyPolicy  `json:"autonomy"`
		Autopilot      bool                  `json:"autopilot"`
		DeliveryMode   store.DeliveryMode    `json:"delivery_mode"`
		MergeStyle     string                `json:"merge_style"`
		DispatchUnit   string                `json:"dispatch_unit"`
		EpicAffinity   *bool                 `json:"epic_affinity"`
		RoutingPolicy  *store.RoutingPolicy  `json:"routing_policy"`
		RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	body.MergeStyle = strings.TrimSpace(body.MergeStyle)
	var err error
	if body.DeliveryMode, err = normalizeDeliveryMode(body.DeliveryMode); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !store.ValidMergeStyle(body.MergeStyle) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid merge_style"})
		return
	}
	body.DispatchUnit = store.NormalizeDispatchUnit(body.DispatchUnit)
	if body.DispatchUnit != "" && !store.ValidDispatchUnit(body.DispatchUnit) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid dispatch_unit: must be initiative, epic, or issue"})
		return
	}
	if err := store.ValidateRoutingPolicy(body.RoutingPolicy); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid routing_policy: " + err.Error()})
		return
	}
	if err := store.ValidateRecoveryPolicy(body.RecoveryPolicy); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid recovery_policy: " + err.Error()})
		return
	}
	if err := normalizeAutonomy(&body.Autonomy); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	projectSID, err := s.store.NewSID(r.Context(), ids.Project)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	proj := store.Project{
		ID:             ids.UUID(),
		SID:            projectSID,
		Name:           name,
		IsDefault:      false,
		Autonomy:       body.Autonomy,
		Autopilot:      body.Autopilot,
		DeliveryMode:   body.DeliveryMode,
		MergeStyle:     body.MergeStyle,
		DispatchUnit:   body.DispatchUnit,
		EpicAffinity:   body.EpicAffinity,
		RoutingPolicy:  store.NormalizeRoutingPolicy(body.RoutingPolicy),
		RecoveryPolicy: store.NormalizeRecoveryPolicy(body.RecoveryPolicy),
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.store.CreateProject(r.Context(), proj); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	s.hub.broadcastAutopilotUpdate(r.Context())
	hubapi.WriteJSON(w, http.StatusCreated, proj)
}

// projectUpdateRequest is the PATCH /api/projects/{id} body: each field set is changed.
type projectUpdateRequest struct {
	Name         *string               `json:"name"`
	Autonomy     *store.AutonomyPolicy `json:"autonomy"`
	Autopilot    *bool                 `json:"autopilot"`
	DeliveryMode *store.DeliveryMode   `json:"delivery_mode"`
	MergeStyle   *string               `json:"merge_style"`
	// MaxConcurrent caps the project's work at once (0 = no cap; SYR-WZGZ6).
	MaxConcurrent *int `json:"max_concurrent"`
	// ContainerImage / Containerfile opt the project into hermetic_container ("" off;
	// SYR-4HJ5Q). Setting one clears the other.
	ContainerImage *string `json:"container_image"`
	Containerfile  *string `json:"containerfile"`
	// BranchTemplate names the branches Syre suggests ("" = the fleet default; SYR-3XZER).
	BranchTemplate *string `json:"branch_template"`
	// DispatchUnit overrides fleet dispatch_unit ("initiative" | "epic" | "issue" | "" to inherit; SYR-RMP1P).
	DispatchUnit *string `json:"dispatch_unit"`
	// EpicAffinity overrides fleet epic_affinity (SYR-RMP1P).
	EpicAffinity *bool `json:"epic_affinity"`
	// RoutingPolicy overrides fleet per-stage routing rules (SYR-7PHCM).
	RoutingPolicy *store.RoutingPolicy `json:"routing_policy"`
	// RecoveryPolicy overrides fleet per-category failure recovery ladders (SYR-8D5WZ).
	RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy"`
}

// projectUpdateEffect is what a project update changed that the hub acts on after
// storing it: the autopilot turned on or changed, the cap raised, the routing changed.
type projectUpdateEffect struct {
	autopilotTurnedOn bool
	autopilotChanged  bool
	capRaised         bool
	routingChanged    bool
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	proj, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var body projectUpdateRequest
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	eff, err := body.apply(&proj)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.store.UpdateProject(r.Context(), proj); err != nil {
		writeWorkError(w, err)
		return
	}
	if eff.autopilotChanged {
		s.hub.setProjectAutopilotFinished(proj.ID, false)
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	s.hub.broadcastAutopilotUpdate(r.Context())
	if (eff.autopilotTurnedOn || eff.capRaised || eff.routingChanged) && !s.hub.fleetPaused(r.Context()) {
		s.hub.kickScheduler()
	}
	hubapi.WriteJSON(w, http.StatusOK, proj)
}

// apply validates the update and applies it to proj, field by field in a fixed order;
// the error is the first invalid field's (a 400).
func (u projectUpdateRequest) apply(proj *store.Project) (projectUpdateEffect, error) {
	var eff projectUpdateEffect
	if err := u.applyBuild(proj); err != nil {
		return eff, err
	}
	if u.MaxConcurrent != nil {
		if *u.MaxConcurrent < 0 || *u.MaxConcurrent > 1000 {
			return eff, errors.New("max_concurrent must be 0 (no cap) to 1000")
		}
		eff.capRaised = *u.MaxConcurrent == 0 || (proj.MaxConcurrent > 0 && *u.MaxConcurrent > proj.MaxConcurrent)
		proj.MaxConcurrent = *u.MaxConcurrent
	}
	if u.Name != nil {
		proj.Name = strings.TrimSpace(*u.Name)
		if proj.Name == "" {
			return eff, errors.New("name cannot be empty")
		}
	}
	if u.Autonomy != nil {
		if err := normalizeAutonomy(u.Autonomy); err != nil {
			return eff, err
		}
		proj.Autonomy = *u.Autonomy
	}
	if u.Autopilot != nil {
		if *u.Autopilot && !proj.Autopilot {
			eff.autopilotTurnedOn = true
		}
		proj.Autopilot = *u.Autopilot
		proj.AutopilotPaused = !*u.Autopilot
		eff.autopilotChanged = true
	}
	if err := u.applyDelivery(proj); err != nil {
		return eff, err
	}
	changed, err := u.applyDispatch(proj)
	eff.routingChanged = changed
	return eff, err
}

// applyBuild applies the branch template and the container image or Containerfile
// (setting one clears the other).
func (u projectUpdateRequest) applyBuild(proj *store.Project) error {
	if u.BranchTemplate != nil {
		tpl := strings.TrimSpace(*u.BranchTemplate)
		if err := branchtpl.Validate(tpl); err != nil {
			return err
		}
		proj.BranchTemplate = tpl
	}
	if u.ContainerImage == nil && u.Containerfile == nil {
		return nil
	}
	image, file := proj.ContainerImage, proj.Containerfile
	if u.ContainerImage != nil {
		image = *u.ContainerImage
		if strings.TrimSpace(image) != "" && u.Containerfile == nil {
			file = ""
		}
	}
	if u.Containerfile != nil {
		file = *u.Containerfile
		if strings.TrimSpace(file) != "" && u.ContainerImage == nil {
			image = ""
		}
	}
	image, file, err := normalizeProjectContainer(image, file)
	if err != nil {
		return err
	}
	proj.ContainerImage, proj.Containerfile = image, file
	return nil
}

// applyDelivery applies the delivery mode and merge style.
func (u projectUpdateRequest) applyDelivery(proj *store.Project) error {
	if u.DeliveryMode != nil {
		mode, err := normalizeDeliveryMode(*u.DeliveryMode)
		if err != nil {
			return err
		}
		proj.DeliveryMode = mode
	}
	if u.MergeStyle != nil {
		style := strings.TrimSpace(*u.MergeStyle)
		if !store.ValidMergeStyle(style) {
			return errors.New("invalid merge_style")
		}
		proj.MergeStyle = style
	}
	return nil
}

// applyDispatch applies the dispatch unit, epic affinity, routing policy and recovery
// policy; true when the routing policy changed.
func (u projectUpdateRequest) applyDispatch(proj *store.Project) (bool, error) {
	if u.DispatchUnit != nil {
		unit := store.NormalizeDispatchUnit(*u.DispatchUnit)
		if unit != "" && !store.ValidDispatchUnit(unit) {
			return false, errors.New("invalid dispatch_unit: must be initiative, epic, or issue")
		}
		proj.DispatchUnit = unit
	}
	if u.EpicAffinity != nil {
		v := *u.EpicAffinity
		proj.EpicAffinity = &v
	}
	routingChanged := false
	if u.RoutingPolicy != nil {
		if err := store.ValidateRoutingPolicy(u.RoutingPolicy); err != nil {
			return false, fmt.Errorf("invalid routing_policy: %w", err)
		}
		proj.RoutingPolicy = store.NormalizeRoutingPolicy(u.RoutingPolicy)
		routingChanged = true
	}
	if u.RecoveryPolicy != nil {
		if err := store.ValidateRecoveryPolicy(u.RecoveryPolicy); err != nil {
			return routingChanged, fmt.Errorf("invalid recovery_policy: %w", err)
		}
		proj.RecoveryPolicy = store.NormalizeRecoveryPolicy(u.RecoveryPolicy)
	}
	return routingChanged, nil
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// The repos only this project had are deleted with it.
	repos, _ := s.store.ListRepos(r.Context(), id)
	if err := s.store.DeleteProject(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	evs := []events.Event{events.ProjectDeleted{ProjectID: id}}
	for _, repo := range repos {
		if _, err := s.store.GetRepo(r.Context(), repo.ID); errors.Is(err, store.ErrNotFound) {
			evs = append(evs, events.RepoDeleted{RepoID: repo.ID})
		}
	}
	s.hub.publish(r.Context(), evs...)
	s.hub.broadcastFleetUpdate(protocol.FleetKindProjectDeleted, id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// --- Project Repo Registry (/api/repos, /api/projects/{id}/repos) ---

// repoView is a repo as the web app reads it.
type repoView struct {
	store.Repo `json:",inline"`
	// CloneURL is a hosted repo's URL on the hub's address (its public URL, else the one
	// the request used).
	CloneURL string `json:"clone_url,omitempty"`
	// SSHURL is its SSH URL on the same host, when the hub serves SSH ([git] ssh_listen).
	SSHURL string `json:"ssh_url,omitempty"`
	// Mirror is a hosted repo's mirror on a machine (nil: none).
	Mirror    *githost.MirrorView `json:"mirror,omitempty"`
	Checkouts []MachineCheckout   `json:"checkouts,omitempty"`
}

// repoViews are list's repos with a hosted repo's clone URL, and, withCheckouts, the
// machines that have a checkout of each (SYR-WCH0N).
func (s *Server) repoViews(r *http.Request, list []store.Repo, withCheckouts bool) []repoView {
	ctx := r.Context()
	var byRepo map[string][]MachineCheckout
	byHosted := map[string][]MachineCheckout{}
	if withCheckouts {
		byRepo, _ = s.hub.checkoutsByRepo(ctx)
		if keys := s.hub.hostedKeys(ctx, list); len(keys) > 0 {
			for url, cos := range byRepo {
				if id, ok := keys[hostedPathKey(url)]; ok {
					byHosted[id] = append(byHosted[id], cos...)
				}
			}
		}
	}
	views := make([]repoView, 0, len(list))
	for _, repo := range list {
		v := repoView{Repo: repo, Checkouts: byRepo[gitutil.NormalizeRemoteURL(repo.RemoteURL)]}
		if repo.Hosted() {
			v.Checkouts = byHosted[repo.ID]
			base := s.hub.requestBase(r)
			if u, err := s.hub.hostedURL(ctx, repo.ID, base); err == nil {
				v.CloneURL = u
			}
			v.SSHURL = s.hub.hostedSSHURL(ctx, repo.ID, base)
			if gh := s.hub.mods.githost; gh != nil {
				if m, ok, err := gh.Mirror(ctx, repo.ID); err == nil && ok {
					v.Mirror = &m
				}
			}
		}
		views = append(views, v)
	}
	return views
}

func (s *Server) writeRepoList(w http.ResponseWriter, r *http.Request, list []store.Repo) {
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"repos": s.repoViews(r, list, true)})
}

func (s *Server) handleListRepos(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListRepos(r.Context(), "")
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.writeRepoList(w, r, list)
}

func (s *Server) handleListProjectRepos(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), projectID); err != nil {
		writeWorkError(w, err)
		return
	}
	list, err := s.store.ListProjectRepos(r.Context(), projectID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.writeRepoList(w, r, list)
}

// projectRepoRequest is the POST /api/projects/{id}/repos body.
type projectRepoRequest struct {
	RepoID        string             `json:"repo_id"`
	Name          string             `json:"name"`
	RemoteURL     string             `json:"remote_url"`
	DefaultBranch string             `json:"default_branch"`
	Pipeline      string             `json:"pipeline"`
	DeliveryMode  store.DeliveryMode `json:"delivery_mode"`
	MergeStyle    string             `json:"merge_style"`
	// Hosted: the hub hosts the new repo (no remote_url); ImportURL, optional, is a
	// repository (a remote URL the hub reaches) whose branches and tags
	// it starts with.
	Hosted    bool   `json:"hosted"`
	ImportURL string `json:"import_url"`
}

func (s *Server) handleCreateProjectRepo(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if _, err := s.store.GetProject(r.Context(), projectID); err != nil {
		writeWorkError(w, err)
		return
	}
	var body projectRepoRequest
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Hosted {
		s.createHostedRepo(w, r, projectID, hostedRepoRequest{
			Name: body.Name, DefaultBranch: body.DefaultBranch, Pipeline: body.Pipeline, DeliveryMode: body.DeliveryMode,
			MergeStyle: body.MergeStyle, ImportURL: body.ImportURL, RemoteURL: body.RemoteURL,
		})
		return
	}
	// Attach an existing registered repo by UUID or SID.
	if repoRef := strings.TrimSpace(body.RepoID); repoRef != "" {
		s.attachProjectRepo(w, r, projectID, repoRef)
		return
	}
	s.createRemoteRepo(w, r, projectID, body)
}

// attachProjectRepo links the registered repo repoRef names to the project (200 with
// the repo when it already is).
func (s *Server) attachProjectRepo(w http.ResponseWriter, r *http.Request, projectID, repoRef string) {
	repoID, err := s.store.ResolveID(r.Context(), ids.Repo, repoRef)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	existing, err := s.store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if existing.HasProject(projectID) {
		hubapi.WriteJSON(w, http.StatusOK, existing)
		return
	}
	s.linkProjectRepo(w, r, projectID, existing.ID)
}

// linkProjectRepo links a registered repo to the project, broadcasts it and answers
// 201 with it.
func (s *Server) linkProjectRepo(w http.ResponseWriter, r *http.Request, projectID, repoID string) {
	if err := s.store.LinkRepoToProject(r.Context(), projectID, repoID); err != nil {
		writeWorkError(w, err)
		return
	}
	updated, err := s.store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, updated)
	hubapi.WriteJSON(w, http.StatusCreated, updated)
}

// createRemoteRepo validates a remote repo request and registers the repo in the
// project, or links the repo already registered at that remote URL.
func (s *Server) createRemoteRepo(w http.ResponseWriter, r *http.Request, projectID string, body projectRepoRequest) {
	body.RemoteURL = strings.TrimSpace(body.RemoteURL)
	if body.RemoteURL == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "remote_url or repo_id is required"})
		return
	}
	body.MergeStyle = strings.TrimSpace(body.MergeStyle)
	var err error
	if body.DeliveryMode, err = normalizeDeliveryMode(body.DeliveryMode); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !store.ValidMergeStyle(body.MergeStyle) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid merge_style"})
		return
	}
	pipelineText, err := normalizeRepoPipeline(body.Pipeline)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// If a repo with the same normalized remote_url is already registered in the fleet,
	// link it to this project (or return 409 if already linked to this project).
	if existing, err := s.store.GetRepoByRemoteURL(r.Context(), body.RemoteURL); err == nil {
		if existing.HasProject(projectID) {
			writeWorkError(w, fmt.Errorf("%w: repo %q already registered in project", store.ErrDuplicate, body.RemoteURL))
			return
		}
		s.linkProjectRepo(w, r, projectID, existing.ID)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = deriveRepoName(body.RemoteURL)
	}
	repoSID, err := s.store.NewSID(r.Context(), ids.Repo)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	repo := store.Repo{
		ID:            ids.UUID(),
		SID:           repoSID,
		ProjectIDs:    []string{projectID},
		Name:          name,
		RemoteURL:     body.RemoteURL,
		DefaultBranch: strings.TrimSpace(body.DefaultBranch),
		Pipeline:      pipelineText,
		DeliveryMode:  body.DeliveryMode,
		MergeStyle:    body.MergeStyle,
		CreatedAt:     time.Now().UTC(),
	}
	if err := s.store.CreateRepo(r.Context(), repo); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
	hubapi.WriteJSON(w, http.StatusCreated, repo)
}

// normalizeRepoPipeline checks a repo's hub-stored pipeline with the parser the gate
// uses ("" clears it: the repo's own .syre/pipeline.toml applies).
func normalizeRepoPipeline(text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if _, err := spec.Parse([]byte(text)); err != nil {
		return "", fmt.Errorf("invalid pipeline: %w", err)
	}
	return text, nil
}

func (s *Server) handleUpdateProjectRepo(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	repoID, err := s.store.ResolveID(r.Context(), ids.Repo, r.PathValue("repoId"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	repo, err := s.store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if !repo.HasProject(projectID) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "repo not found in project"})
		return
	}
	var body struct {
		Name          *string             `json:"name"`
		RemoteURL     *string             `json:"remote_url"`
		DefaultBranch *string             `json:"default_branch"`
		Pipeline      *string             `json:"pipeline"`
		DeliveryMode  *store.DeliveryMode `json:"delivery_mode"`
		MergeStyle    *string             `json:"merge_style"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if body.Name != nil {
		repo.Name = strings.TrimSpace(*body.Name)
		if repo.Hosted() && !githost.ValidName(repo.Name) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "a hosted repo's name is one URL segment: letters, digits, '.', '_' and '-'"})
			return
		}
	}
	if body.RemoteURL != nil {
		if repo.Hosted() && strings.TrimSpace(*body.RemoteURL) != "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "a repo Syre hosts has no remote_url: machines get the hub's URL"})
			return
		}
		repo.RemoteURL = strings.TrimSpace(*body.RemoteURL)
	}
	branchChanged := false
	if body.DefaultBranch != nil {
		b := strings.TrimSpace(*body.DefaultBranch)
		if repo.Hosted() && !githost.ValidBranch(b) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid default_branch for a hosted repo"})
			return
		}
		branchChanged = b != repo.DefaultBranch
		repo.DefaultBranch = b
	}
	if body.Pipeline != nil {
		text, err := normalizeRepoPipeline(*body.Pipeline)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		repo.Pipeline = text
	}
	if body.DeliveryMode != nil {
		mode, err := normalizeDeliveryMode(*body.DeliveryMode)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if repo.Hosted() && !hostedDeliveryMode(mode) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": errHostedPRMode.Error()})
			return
		}
		repo.DeliveryMode = mode
	}
	if body.MergeStyle != nil {
		style := strings.TrimSpace(*body.MergeStyle)
		if !store.ValidMergeStyle(style) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid merge_style"})
			return
		}
		repo.MergeStyle = style
	}
	if repo.Hosted() && branchChanged && s.hub.mods.githost != nil {
		if err := s.hub.mods.githost.SetDefaultBranch(r.Context(), repo.ID, repo.DefaultBranch); err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "set the hosted repo's default branch: " + err.Error()})
			return
		}
	}
	if err := s.store.UpdateRepo(r.Context(), repo); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
	hubapi.WriteJSON(w, http.StatusOK, repo)
}

func (s *Server) handleDeleteProjectRepo(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	repoID, err := s.store.ResolveID(r.Context(), ids.Repo, r.PathValue("repoId"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	repo, err := s.store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if !repo.HasProject(projectID) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "repo not found in project"})
		return
	}
	deleted, err := s.store.UnlinkRepoFromProject(r.Context(), projectID, repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if deleted {
		s.hub.publish(r.Context(), events.RepoDeleted{RepoID: repoID})
		s.hub.broadcastFleetUpdate(protocol.FleetKindRepoDeleted, repoID)
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": repoID, "deleted": true})
		return
	}
	updated, err := s.store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, updated)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": repoID, "deleted": false, "repo": updated})
}

// --- Issues ---

func (s *Server) handleListIssues(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.IssueFilter{
		ProjectID: ids.Resolve(r.Context(), s.store, ids.Project, strings.TrimSpace(q.Get("project_id"))),
		ParentID:  ids.Resolve(r.Context(), s.store, ids.Issue, strings.TrimSpace(q.Get("parent_id"))),
		RootOnly:  q.Get("root") == "true" || q.Get("root") == "1",
		Status:    strings.TrimSpace(q.Get("status")),
		Kind:      store.IssueKind(strings.TrimSpace(q.Get("kind"))),
	}
	if limStr := strings.TrimSpace(q.Get("limit")); limStr != "" {
		if n, err := strconv.Atoi(limStr); err == nil && n > 0 {
			f.Limit = n
		}
	}
	list, err := s.store.ListIssues(r.Context(), f)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	edges, err := s.store.ListIssueEdgesByProject(r.Context(), f.ProjectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	rawDigests, err := s.store.ListLatestDigestJSON(r.Context())
	if err != nil {
		writeWorkError(w, err)
		return
	}
	allow := map[string]struct{}{}
	filtered := f.ProjectID != "" || f.ParentID != "" || f.RootOnly || f.Status != "" || f.Kind != "" || f.Limit > 0
	if filtered {
		for _, tk := range list {
			allow[tk.ID] = struct{}{}
		}
		kept := edges[:0:0]
		for _, e := range edges {
			if _, ok := allow[e.IssueID]; ok {
				kept = append(kept, e)
			}
		}
		edges = kept
	}
	digests := make([]store.IssueDigestLine, 0, len(rawDigests))
	for _, raw := range rawDigests {
		if filtered {
			if _, ok := allow[raw.IssueID]; !ok {
				continue
			}
		}
		digests = append(digests, digestLineFrom(raw.IssueID, raw.DigestJSON))
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"issues": list, "edges": edges, "digests": digests})
}

// digestLineFrom pulls the board's one-line summary out of a run digest.
func digestLineFrom(issueID, raw string) store.IssueDigestLine {
	line := store.IssueDigestLine{IssueID: issueID}
	var d protocol.RunDigest
	if err := json.Unmarshal([]byte(raw), &d, protocol.JSONOptions); err != nil {
		return line
	}
	line.Summary = strings.TrimSpace(d.Summary)
	if line.Summary == "" {
		line.Summary = string(d.Status)
	}
	line.Agent = d.Agent
	line.Machine = d.Machine
	line.Attempt = d.Attempt
	return line
}

func (s *Server) handleCreateIssue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID    string                 `json:"project_id"`
		ParentID     string                 `json:"parent_id"`
		Kind         store.IssueKind        `json:"kind"`
		Title        string                 `json:"title"`
		Slug         string                 `json:"slug"`
		ExternalID   string                 `json:"external_id"`
		Body         string                 `json:"body"`
		Acceptance   []store.AcceptanceItem `json:"acceptance"`
		Labels       []string               `json:"labels"`
		Priority     string                 `json:"priority"`
		Status       string                 `json:"status"`
		OrphanPolicy string                 `json:"orphan_policy"`
		Hints        store.IssueHints       `json:"hints"`
		SteeringNote string                 `json:"steering_note"`
		QueueRank    int                    `json:"queue_rank"`
		VerifyCmd    string                 `json:"verify_cmd"`
		Autonomy     store.AutonomyPolicy   `json:"autonomy"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := normalizeAutonomy(&body.Autonomy); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	projID := ids.Resolve(r.Context(), s.store, ids.Project, strings.TrimSpace(body.ProjectID))
	if projID == "" {
		projID = store.DefaultProjectID
	}
	parentID := ids.Resolve(r.Context(), s.store, ids.Issue, strings.TrimSpace(body.ParentID))
	tk, err := s.store.CreateIssue(r.Context(), store.Issue{
		ProjectID:    projID,
		ParentID:     parentID,
		Kind:         body.Kind,
		Title:        body.Title,
		Slug:         body.Slug,
		ExternalID:   body.ExternalID,
		Body:         body.Body,
		Acceptance:   body.Acceptance,
		Labels:       body.Labels,
		Priority:     body.Priority,
		Status:       body.Status,
		OrphanPolicy: body.OrphanPolicy,
		Hints:        body.Hints,
		SteeringNote: strings.TrimSpace(body.SteeringNote),
		QueueRank:    body.QueueRank,
		VerifyCmd:    strings.TrimSpace(body.VerifyCmd),
		Autonomy:     body.Autonomy,
	})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	s.hub.pulseIssueDecompositionCheck(r.Context(), tk)
	hubapi.WriteJSON(w, http.StatusCreated, tk)
}

func (s *Server) handleGetIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tk, err := s.store.GetIssue(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	edges, _ := s.store.ListIssueEdges(r.Context(), id)
	bindings, _ := s.store.ListIssueRepoBindings(r.Context(), id)
	refs, _ := s.store.ListExternalRefs(r.Context(), id)
	resp := map[string]any{
		"issue":         tk,
		"blocked_by":    edges,
		"repo_bindings": bindings,
		"external_refs": refs,
	}
	if store.IsContainerKind(tk.Kind) {
		if rollup, err := s.store.GetIssueRollup(r.Context(), id); err == nil {
			resp["rollup"] = rollup
		}
	}
	if raw, err := s.store.LatestDigestJSON(r.Context(), tk.ID); err == nil && strings.TrimSpace(raw) != "" {
		var d protocol.RunDigest
		if err := json.Unmarshal([]byte(raw), &d, protocol.JSONOptions); err == nil {
			resp["digest"] = d
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

func (h *Hub) broadcastMovedSubtree(ctx context.Context, root store.Issue) {
	all, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: root.ProjectID})
	if err != nil {
		return
	}
	byParent := make(map[string][]store.Issue)
	for _, tk := range all {
		if tk.ParentID != "" {
			byParent[tk.ParentID] = append(byParent[tk.ParentID], tk)
		}
	}
	queue := append([]store.Issue(nil), byParent[root.ID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		h.broadcastFleetUpdate(protocol.FleetKindIssue, cur)
		queue = append(queue, byParent[cur.ID]...)
	}
}

// issueUpdateRequest is the PATCH /api/issues/{id} body: each field set is changed.
type issueUpdateRequest struct {
	ProjectID    *string                 `json:"project_id"`
	ParentID     *string                 `json:"parent_id"`
	Kind         *store.IssueKind        `json:"kind"`
	Title        *string                 `json:"title"`
	Slug         *string                 `json:"slug"`
	ExternalID   *string                 `json:"external_id"`
	Body         *string                 `json:"body"`
	Acceptance   *[]store.AcceptanceItem `json:"acceptance"`
	Labels       *[]string               `json:"labels"`
	Priority     *string                 `json:"priority"`
	Status       *string                 `json:"status"`
	OrphanPolicy *string                 `json:"orphan_policy"`
	Hints        *store.IssueHints       `json:"hints"`
	SteeringNote *string                 `json:"steering_note"`
	QueueRank    *int                    `json:"queue_rank"`
	VerifyCmd    *string                 `json:"verify_cmd"`
	Autonomy     *store.AutonomyPolicy   `json:"autonomy"`
}

func (s *Server) handleUpdateIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body issueUpdateRequest
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	projectID, parentID, err := s.issueUpdateRefs(r.Context(), body)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if err := body.validate(); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var prevProjectID string
	updated, _, err := store.MutateIssue(r.Context(), s.store, id, func(tk *store.Issue) (bool, error) {
		prevProjectID = tk.ProjectID
		body.applyTo(tk, projectID, parentID)
		return true, nil
	})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if updated.ProjectID != prevProjectID {
		s.hub.broadcastMovedSubtree(r.Context(), updated)
	}
	if body.Status != nil {
		if updated, err = s.hub.setIssueStatus(r.Context(), updated.ID, *body.Status, false); err != nil {
			writeWorkError(w, err)
			return
		}
	}
	s.hub.pulseIssueDecompositionCheck(r.Context(), updated)
	if updated.Status == store.IssueStatusReady {
		s.hub.kickScheduler()
	}
	hubapi.WriteJSON(w, http.StatusOK, updated)
}

// issueUpdateRefs resolves the project (the default project for an empty ref) and
// parent the update moves the issue to, when it sets them.
func (s *Server) issueUpdateRefs(ctx context.Context, u issueUpdateRequest) (projectID, parentID string, err error) {
	if u.ProjectID != nil {
		projectID = store.DefaultProjectID
		if ref := strings.TrimSpace(*u.ProjectID); ref != "" {
			proj, perr := s.hub.resolveProject(ctx, ref)
			if perr != nil {
				return "", "", perr
			}
			projectID = proj.ID
		}
	}
	if u.ParentID != nil {
		parentID = ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(*u.ParentID))
	}
	return projectID, parentID, nil
}

// validate checks the update's status, slug and autonomy (normalizing the autonomy);
// the error is a 400.
func (u issueUpdateRequest) validate() error {
	if u.Status != nil && !store.ValidIssueStatus(strings.ToLower(strings.TrimSpace(*u.Status))) {
		return fmt.Errorf("unknown status %q", *u.Status)
	}
	if u.Slug != nil && strings.TrimSpace(*u.Slug) == "" {
		return errors.New("slug is required and cannot be empty")
	}
	if u.Autonomy != nil {
		if err := normalizeAutonomy(u.Autonomy); err != nil {
			return err
		}
	}
	return nil
}

// applyTo sets the issue's fields the update sets (the status is set afterwards,
// through setIssueStatus).
func (u issueUpdateRequest) applyTo(tk *store.Issue, projectID, parentID string) {
	if u.ProjectID != nil {
		tk.ProjectID = projectID
	}
	if u.ParentID != nil {
		tk.ParentID = parentID
	}
	if u.Kind != nil {
		tk.Kind = *u.Kind
	}
	if u.Title != nil {
		tk.Title = *u.Title
	}
	if u.Slug != nil {
		tk.Slug = *u.Slug
	}
	if u.ExternalID != nil {
		tk.ExternalID = strings.TrimSpace(*u.ExternalID)
	}
	if u.Body != nil {
		tk.Body = *u.Body
	}
	if u.Acceptance != nil {
		tk.Acceptance = *u.Acceptance
	}
	if u.Labels != nil {
		tk.Labels = *u.Labels
	}
	if u.Priority != nil {
		tk.Priority = *u.Priority
	}
	if u.OrphanPolicy != nil {
		tk.OrphanPolicy = *u.OrphanPolicy
	}
	if u.Hints != nil {
		tk.Hints = *u.Hints
	}
	if u.SteeringNote != nil {
		tk.SteeringNote = strings.TrimSpace(*u.SteeringNote)
	}
	if u.QueueRank != nil {
		tk.QueueRank = *u.QueueRank
	}
	if u.VerifyCmd != nil {
		tk.VerifyCmd = strings.TrimSpace(*u.VerifyCmd)
	}
	if u.Autonomy != nil {
		tk.Autonomy = *u.Autonomy
	}
}

// handleDeleteIssue serves DELETE /api/issues/{id}. A deleted issue's run ends with it:
// its task is canceled, its chats close, and its runs' checkouts are cleaned.
func (s *Server) handleDeleteIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	tk, err := s.store.GetIssue(ctx, id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	// Read before the delete, which unlinks the issue's tasks.
	tasks, err := s.store.ListTasksByIssue(ctx, id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var runTaskID string
	if tk.Lease != nil && tk.Lease.HolderType == store.LeaseHolderFleet {
		runTaskID = tk.Lease.TaskID
	}
	s.hub.stopIssueRun(ctx, id, runTaskID, 0, cause.From(ctx), "issue deleted")
	if err := s.store.DeleteIssue(ctx, id); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.goBackground(func(ctx context.Context) {
		now := time.Now().UTC()
		for _, t := range tasks {
			if len(t.Checkouts) > 0 && t.CheckoutsCleanedAt == nil {
				s.hub.cleanupTaskCheckouts(ctx, t, now)
			}
		}
	})
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssueDeleted, id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleGetIssueRollup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rollup, err := s.store.GetIssueRollup(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, rollup)
}

func (s *Server) handleGetIssuePacket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	workerID := ids.Resolve(r.Context(), s.store, ids.Machine, strings.TrimSpace(r.URL.Query().Get("worker_id")))
	pkt, err := s.hub.CompileDispatchPacket(r.Context(), id, PacketOptions{WorkerID: workerID})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	text := pkt.Text()
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
		"packet": pkt,
		"text":   text,
		"tokens": protocol.EstimateTokens(text),
	})
}

func (s *Server) handleListIssueAttempts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	rows, err := s.store.ListAttempts(r.Context(), id, "")
	if err != nil {
		writeWorkError(w, err)
		return
	}
	for i := range rows {
		if rows[i].WorkerID == "" {
			continue
		}
		if wkr, werr := s.store.GetWorker(r.Context(), rows[i].WorkerID); werr == nil && wkr.Name != "" {
			rows[i].Machine = wkr.Name
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"attempts": rows})
}

func (s *Server) handleListIssueComments(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	comments, err := s.store.ListIssueComments(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"comments": comments})
}

func (s *Server) handleCreateIssueComment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Body string `json:"body"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	author := strings.TrimSpace(audit.ActorFrom(r.Context()).User)
	if author == "" || author == "system" {
		author = "operator"
	}
	created, err := s.store.CreateIssueComment(r.Context(), store.IssueComment{
		IssueID: id,
		Author:  author,
		Body:    body.Body,
	})
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.questions.IssueCommented(r.Context(), created.IssueID)
	hubapi.WriteJSON(w, http.StatusCreated, created)
}

func (s *Server) handleRequeueIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Note string `json:"note"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if !hubapi.DecodeJSON(w, r, &body) {
			return
		}
	}
	updated, err := s.hub.RequeueIssue(r.Context(), id, body.Note)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, updated)
}

func (s *Server) handleCancelIssue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Note   string `json:"note"`
		GraceS int    `json:"grace_s"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if !hubapi.DecodeJSON(w, r, &body) {
			return
		}
	}
	updated, err := s.hub.CancelIssueWithGrace(r.Context(), id, body.Note, body.GraceS)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, updated)
}

// --- Issue Edges ---

func (s *Server) handleListIssueEdges(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	edges, err := s.store.ListIssueEdges(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"edges": edges})
}

func (s *Server) handleAddIssueEdge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		BlockedByID string `json:"blocked_by_id"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	blockerID := ids.Resolve(r.Context(), s.store, ids.Issue, strings.TrimSpace(body.BlockedByID))
	if err := s.store.AddIssueEdge(r.Context(), id, blockerID); err != nil {
		writeWorkError(w, err)
		return
	}
	edge := store.IssueEdge{IssueID: id, BlockedByID: blockerID, CreatedAt: time.Now().UTC()}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssueEdge, edge)
	s.hub.broadcastAutopilotUpdate(r.Context())
	hubapi.WriteJSON(w, http.StatusCreated, edge)
}

func (s *Server) handleRemoveIssueEdge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	blockerID := ids.Resolve(r.Context(), s.store, ids.Issue, strings.TrimSpace(r.PathValue("blockerId")))
	if err := s.store.RemoveIssueEdge(r.Context(), id, blockerID); err != nil {
		writeWorkError(w, err)
		return
	}
	edge := store.IssueEdge{IssueID: id, BlockedByID: blockerID}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssueEdgeDeleted, edge)
	s.hub.broadcastAutopilotUpdate(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "issue_id": id, "blocked_by_id": blockerID})
}

// --- Issue Repo Bindings ---

func (s *Server) handleListIssueRepoBindings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	bindings, err := s.store.ListIssueRepoBindings(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"repo_bindings": bindings})
}

func (s *Server) handlePutIssueRepoBinding(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	repoID, err := s.store.ResolveID(r.Context(), ids.Repo, r.PathValue("repoId"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	var body struct {
		BaseBranch   string `json:"base_branch"`
		TargetBranch string `json:"target_branch"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	b := store.IssueRepoBinding{
		IssueID:      id,
		RepoID:       repoID,
		BaseBranch:   strings.TrimSpace(body.BaseBranch),
		TargetBranch: strings.TrimSpace(body.TargetBranch),
	}
	if err := s.store.PutIssueRepoBinding(r.Context(), b); err != nil {
		writeWorkError(w, err)
		return
	}
	if tk, gErr := s.store.GetIssue(r.Context(), id); gErr == nil {
		s.hub.pulseIssueDecompositionCheck(r.Context(), tk)
	}
	s.hub.broadcastAutopilotUpdate(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, b)
}

func (s *Server) handleRemoveIssueRepoBinding(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	repoID, err := s.store.ResolveID(r.Context(), ids.Repo, r.PathValue("repoId"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	if err := s.store.RemoveIssueRepoBinding(r.Context(), id, repoID); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastAutopilotUpdate(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "issue_id": id, "repo_id": repoID})
}

// --- External Refs ---

func (s *Server) handleListExternalRefs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetIssue(r.Context(), id); err != nil {
		writeWorkError(w, err)
		return
	}
	refs, err := s.store.ListExternalRefs(r.Context(), id)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"external_refs": refs})
}

func (s *Server) handlePutExternalRef(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Tracker    string `json:"tracker"`
		ExternalID string `json:"external_id"`
		URL        string `json:"url"`
		Version    string `json:"version"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	ref := store.ExternalRef{
		IssueID:    id,
		Tracker:    strings.TrimSpace(body.Tracker),
		ExternalID: strings.TrimSpace(body.ExternalID),
		URL:        strings.TrimSpace(body.URL),
		Version:    strings.TrimSpace(body.Version),
	}
	if err := s.store.PutExternalRef(r.Context(), ref); err != nil {
		writeWorkError(w, err)
		return
	}
	s.broadcastIssueByID(r.Context(), id)
	hubapi.WriteJSON(w, http.StatusOK, ref)
}

func (s *Server) handleRemoveExternalRef(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	tracker := strings.TrimSpace(q.Get("tracker"))
	externalID := strings.TrimSpace(q.Get("external_id"))
	if tracker == "" || externalID == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "tracker and external_id query params are required"})
		return
	}
	if err := s.store.RemoveExternalRef(r.Context(), id, tracker, externalID); err != nil {
		writeWorkError(w, err)
		return
	}
	s.broadcastIssueByID(r.Context(), id)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// broadcastIssueByID sends the issue as stored now: its display ID follows its refs
// (SYR-0Q9FS), so open boards show a new or removed ref at once.
func (s *Server) broadcastIssueByID(ctx context.Context, id string) {
	if tk, err := s.store.GetIssue(ctx, id); err == nil {
		s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	}
}

// --- Cached Machine Facts & Orchestrator Memory API ---

func (s *Server) handleGetWorkerFacts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wk, err := s.store.GetWorker(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
		"worker_id":  wk.ID,
		"name":       wk.Name,
		"facts":      protocol.DecodeMachineFacts(wk.FactsJSON),
		"updated_at": wk.FactsUpdatedAt,
	})
}

func (s *Server) handleListMemory(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	limit := 50
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, 500)
	}
	entries, err := s.store.ListMemory(r.Context(), scope, limit)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleUpsertMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope   string `json:"scope"`
		Key     string `json:"key"`
		Summary string `json:"summary"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	body.Key = strings.TrimSpace(body.Key)
	body.Summary = strings.TrimSpace(body.Summary)
	if body.Key == "" || body.Summary == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key and summary are required"})
		return
	}
	if strings.TrimSpace(body.Scope) == "" {
		body.Scope = "fleet"
	}
	entry := store.MemoryEntry{
		Scope:     strings.TrimSpace(body.Scope),
		Key:       body.Key,
		Summary:   body.Summary,
		UpdatedAt: time.Now().UTC(),
	}
	if err := s.store.UpsertMemory(r.Context(), entry); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, entry)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if scope == "" {
		scope = "fleet"
	}
	if key == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key is required"})
		return
	}
	if err := s.store.DeleteMemory(r.Context(), scope, key); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "memory entry not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleFleetFanOut(w http.ResponseWriter, r *http.Request) {
	var req FanOutRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.service.FanOutFleet(r.Context(), req)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpsertQuotas(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Quotas []store.SubscriptionQuota `json:"quotas"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	for _, q := range body.Quotas {
		if strings.TrimSpace(q.Provider) == "" {
			continue
		}
		if err := s.store.UpsertSubscriptionQuota(r.Context(), q); err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	sum, err := s.store.GetUsageSummary(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastJSON(protocol.MsgUsageUpdate, sum)
	hubapi.WriteJSON(w, http.StatusOK, sum)
}

// registerProjectRoutes registers the project, repo, orchestrator memory, quota, session default, work profile and checkout routes.
func (s *Server) registerProjectRoutes() {
	s.mux.Handle("GET /api/work-profiles", s.requireBrowserAuth(s.handleWorkProfiles))
	s.mux.Handle("POST /api/fleet/fanout", s.requireBrowserAuth(s.handleFleetFanOut))
	s.mux.Handle("GET /api/workers/{id}/facts", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerFacts)))
	s.mux.Handle("GET /api/orchestrator/memory", s.requireBrowserAuth(s.handleListMemory))
	s.mux.Handle("POST /api/orchestrator/memory", s.requireBrowserAuth(s.handleUpsertMemory))
	s.mux.Handle("DELETE /api/orchestrator/memory", s.requireBrowserAuth(s.handleDeleteMemory))
	s.mux.Handle("POST /api/usage/quotas", s.requireBrowserAuth(s.handleUpsertQuotas))
	s.mux.Handle("GET /api/projects", s.requireBrowserAuth(s.handleListProjects))
	s.mux.Handle("POST /api/projects", s.requireBrowserAuth(s.handleCreateProject))
	s.mux.Handle("PATCH /api/projects/{id}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleUpdateProject)))
	s.mux.Handle("DELETE /api/projects/{id}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleDeleteProject)))
	s.mux.Handle("GET /api/projects/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Project, s.handleListProjectRepos)))
	s.mux.Handle("GET /api/repos", s.requireBrowserAuth(s.handleListRepos))
	s.mux.Handle("GET /api/checkouts", s.requireBrowserAuth(http.HandlerFunc(s.handleListCheckouts)))
	s.mux.Handle("POST /api/projects/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Project, s.handleCreateProjectRepo)))
	s.mux.Handle("PATCH /api/projects/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleUpdateProjectRepo)))
	s.mux.Handle("DELETE /api/projects/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleDeleteProjectRepo)))
	s.mux.Handle("GET /api/sessions/defaults", s.requireBrowserAuth(s.handleSessionDefaults))
}

// registerIssueRoutes registers the issue routes: CRUD, rollup, packet, comments, attempts, edges, repo bindings, external refs, requeue and cancel.
func (s *Server) registerIssueRoutes() {
	s.mux.Handle("GET /api/issues", s.requireBrowserAuth(s.handleListIssues))
	s.mux.Handle("POST /api/issues", s.requireBrowserAuth(s.handleCreateIssue))
	s.mux.Handle("GET /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssue)))
	s.mux.Handle("PATCH /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleUpdateIssue)))
	s.mux.Handle("DELETE /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleDeleteIssue)))
	s.mux.Handle("GET /api/issues/{id}/rollup", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssueRollup)))
	s.mux.Handle("GET /api/issues/{id}/packet", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssuePacket)))
	s.mux.Handle("GET /api/issues/{id}/comments", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueComments)))
	s.mux.Handle("GET /api/issues/{id}/attempts", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueAttempts)))
	s.mux.Handle("POST /api/issues/{id}/comments", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleCreateIssueComment)))
	s.mux.Handle("GET /api/issues/{id}/edges", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueEdges)))
	s.mux.Handle("POST /api/issues/{id}/edges", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleAddIssueEdge)))
	s.mux.Handle("DELETE /api/issues/{id}/edges/{blockerId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveIssueEdge)))
	s.mux.Handle("GET /api/issues/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueRepoBindings)))
	s.mux.Handle("PUT /api/issues/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handlePutIssueRepoBinding)))
	s.mux.Handle("DELETE /api/issues/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveIssueRepoBinding)))
	s.mux.Handle("GET /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListExternalRefs)))
	s.mux.Handle("POST /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handlePutExternalRef)))
	s.mux.Handle("DELETE /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveExternalRef)))
	s.mux.Handle("POST /api/issues/{id}/requeue", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRequeueIssue)))
	s.mux.Handle("POST /api/issues/{id}/cancel", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleCancelIssue)))
}

// workItemAcceptance is a manage_work item's non-blank acceptance lines as acceptance items.
func workItemAcceptance(item fleetapi.WorkItemInput) []store.AcceptanceItem {
	var acc []store.AcceptanceItem
	for _, line := range item.Acceptance {
		if line = strings.TrimSpace(line); line != "" {
			acc = append(acc, store.AcceptanceItem{Text: line})
		}
	}
	return acc
}

// create is manage_work create: it files one issue with its blockers and repo
// bindings and remembers it so later items in the batch can name it.
func (b *workBatch) create(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	s := b.svc
	projID, err := b.resolveProjID(ctx, item.Project)
	if err != nil {
		return nil, err
	}
	parentID := ""
	if strings.TrimSpace(item.Parent) != "" {
		parentID = b.resolveBlocker(ctx, item.Parent)
	}
	acc := workItemAcceptance(item)
	var hints store.IssueHints
	applyWorkItemHints(&hints, item)
	blockers, err := b.resolveBlockers(ctx, item.BlockedBy)
	if err != nil {
		return nil, err
	}
	repoIDs, err := s.resolveReposInProject(ctx, projID, item.Repos)
	if err != nil {
		return nil, err
	}
	tk, err := s.store.CreateIssue(ctx, store.Issue{
		ProjectID:  projID,
		ParentID:   parentID,
		Kind:       store.IssueKind(item.Kind),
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
		return nil, err
	}
	b.byRef[tk.SID] = tk.ID
	b.byRef[tk.Title] = tk.ID
	if err := s.linkIssue(ctx, tk.ID, blockers, repoIDs); err != nil {
		return nil, err
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	s.hub.pulseIssueDecompositionCheck(ctx, tk)
	if tk.Status == store.IssueStatusReady {
		s.hub.kickScheduler()
	}
	return map[string]any{"id": tk.ID, "sid": tk.SID, "title": tk.Title, "status": tk.Status}, nil
}

// update is manage_work update: it applies an item's non-empty fields to an
// existing issue, adds its blockers and repo bindings, then applies its status.
func (b *workBatch) update(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	s := b.svc
	id := ids.Resolve(ctx, s.store, ids.Issue, strings.TrimSpace(item.ID))
	if id == "" {
		return nil, errors.New("id is required for update")
	}
	cur, err := s.store.GetIssue(ctx, id)
	if err != nil {
		return nil, err
	}
	projID := cur.ProjectID
	if projRef := strings.TrimSpace(item.Project); projRef != "" {
		if projID, err = b.resolveProjID(ctx, projRef); err != nil {
			return nil, err
		}
	}
	parentID := ""
	if strings.TrimSpace(item.Parent) != "" {
		parentID = b.resolveBlocker(ctx, item.Parent)
	}
	blockers, err := b.resolveBlockers(ctx, item.BlockedBy)
	if err != nil {
		return nil, err
	}
	repoIDs, err := s.resolveReposInProject(ctx, projID, item.Repos)
	if err != nil {
		return nil, err
	}
	acc := workItemAcceptance(item)
	if item.Status != "" && !store.ValidIssueStatus(strings.ToLower(strings.TrimSpace(item.Status))) {
		return nil, fmt.Errorf("%w: unknown status %q", store.ErrInvalidWork, item.Status)
	}
	var prevProjectID string
	updated, _, err := store.MutateIssue(ctx, s.store, id, func(tk *store.Issue) (bool, error) {
		prevProjectID = tk.ProjectID
		if strings.TrimSpace(item.Project) != "" {
			tk.ProjectID = projID
		}
		if strings.TrimSpace(item.Parent) != "" {
			tk.ParentID = parentID
		}
		applyWorkItemFields(tk, item, acc)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.linkIssue(ctx, updated.ID, blockers, repoIDs); err != nil {
		return nil, err
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	if updated.ProjectID != prevProjectID {
		s.hub.broadcastMovedSubtree(ctx, updated)
	}
	if item.Status != "" {
		if updated, err = s.hub.setIssueStatus(ctx, updated.ID, item.Status, false); err != nil {
			return nil, err
		}
	}
	s.hub.pulseIssueDecompositionCheck(ctx, updated)
	if updated.Status == store.IssueStatusReady {
		s.hub.kickScheduler()
	}
	return map[string]any{"id": updated.ID, "sid": updated.SID, "title": updated.Title, "status": updated.Status}, nil
}

// applyWorkItemFields copies a manage_work update item's non-empty content fields
// (kind, title, body, priority, verify command, hints, labels, acceptance) onto tk.
func applyWorkItemFields(tk *store.Issue, item fleetapi.WorkItemInput, acc []store.AcceptanceItem) {
	if item.Kind != "" {
		tk.Kind = store.IssueKind(item.Kind)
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
}

// cancel is manage_work cancel: it cancels the issue the ref names, or else the task.
func (b *workBatch) cancel(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	s := b.svc
	ref := strings.TrimSpace(item.ID)
	if ref == "" {
		return nil, errors.New("id is required for cancel")
	}
	tkID := ids.Resolve(ctx, s.store, ids.Issue, ref)
	switch _, err := s.store.GetIssue(ctx, tkID); {
	case err == nil:
		updated, err := s.hub.CancelIssue(ctx, tkID, item.Note)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": updated.ID, "sid": updated.SID, "status": updated.Status}, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	// Not an issue: the ref names a task.
	return s.CancelTask(ctx, ref)
}

// createProject is manage_work create_project: it creates a project named by the
// item's title, or else its project field.
func (b *workBatch) createProject(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	s := b.svc
	name := strings.TrimSpace(item.Title)
	if name == "" {
		name = strings.TrimSpace(item.Project)
	}
	if name == "" {
		return nil, errors.New("title (project name) is required for create_project")
	}
	deliveryMode := item.DeliveryMode
	if !store.ValidDeliveryMode(deliveryMode) {
		return nil, fmt.Errorf("invalid delivery_mode %q", deliveryMode)
	}
	sid, err := s.store.NewSID(ctx, ids.Project)
	if err != nil {
		return nil, err
	}
	proj := store.Project{
		ID:           ids.UUID(),
		SID:          sid,
		Name:         name,
		DeliveryMode: deliveryMode,
		CreatedAt:    time.Now().UTC(),
	}
	if err := s.store.CreateProject(ctx, proj); err != nil {
		return nil, err
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	s.hub.broadcastAutopilotUpdate(ctx)
	return proj, nil
}

// addRepo is manage_work add_repo: it links the repo with the item's remote URL to
// the project, creating the repo when none has that URL yet.
func (b *workBatch) addRepo(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	s := b.svc
	projID, err := b.resolveProjID(ctx, item.Project)
	if err != nil {
		return nil, err
	}
	remoteURL := strings.TrimSpace(item.RemoteURL)
	if remoteURL == "" {
		return nil, errors.New("remote_url is required for add_repo")
	}
	// If a repo with the same normalized remote_url already exists, link it to
	// projID instead of failing or duplicating.
	if existing, err := s.store.GetRepoByRemoteURL(ctx, remoteURL); err == nil {
		if err := s.store.LinkRepoToProject(ctx, projID, existing.ID); err != nil {
			return nil, err
		}
		updated, err := s.store.GetRepo(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, updated)
		return updated, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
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
		return nil, err
	}
	repo := store.Repo{
		ID:            ids.UUID(),
		SID:           sid,
		ProjectIDs:    []string{projID},
		Name:          name,
		RemoteURL:     remoteURL,
		DefaultBranch: strings.TrimSpace(item.DefaultBranch),
		DeliveryMode:  item.DeliveryMode,
		CreatedAt:     time.Now().UTC(),
	}
	if err := s.store.CreateRepo(ctx, repo); err != nil {
		return nil, err
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
	return repo, nil
}
