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
	savedRootSet := make(map[string]bool, len(savedRoots))
	for _, sr := range savedRoots {
		savedRootSet[strings.ToLower(sr)] = true
	}

	registeredRemotes := make(map[string]bool, len(repos))
	for _, repo := range repos {
		if norm := gitutil.NormalizeRemoteURL(repo.RemoteURL); norm != "" {
			registeredRemotes[norm] = true
		}
	}
	// A clone of a hosted repo has the hub's URL (on whatever address) as its remote.
	hosted := s.hub.hostedKeys(ctx, repos)

	ignoredSet := make(map[string]bool, len(ignored)*2)
	for _, ir := range ignored {
		if ir.Key != "" {
			ignoredSet[ir.Key] = true
			if norm := gitutil.NormalizeRemoteURL(ir.Key); norm != "" {
				ignoredSet[norm] = true
			}
		}
		if ir.RemoteURL != "" {
			ignoredSet[gitutil.NormalizeRemoteURL(ir.RemoteURL)] = true
		}
		if ir.Path != "" {
			ignoredSet[ir.Path] = true
		}
	}

	// Aggregate workspace roots and unregistered checkouts across online workers.
	rootsByKey := map[string]*DiscoveredWorkspaceRoot{}
	var rootOrder []string
	proposalsByKey := map[string]*DiscoveredRepoProposal{}

	for _, worker := range workers {
		if worker.Status != store.WorkerOnline {
			continue
		}
		var facts protocol.MachineFacts
		if worker.FactsJSON != "" {
			_ = json.Unmarshal([]byte(worker.FactsJSON), &facts, protocol.JSONOptions)
		}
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
			entry, ok := rootsByKey[k]
			if !ok {
				entry = &DiscoveredWorkspaceRoot{
					Path:       p,
					WorkerIDs:  []string{},
					Configured: savedRootSet[k],
				}
				rootsByKey[k] = entry
				rootOrder = append(rootOrder, k)
			}
			if !slices.Contains(entry.WorkerIDs, worker.ID) {
				entry.WorkerIDs = append(entry.WorkerIDs, worker.ID)
			}
			entry.Repos += cand.Repos
		}

		for _, co := range s.hub.workerCheckouts(ctx, worker.ID) {
			norm := gitutil.NormalizeRemoteURL(co.RemoteURL)
			if norm != "" && registeredRemotes[norm] {
				continue
			}
			if _, ok := hosted[hostedPathKey(norm)]; ok {
				continue
			}
			key := norm
			if key == "" {
				key = strings.TrimSpace(co.Path)
			}
			if key == "" || ignoredSet[key] || (co.Path != "" && ignoredSet[co.Path]) {
				continue
			}

			prop, ok := proposalsByKey[key]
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
				proposalsByKey[key] = prop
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
			if !slices.Contains(prop.WorkerIDs, worker.ID) {
				prop.WorkerIDs = append(prop.WorkerIDs, worker.ID)
			}
		}
	}

	wsRoots := make([]DiscoveredWorkspaceRoot, 0, len(rootOrder))
	for _, k := range rootOrder {
		entry := rootsByKey[k]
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

	proposals := make([]DiscoveredRepoProposal, 0, len(proposalsByKey))
	for _, p := range proposalsByKey {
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

	nonDefaultProjects := 0
	for _, p := range projects {
		if !p.IsDefault && p.ID != store.DefaultProjectID {
			nonDefaultProjects++
		}
	}

	return ProjectDiscoveryResponse{
		WorkspaceRoots:        wsRoots,
		SavedWorkspaceRoots:   savedRoots,
		Proposals:             proposals,
		Ignored:               ignored,
		OnboardingRecommended: nonDefaultProjects == 0 && len(proposals) > 0,
	}, nil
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

	// 1. Validate everything before writing anything: a bad item must not leave the roots
	// saved and earlier projects created.
	var savedRoots []string
	if body.WorkspaceRoots != nil {
		seen := map[string]bool{}
		for _, raw := range *body.WorkspaceRoots {
			norm, err := normalizeWorkspaceFolder(raw)
			if err != nil {
				hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if norm == "" {
				continue
			}
			k := strings.ToLower(norm)
			if seen[k] {
				continue
			}
			seen[k] = true
			savedRoots = append(savedRoots, norm)
		}
		if savedRoots == nil {
			savedRoots = []string{}
		}
	}
	// Named projects (project_id), resolved once here and reused below.
	namedProjects := map[string]store.Project{}
	for _, item := range body.Items {
		remoteURL := strings.TrimSpace(item.RemoteURL)
		if remoteURL == "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "remote_url is required for each item"})
			return
		}
		if gitutil.NormalizeRemoteURL(remoteURL) == "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid remote_url"})
			return
		}
		pidRef := strings.TrimSpace(item.ProjectID)
		if pidRef == "" {
			if strings.TrimSpace(item.ProjectName) == "" {
				hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "project_id or project_name is required for each item"})
				return
			}
			continue
		}
		if _, ok := namedProjects[pidRef]; ok {
			continue
		}
		pid, err := s.store.ResolveID(ctx, ids.Project, pidRef)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		p, err := s.store.GetProject(ctx, pid)
		if err != nil {
			writeWorkError(w, err)
			return
		}
		namedProjects[pidRef] = p
	}

	// 2. Persist the confirmed workspace roots.
	if body.WorkspaceRoots != nil {
		encoded, err := json.Marshal(savedRoots)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		updates := map[string]string{workspaceRootsSetting: string(encoded)}
		if len(savedRoots) > 0 {
			updates[workspaceFolderSetting] = savedRoots[0]
		}
		if err := s.store.SetSettings(ctx, updates); err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	// 3. Record any ignored repos.
	ignoredCount := 0
	for _, ig := range body.Ignore {
		if strings.TrimSpace(ig.Key) == "" && strings.TrimSpace(ig.RemoteURL) == "" && strings.TrimSpace(ig.Path) == "" {
			continue
		}
		if err := s.store.IgnoreRepo(ctx, store.IgnoredRepo{
			Key:       ig.Key,
			RemoteURL: ig.RemoteURL,
			Path:      ig.Path,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			writeWorkError(w, err)
			return
		}
		ignoredCount++
	}

	// 4. Batch-create/reuse projects (case-insensitive) and create/link repos (M:N).
	existingProjects, err := s.store.ListProjects(ctx)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	byLowerName := make(map[string]store.Project, len(existingProjects))
	byID := make(map[string]store.Project, len(existingProjects))
	for _, p := range existingProjects {
		byLowerName[strings.ToLower(strings.TrimSpace(p.Name))] = p
		byID[p.ID] = p
	}

	touchedProjects := map[string]store.Project{}
	touchedRepos := map[string]store.Repo{}
	var projectOrder []string
	var repoOrder []string

	for _, item := range body.Items {
		remoteURL := strings.TrimSpace(item.RemoteURL)
		normRemote := gitutil.NormalizeRemoteURL(remoteURL)

		// Resolve or create target project.
		var proj store.Project
		if pidRef := strings.TrimSpace(item.ProjectID); pidRef != "" {
			proj = namedProjects[pidRef]
			if _, ok := byID[proj.ID]; !ok {
				byID[proj.ID] = proj
				byLowerName[strings.ToLower(strings.TrimSpace(proj.Name))] = proj
			}
		} else {
			pName := strings.TrimSpace(item.ProjectName)
			lower := strings.ToLower(pName)
			if existing, ok := byLowerName[lower]; ok {
				proj = existing
			} else {
				sid, err := s.store.NewSID(ctx, ids.Project)
				if err != nil {
					hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				proj = store.Project{
					ID:        ids.UUID(),
					SID:       sid,
					Name:      pName,
					IsDefault: false,
					CreatedAt: time.Now().UTC(),
				}
				if err := s.store.CreateProject(ctx, proj); err != nil {
					writeWorkError(w, err)
					return
				}
				byID[proj.ID] = proj
				byLowerName[lower] = proj
				s.hub.broadcastFleetUpdate(protocol.FleetKindProject, proj)
			}
		}

		if _, seen := touchedProjects[proj.ID]; !seen {
			projectOrder = append(projectOrder, proj.ID)
		}
		touchedProjects[proj.ID] = proj

		// Create or link repo (M:N via project_repos).
		var repo store.Repo
		existingRepo, err := s.store.GetRepoByRemoteURL(ctx, remoteURL)
		if err == nil {
			if err := s.store.LinkRepoToProject(ctx, proj.ID, existingRepo.ID); err != nil {
				writeWorkError(w, err)
				return
			}
			repo, err = s.store.GetRepo(ctx, existingRepo.ID)
			if err != nil {
				writeWorkError(w, err)
				return
			}
		} else if errors.Is(err, store.ErrNotFound) {
			repoName := strings.TrimSpace(item.RepoName)
			if repoName == "" {
				repoName = deriveRepoName(remoteURL)
			}
			repoSID, err := s.store.NewSID(ctx, ids.Repo)
			if err != nil {
				hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			repo = store.Repo{
				ID:            ids.UUID(),
				SID:           repoSID,
				ProjectIDs:    []string{proj.ID},
				Name:          repoName,
				RemoteURL:     remoteURL,
				DefaultBranch: strings.TrimSpace(item.DefaultBranch),
				CreatedAt:     time.Now().UTC(),
			}
			if err := s.store.CreateRepo(ctx, repo); err != nil {
				writeWorkError(w, err)
				return
			}
			repo, err = s.store.GetRepo(ctx, repo.ID)
			if err != nil {
				writeWorkError(w, err)
				return
			}
		} else {
			writeWorkError(w, err)
			return
		}

		// Clear any prior ignore entry for this repo now that the user explicitly adopted it.
		_ = s.store.UnignoreRepo(ctx, normRemote)

		s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, repo)
		if _, seen := touchedRepos[repo.ID]; !seen {
			repoOrder = append(repoOrder, repo.ID)
		}
		touchedRepos[repo.ID] = repo
	}

	if len(projectOrder) > 0 {
		s.hub.broadcastAutopilotUpdate(ctx)
	}

	outProjects := make([]store.Project, 0, len(projectOrder))
	for _, id := range projectOrder {
		outProjects = append(outProjects, touchedProjects[id])
	}
	outRepos := make([]store.Repo, 0, len(repoOrder))
	for _, id := range repoOrder {
		outRepos = append(outRepos, touchedRepos[id])
	}
	if savedRoots == nil {
		settings, _ := s.store.GetAllSettings(ctx)
		savedRoots = parseSavedWorkspaceRoots(settings)
	}

	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
		"projects":        outProjects,
		"repos":           outRepos,
		"ignored":         ignoredCount,
		"workspace_roots": savedRoots,
	})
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
