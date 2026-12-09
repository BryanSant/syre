package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const workspaceRootsSetting = "workspace_roots"

// DiscoveredWorkspaceRoot aggregates an inferred home-relative workspace root across online workers.
type DiscoveredWorkspaceRoot struct {
	Path       string   `json:"path"`
	Repos      int      `json:"repos"`
	WorkerIDs  []string `json:"worker_ids"`
	Configured bool     `json:"configured,omitzero"`
}

// DiscoveredRepoProposal is a proposed 1:1 Project/Repo for an unregistered, non-ignored checkout.
type DiscoveredRepoProposal struct {
	Key           string   `json:"key"`
	SuggestedName string   `json:"suggested_name"`
	Summary       string   `json:"summary,omitempty"`
	RemoteURL     string   `json:"remote_url"`
	DefaultBranch string   `json:"default_branch,omitempty"`
	Paths         []string `json:"paths"`
	WorkerIDs     []string `json:"worker_ids"`
}

// ProjectDiscoveryResponse is served by GET /api/projects/discovery.
type ProjectDiscoveryResponse struct {
	WorkspaceRoots        []DiscoveredWorkspaceRoot `json:"workspace_roots"`
	SavedWorkspaceRoots   []string                  `json:"saved_workspace_roots"`
	Proposals             []DiscoveredRepoProposal  `json:"proposals"`
	Ignored               []store.IgnoredRepo       `json:"ignored"`
	OnboardingRecommended bool                      `json:"onboarding_recommended"`
}

func (s *Server) registerDiscoveryRoutes() {
	s.mux.Handle("GET /api/projects/discovery", s.requireBrowserAuth(s.handleGetProjectDiscovery))
	s.mux.Handle("POST /api/projects/discovery/apply", s.requireBrowserAuth(s.handleApplyProjectDiscovery))
	s.mux.Handle("POST /api/projects/discovery/ignore", s.requireBrowserAuth(s.handleIgnoreDiscoveredRepo))
	s.mux.Handle("DELETE /api/projects/discovery/ignore", s.requireBrowserAuth(s.handleUnignoreDiscoveredRepo))
	s.mux.Handle("POST /api/projects/discovery/classify", s.requireBrowserAuth(s.handleClassifyProjectDiscovery))
	s.mux.Handle("POST /api/projects/discovery/disambiguate", s.requireBrowserAuth(s.handleDisambiguateSharedRepo))
}

func parseSavedWorkspaceRoots(settings map[string]string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		k := strings.ToLower(p)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, p)
	}
	if raw := strings.TrimSpace(settings[workspaceRootsSetting]); raw != "" {
		var list []string
		if json.Unmarshal([]byte(raw), &list) == nil {
			for _, r := range list {
				add(r)
			}
		}
	}
	if f := strings.TrimSpace(settings[workspaceFolderSetting]); f != "" {
		add(f)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func (s *Server) handleGetProjectDiscovery(w http.ResponseWriter, r *http.Request) {
	resp, err := s.collectProjectDiscovery(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) collectProjectDiscovery(ctx context.Context) (ProjectDiscoveryResponse, error) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return ProjectDiscoveryResponse{}, err
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return ProjectDiscoveryResponse{}, err
	}
	repos, err := s.store.ListRepos(ctx, "")
	if err != nil {
		return ProjectDiscoveryResponse{}, err
	}
	ignored, err := s.store.ListIgnoredRepos(ctx)
	if err != nil {
		return ProjectDiscoveryResponse{}, err
	}
	settings, _ := s.store.GetAllSettings(ctx)
	savedRoots := parseSavedWorkspaceRoots(settings)
	// A clone of a hosted repo has the hub's URL (on whatever address) as its remote.
	scan := newDiscoveryScan(savedRoots, repos, s.hub.hostedKeys(ctx, repos), ignored)

	// Aggregate workspace roots and unregistered checkouts across online workers.
	for _, worker := range workers {
		if worker.Status != store.WorkerOnline {
			continue
		}
		var facts protocol.MachineFacts
		if worker.FactsJSON != "" {
			_ = json.Unmarshal([]byte(worker.FactsJSON), &facts, protocol.JSONOptions)
		}
		scan.addRoots(worker.ID, facts)
		for _, co := range s.hub.workerCheckouts(ctx, worker.ID) {
			scan.addCheckout(worker.ID, co)
		}
	}
	proposals := scan.proposals()

	nonDefaultProjects := 0
	for _, p := range projects {
		if !p.IsDefault && p.ID != store.DefaultProjectID {
			nonDefaultProjects++
		}
	}

	return ProjectDiscoveryResponse{
		WorkspaceRoots:        scan.workspaceRoots(),
		SavedWorkspaceRoots:   savedRoots,
		Proposals:             proposals,
		Ignored:               ignored,
		OnboardingRecommended: nonDefaultProjects == 0 && len(proposals) > 0,
	}, nil
}

// discoveryScan aggregates the online machines' workspace roots and the checkouts
// whose repos are neither registered, hosted nor ignored into proposals.
type discoveryScan struct {
	savedRootSet      map[string]bool
	registeredRemotes map[string]bool
	hosted            map[string]string
	ignoredSet        map[string]bool

	rootsByKey     map[string]*DiscoveredWorkspaceRoot
	rootOrder      []string
	proposalsByKey map[string]*DiscoveredRepoProposal
}

// newDiscoveryScan indexes the saved roots, the registered repos' remotes and the
// ignored repos' keys, remotes and paths.
func newDiscoveryScan(savedRoots []string, repos []store.Repo, hosted map[string]string, ignored []store.IgnoredRepo) *discoveryScan {
	d := &discoveryScan{
		savedRootSet:      make(map[string]bool, len(savedRoots)),
		registeredRemotes: make(map[string]bool, len(repos)),
		hosted:            hosted,
		ignoredSet:        make(map[string]bool, len(ignored)*2),
		rootsByKey:        map[string]*DiscoveredWorkspaceRoot{},
		proposalsByKey:    map[string]*DiscoveredRepoProposal{},
	}
	for _, sr := range savedRoots {
		d.savedRootSet[strings.ToLower(sr)] = true
	}
	for _, repo := range repos {
		if norm := gitutil.NormalizeRemoteURL(repo.RemoteURL); norm != "" {
			d.registeredRemotes[norm] = true
		}
	}
	for _, ir := range ignored {
		if ir.Key != "" {
			d.ignoredSet[ir.Key] = true
			if norm := gitutil.NormalizeRemoteURL(ir.Key); norm != "" {
				d.ignoredSet[norm] = true
			}
		}
		if ir.RemoteURL != "" {
			d.ignoredSet[gitutil.NormalizeRemoteURL(ir.RemoteURL)] = true
		}
		if ir.Path != "" {
			d.ignoredSet[ir.Path] = true
		}
	}
	return d
}

// addRoots adds a machine's workspace roots (else its home folders) to the roots,
// case-insensitively, summing their repo counts.
func (d *discoveryScan) addRoots(workerID string, facts protocol.MachineFacts) {
	candidates := facts.WorkspaceRoots
	if len(candidates) == 0 {
		candidates = facts.HomeFolders
	}
	for _, cand := range candidates {
		p := strings.Trim(strings.TrimSpace(cand.Path), "/")
		if p == "" {
			continue
		}
		k := strings.ToLower(p)
		entry, ok := d.rootsByKey[k]
		if !ok {
			entry = &DiscoveredWorkspaceRoot{
				Path:       p,
				WorkerIDs:  []string{},
				Configured: d.savedRootSet[k],
			}
			d.rootsByKey[k] = entry
			d.rootOrder = append(d.rootOrder, k)
		}
		if !slices.Contains(entry.WorkerIDs, workerID) {
			entry.WorkerIDs = append(entry.WorkerIDs, workerID)
		}
		entry.Repos += cand.Repos
	}
}

// addCheckout adds a machine's checkout to the proposal for its repo (by remote,
// else path), unless the repo is registered, hosted or ignored.
func (d *discoveryScan) addCheckout(workerID string, co protocol.ReportedCheckout) {
	norm := gitutil.NormalizeRemoteURL(co.RemoteURL)
	if norm != "" && d.registeredRemotes[norm] {
		return
	}
	if _, ok := d.hosted[hostedPathKey(norm)]; ok {
		return
	}
	key := norm
	if key == "" {
		key = strings.TrimSpace(co.Path)
	}
	if key == "" || d.ignoredSet[key] || (co.Path != "" && d.ignoredSet[co.Path]) {
		return
	}

	prop, ok := d.proposalsByKey[key]
	if !ok {
		suggested := strings.TrimSpace(co.SuggestedName)
		if suggested == "" {
			suggested = gitutil.SuggestRepoName(norm, co.Path)
		}
		prop = &DiscoveredRepoProposal{
			Key:           key,
			SuggestedName: suggested,
			Summary:       strings.TrimSpace(co.Summary),
			RemoteURL:     norm,
			DefaultBranch: strings.TrimSpace(co.Branch),
			Paths:         []string{},
			WorkerIDs:     []string{},
		}
		d.proposalsByKey[key] = prop
	} else {
		if prop.SuggestedName == "" && strings.TrimSpace(co.SuggestedName) != "" {
			prop.SuggestedName = strings.TrimSpace(co.SuggestedName)
		}
		if prop.Summary == "" && strings.TrimSpace(co.Summary) != "" {
			prop.Summary = strings.TrimSpace(co.Summary)
		}
		if prop.DefaultBranch == "" && strings.TrimSpace(co.Branch) != "" {
			prop.DefaultBranch = strings.TrimSpace(co.Branch)
		}
	}
	if co.Path != "" && !slices.Contains(prop.Paths, co.Path) {
		prop.Paths = append(prop.Paths, co.Path)
	}
	if !slices.Contains(prop.WorkerIDs, workerID) {
		prop.WorkerIDs = append(prop.WorkerIDs, workerID)
	}
}

// workspaceRoots are the roots, most machines first, then most repos, then by path.
func (d *discoveryScan) workspaceRoots() []DiscoveredWorkspaceRoot {
	wsRoots := make([]DiscoveredWorkspaceRoot, 0, len(d.rootOrder))
	for _, k := range d.rootOrder {
		entry := d.rootsByKey[k]
		sort.Strings(entry.WorkerIDs)
		wsRoots = append(wsRoots, *entry)
	}
	slices.SortStableFunc(wsRoots, func(a, b DiscoveredWorkspaceRoot) int {
		return cmp.Or(
			cmp.Compare(len(b.WorkerIDs), len(a.WorkerIDs)),
			cmp.Compare(b.Repos, a.Repos),
			cmp.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path)),
		)
	})
	return wsRoots
}

// proposals are the repo proposals by suggested name, then key.
func (d *discoveryScan) proposals() []DiscoveredRepoProposal {
	proposals := make([]DiscoveredRepoProposal, 0, len(d.proposalsByKey))
	for _, p := range d.proposalsByKey {
		sort.Strings(p.Paths)
		sort.Strings(p.WorkerIDs)
		proposals = append(proposals, *p)
	}
	slices.SortStableFunc(proposals, func(a, b DiscoveredRepoProposal) int {
		return cmp.Or(
			cmp.Compare(strings.ToLower(a.SuggestedName), strings.ToLower(b.SuggestedName)),
			cmp.Compare(a.Key, b.Key),
		)
	})
	return proposals
}

type discoveryApplyItem struct {
	ProjectID     string `json:"project_id,omitempty"`
	ProjectName   string `json:"project_name,omitempty"`
	RepoName      string `json:"repo_name,omitempty"`
	RemoteURL     string `json:"remote_url"`
	DefaultBranch string `json:"default_branch,omitempty"`
	Path          string `json:"path,omitempty"`
}

type discoveryIgnoreItem struct {
	Key       string `json:"key,omitempty"`
	RemoteURL string `json:"remote_url,omitempty"`
	Path      string `json:"path,omitempty"`
}

type discoveryApplyRequest struct {
	WorkspaceRoots *[]string             `json:"workspace_roots,omitempty"`
	Items          []discoveryApplyItem  `json:"items,omitempty"`
	Ignore         []discoveryIgnoreItem `json:"ignore,omitempty"`
}

func (s *Server) handleApplyProjectDiscovery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body discoveryApplyRequest
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	a := &discoveryApply{s: s, body: body, namedProjects: map[string]store.Project{}}
	if err := a.run(ctx); err != nil {
		writeDiscoveryApplyError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, a.result(ctx))
}

// writeDiscoveryApplyError answers an httpError with its own status and any other
// error as writeWorkError does.
func writeDiscoveryApplyError(w http.ResponseWriter, err error) {
	var he httpError
	if errors.As(err, &he) {
		hubapi.WriteJSON(w, he.code, map[string]string{"error": he.msg})
		return
	}
	writeWorkError(w, err)
}

// discoveryApply is one confirmed discovery the user applies: the workspace roots
// to save, the repos to ignore, and the items to adopt into projects, with what it
// created and linked so far.
type discoveryApply struct {
	s    *Server
	body discoveryApplyRequest
	// savedRoots are the normalized workspace roots (nil: the request sets none).
	savedRoots []string
	// namedProjects are the items' project_id projects, resolved once while validating.
	namedProjects map[string]store.Project
	ignoredCount  int

	byLowerName     map[string]store.Project
	byID            map[string]store.Project
	touchedProjects map[string]store.Project
	touchedRepos    map[string]store.Repo
	projectOrder    []string
	repoOrder       []string
}

// run validates everything before writing anything (a bad item must not leave the
// roots saved and earlier projects created), then saves the roots, records the
// ignored repos and adopts each item.
func (a *discoveryApply) run(ctx context.Context) error {
	// 1. Validate.
	if err := a.normalizeRoots(); err != nil {
		return err
	}
	if err := a.resolveNamedProjects(ctx); err != nil {
		return err
	}
	// 2. Persist the confirmed workspace roots.
	if err := a.saveRoots(ctx); err != nil {
		return err
	}
	// 3. Record any ignored repos.
	if err := a.recordIgnores(ctx); err != nil {
		return err
	}
	// 4. Batch-create/reuse projects (case-insensitive) and create/link repos (M:N).
	if err := a.loadProjects(ctx); err != nil {
		return err
	}
	for _, item := range a.body.Items {
		if err := a.adopt(ctx, item); err != nil {
			return err
		}
	}
	if len(a.projectOrder) > 0 {
		a.s.hub.broadcastAutopilotUpdate(ctx)
	}
	return nil
}

// normalizeRoots normalizes and dedupes (case-insensitively) the requested
// workspace roots into savedRoots.
func (a *discoveryApply) normalizeRoots() error {
	if a.body.WorkspaceRoots == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, raw := range *a.body.WorkspaceRoots {
		norm, err := normalizeWorkspaceFolder(raw)
		if err != nil {
			return httpError{http.StatusBadRequest, err.Error()}
		}
		if norm == "" {
			continue
		}
		k := strings.ToLower(norm)
		if seen[k] {
			continue
		}
		seen[k] = true
		a.savedRoots = append(a.savedRoots, norm)
	}
	if a.savedRoots == nil {
		a.savedRoots = []string{}
	}
	return nil
}

// resolveNamedProjects checks each item's remote and project and resolves the
// projects items name by project_id.
func (a *discoveryApply) resolveNamedProjects(ctx context.Context) error {
	for _, item := range a.body.Items {
		remoteURL := strings.TrimSpace(item.RemoteURL)
		if remoteURL == "" {
			return httpError{http.StatusBadRequest, "remote_url is required for each item"}
		}
		if gitutil.NormalizeRemoteURL(remoteURL) == "" {
			return httpError{http.StatusBadRequest, "invalid remote_url"}
		}
		pidRef := strings.TrimSpace(item.ProjectID)
		if pidRef == "" {
			if strings.TrimSpace(item.ProjectName) == "" {
				return httpError{http.StatusBadRequest, "project_id or project_name is required for each item"}
			}
			continue
		}
		if _, ok := a.namedProjects[pidRef]; ok {
			continue
		}
		pid, err := a.s.store.ResolveID(ctx, ids.Project, pidRef)
		if err != nil {
			return err
		}
		p, err := a.s.store.GetProject(ctx, pid)
		if err != nil {
			return err
		}
		a.namedProjects[pidRef] = p
	}
	return nil
}

// saveRoots stores the workspace roots, the first of them as the workspace folder.
func (a *discoveryApply) saveRoots(ctx context.Context) error {
	if a.body.WorkspaceRoots == nil {
		return nil
	}
	encoded, err := json.Marshal(a.savedRoots)
	if err != nil {
		return httpError{http.StatusInternalServerError, err.Error()}
	}
	updates := map[string]string{workspaceRootsSetting: string(encoded)}
	if len(a.savedRoots) > 0 {
		updates[workspaceFolderSetting] = a.savedRoots[0]
	}
	if err := a.s.store.SetSettings(ctx, updates); err != nil {
		return httpError{http.StatusInternalServerError, err.Error()}
	}
	return nil
}

// recordIgnores records the repos the user chose to ignore, counting them.
func (a *discoveryApply) recordIgnores(ctx context.Context) error {
	for _, ig := range a.body.Ignore {
		if strings.TrimSpace(ig.Key) == "" && strings.TrimSpace(ig.RemoteURL) == "" && strings.TrimSpace(ig.Path) == "" {
			continue
		}
		if err := a.s.store.IgnoreRepo(ctx, store.IgnoredRepo{
			Key:       ig.Key,
			RemoteURL: ig.RemoteURL,
			Path:      ig.Path,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			return err
		}
		a.ignoredCount++
	}
	return nil
}

// loadProjects indexes the existing projects by id and lower-case name.
func (a *discoveryApply) loadProjects(ctx context.Context) error {
	existingProjects, err := a.s.store.ListProjects(ctx)
	if err != nil {
		return httpError{http.StatusInternalServerError, err.Error()}
	}
	a.byLowerName = make(map[string]store.Project, len(existingProjects))
	a.byID = make(map[string]store.Project, len(existingProjects))
	for _, p := range existingProjects {
		a.byLowerName[strings.ToLower(strings.TrimSpace(p.Name))] = p
		a.byID[p.ID] = p
	}
	a.touchedProjects = map[string]store.Project{}
	a.touchedRepos = map[string]store.Repo{}
	return nil
}

// adopt puts one item's repo in its project: it resolves or creates the project,
// creates or links the repo, and clears any ignore entry for it.
func (a *discoveryApply) adopt(ctx context.Context, item discoveryApplyItem) error {
	proj, err := a.project(ctx, item)
	if err != nil {
		return err
	}
	if _, seen := a.touchedProjects[proj.ID]; !seen {
		a.projectOrder = append(a.projectOrder, proj.ID)
	}
	a.touchedProjects[proj.ID] = proj

	repo, err := a.repo(ctx, proj, item)
	if err != nil {
		return err
	}
	// Clear any prior ignore entry for this repo now that the user explicitly adopted it.
	_ = a.s.store.UnignoreRepo(ctx, gitutil.NormalizeRemoteURL(strings.TrimSpace(item.RemoteURL)))

	a.s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
	if _, seen := a.touchedRepos[repo.ID]; !seen {
		a.repoOrder = append(a.repoOrder, repo.ID)
	}
	a.touchedRepos[repo.ID] = repo
	return nil
}

// project returns the item's project: the one it names by id, the existing one
// with its name (case-insensitively), or a new one.
func (a *discoveryApply) project(ctx context.Context, item discoveryApplyItem) (store.Project, error) {
	if pidRef := strings.TrimSpace(item.ProjectID); pidRef != "" {
		proj := a.namedProjects[pidRef]
		if _, ok := a.byID[proj.ID]; !ok {
			a.byID[proj.ID] = proj
			a.byLowerName[strings.ToLower(strings.TrimSpace(proj.Name))] = proj
		}
		return proj, nil
	}
	pName := strings.TrimSpace(item.ProjectName)
	lower := strings.ToLower(pName)
	if existing, ok := a.byLowerName[lower]; ok {
		return existing, nil
	}
	sid, err := a.s.store.NewSID(ctx, ids.Project)
	if err != nil {
		return store.Project{}, httpError{http.StatusInternalServerError, err.Error()}
	}
	proj := store.Project{
		ID:        ids.UUID(),
		SID:       sid,
		Name:      pName,
		IsDefault: false,
		CreatedAt: time.Now().UTC(),
	}
	if err := a.s.store.CreateProject(ctx, proj); err != nil {
		return store.Project{}, err
	}
	a.byID[proj.ID] = proj
	a.byLowerName[lower] = proj
	a.s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
	return proj, nil
}

// repo links the item's existing repo to proj (M:N via project_repos), or creates
// it in proj, and returns it as stored.
func (a *discoveryApply) repo(ctx context.Context, proj store.Project, item discoveryApplyItem) (store.Repo, error) {
	st := a.s.store
	remoteURL := strings.TrimSpace(item.RemoteURL)
	existingRepo, err := st.GetRepoByRemoteURL(ctx, remoteURL)
	if err == nil {
		if err := st.LinkRepoToProject(ctx, proj.ID, existingRepo.ID); err != nil {
			return store.Repo{}, err
		}
		return st.GetRepo(ctx, existingRepo.ID)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Repo{}, err
	}
	repoName := strings.TrimSpace(item.RepoName)
	if repoName == "" {
		repoName = deriveRepoName(remoteURL)
	}
	repoSID, err := st.NewSID(ctx, ids.Repo)
	if err != nil {
		return store.Repo{}, httpError{http.StatusInternalServerError, err.Error()}
	}
	repo := store.Repo{
		ID:            ids.UUID(),
		SID:           repoSID,
		ProjectIDs:    []string{proj.ID},
		Name:          repoName,
		RemoteURL:     remoteURL,
		DefaultBranch: strings.TrimSpace(item.DefaultBranch),
		CreatedAt:     time.Now().UTC(),
	}
	if err := st.CreateRepo(ctx, repo); err != nil {
		return store.Repo{}, err
	}
	return st.GetRepo(ctx, repo.ID)
}

// result is the response: the projects and repos touched, in the order first
// touched, the ignored count, and the workspace roots now saved.
func (a *discoveryApply) result(ctx context.Context) map[string]any {
	outProjects := make([]store.Project, 0, len(a.projectOrder))
	for _, id := range a.projectOrder {
		outProjects = append(outProjects, a.touchedProjects[id])
	}
	outRepos := make([]store.Repo, 0, len(a.repoOrder))
	for _, id := range a.repoOrder {
		outRepos = append(outRepos, a.touchedRepos[id])
	}
	savedRoots := a.savedRoots
	if savedRoots == nil {
		settings, _ := a.s.store.GetAllSettings(ctx)
		savedRoots = parseSavedWorkspaceRoots(settings)
	}
	return map[string]any{
		"projects":        outProjects,
		"repos":           outRepos,
		"ignored":         a.ignoredCount,
		"workspace_roots": savedRoots,
	}
}

func (s *Server) handleIgnoreDiscoveredRepo(w http.ResponseWriter, r *http.Request) {
	var body discoveryIgnoreItem
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	rec := store.IgnoredRepo{
		Key:       strings.TrimSpace(body.Key),
		RemoteURL: strings.TrimSpace(body.RemoteURL),
		Path:      strings.TrimSpace(body.Path),
		CreatedAt: time.Now().UTC(),
	}
	if rec.Key == "" {
		if norm := gitutil.NormalizeRemoteURL(rec.RemoteURL); norm != "" {
			rec.Key = norm
		} else {
			rec.Key = rec.Path
		}
	}
	if rec.Key == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key, remote_url, or path is required"})
		return
	}
	if err := s.store.IgnoreRepo(r.Context(), rec); err != nil {
		writeWorkError(w, err)
		return
	}
	if norm := gitutil.NormalizeRemoteURL(rec.RemoteURL); norm != "" && gitutil.NormalizeRemoteURL(rec.Key) == norm {
		rec.Key = norm
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": rec.Key})
}

func (s *Server) handleUnignoreDiscoveredRepo(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		var body discoveryIgnoreItem
		if r.Body != nil && r.ContentLength != 0 {
			if !hubapi.DecodeJSON(w, r, &body) {
				return
			}
			key = strings.TrimSpace(body.Key)
			if key == "" {
				key = strings.TrimSpace(body.RemoteURL)
			}
			if key == "" {
				key = strings.TrimSpace(body.Path)
			}
		}
	}
	if key == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key is required"})
		return
	}
	if err := s.store.UnignoreRepo(r.Context(), key); err != nil {
		writeWorkError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key})
}
