package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func doDiscoveryAPI(t *testing.T, cs *chatServer, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, cs.ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func TestProjectsDiscoveryLifecycle(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	facts1, _ := json.Marshal(protocol.MachineFacts{
		WorkspaceRoots: []protocol.HomeFolder{
			{Path: "src", Repos: 3},
			{Path: "Documents/GitHub", Repos: 1},
		},
		Checkouts: []protocol.ReportedCheckout{
			{
				Path:          "/home/dev/src/syre",
				RemoteURL:     "https://github.com/acme/syre.git",
				Branch:        "main",
				SuggestedName: "Syre",
				Summary:       "Fleet orchestrator for coding agents",
			},
			{
				Path:          "/home/dev/src/billing-api",
				RemoteURL:     "git@github.com:acme/billing-api.git",
				Branch:        "main",
				SuggestedName: "Billing API",
				Summary:       "Payment service",
			},
			{
				Path:          "/home/dev/src/billing-web",
				RemoteURL:     "https://github.com/acme/billing-web.git",
				Branch:        "develop",
				SuggestedName: "Billing Web",
			},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w-online", Name: "devbox", HostGroup: "devbox", OS: "linux", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(facts1), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Offline worker should NOT appear in online discovery.
	factsOff, _ := json.Marshal(protocol.MachineFacts{
		WorkspaceRoots: []protocol.HomeFolder{{Path: "old-code", Repos: 2}},
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/old/hidden", RemoteURL: "https://github.com/acme/offline-only.git"},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w-offline", Name: "oldbox", HostGroup: "oldbox", OS: "linux", Arch: "amd64",
		Status: "offline", FactsJSON: string(factsOff), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Fresh install: only Ad-hoc exists -> onboarding_recommended = true, 3 proposals, 2 roots.
	code, raw := doDiscoveryAPI(t, cs, http.MethodGet, "/api/projects/discovery", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/projects/discovery = %d: %s", code, raw)
	}
	var disc ProjectDiscoveryResponse
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("unmarshal discovery: %v", err)
	}
	if !disc.OnboardingRecommended {
		t.Fatalf("expected onboarding_recommended=true on fresh install")
	}
	if len(disc.WorkspaceRoots) != 2 || disc.WorkspaceRoots[0].Path != "src" || disc.WorkspaceRoots[0].Repos != 3 {
		t.Fatalf("workspace_roots = %+v, want [src(3), Documents/GitHub(1)]", disc.WorkspaceRoots)
	}
	if len(disc.Proposals) != 3 {
		t.Fatalf("proposals = %d, want 3: %+v", len(disc.Proposals), disc.Proposals)
	}

	// 2. Ignore & unignore endpoint.
	code, raw = doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/ignore", map[string]any{
		"remote_url": "https://github.com/acme/billing-web.git",
		"path":       "/home/dev/src/billing-web",
	})
	if code != http.StatusOK {
		t.Fatalf("POST ignore = %d: %s", code, raw)
	}
	code, raw = doDiscoveryAPI(t, cs, http.MethodGet, "/api/projects/discovery", nil)
	if code != http.StatusOK {
		t.Fatalf("GET after ignore = %d: %s", code, raw)
	}
	disc = ProjectDiscoveryResponse{}
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("unmarshal GET after ignore: %v", err)
	}
	if len(disc.Proposals) != 2 {
		t.Fatalf("after ignore: proposals = %d, want 2", len(disc.Proposals))
	}

	code, raw = doDiscoveryAPI(t, cs, http.MethodDelete, "/api/projects/discovery/ignore?key=github.com/acme/billing-web", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE ignore = %d: %s", code, raw)
	}
	code, raw = doDiscoveryAPI(t, cs, http.MethodGet, "/api/projects/discovery", nil)
	if code != http.StatusOK {
		t.Fatalf("GET after unignore = %d: %s", code, raw)
	}
	disc = ProjectDiscoveryResponse{}
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("unmarshal GET after unignore: %v", err)
	}
	if len(disc.Proposals) != 3 {
		t.Fatalf("after unignore: proposals = %d, want 3", len(disc.Proposals))
	}

	// 3. Batch apply: merge billing-api + billing-web into one "Billing" project (case-insensitive),
	// ignore syre, and save workspace_roots.
	code, raw = doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/apply", map[string]any{
		"workspace_roots": []string{"~/src", "Documents/GitHub"},
		"items": []map[string]any{
			{"project_name": "Billing", "repo_name": "billing-api", "remote_url": "github.com/acme/billing-api", "default_branch": "main"},
			{"project_name": "billing", "repo_name": "billing-web", "remote_url": "github.com/acme/billing-web", "default_branch": "develop"},
		},
		"ignore": []map[string]any{
			{"key": "github.com/acme/syre", "remote_url": "github.com/acme/syre", "path": "/home/dev/src/syre"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("POST apply = %d: %s", code, raw)
	}
	var applied struct {
		Projects       []store.Project `json:"projects"`
		Repos          []store.Repo    `json:"repos"`
		Ignored        int             `json:"ignored"`
		WorkspaceRoots []string        `json:"workspace_roots"`
	}
	if err := json.Unmarshal(raw, &applied); err != nil {
		t.Fatalf("unmarshal apply: %v", err)
	}
	if len(applied.Projects) != 1 || applied.Projects[0].Name != "Billing" {
		t.Fatalf("applied.Projects = %+v, want 1 merged Billing project", applied.Projects)
	}
	if len(applied.Repos) != 2 {
		t.Fatalf("applied.Repos = %d, want 2", len(applied.Repos))
	}
	if applied.Ignored != 1 {
		t.Fatalf("applied.Ignored = %d, want 1", applied.Ignored)
	}
	if len(applied.WorkspaceRoots) != 2 || applied.WorkspaceRoots[0] != "src" {
		t.Fatalf("applied.WorkspaceRoots = %+v, want [src Documents/GitHub]", applied.WorkspaceRoots)
	}

	// 4. Subsequent GET /api/projects/discovery: onboarding_recommended = false, 0 proposals, configured roots.
	code, raw = doDiscoveryAPI(t, cs, http.MethodGet, "/api/projects/discovery", nil)
	if code != http.StatusOK {
		t.Fatalf("GET after apply = %d: %s", code, raw)
	}
	disc = ProjectDiscoveryResponse{}
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("unmarshal GET after apply: %v", err)
	}
	if disc.OnboardingRecommended {
		t.Fatalf("expected onboarding_recommended=false after projects exist")
	}
	if len(disc.Proposals) != 0 {
		t.Fatalf("expected 0 remaining proposals, got %+v", disc.Proposals)
	}
	if len(disc.Ignored) != 1 || disc.Ignored[0].Key != "github.com/acme/syre" {
		t.Fatalf("ignored = %+v, want syre", disc.Ignored)
	}
	if !disc.WorkspaceRoots[0].Configured {
		t.Fatalf("expected src workspace root to be marked configured=true")
	}

	// 5. Applying an existing repo to a second project links it M:N without duplicating the repo row.
	code, raw = doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/apply", map[string]any{
		"items": []map[string]any{
			{"project_name": "Platform", "remote_url": "github.com/acme/billing-api"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("POST apply M:N = %d: %s", code, raw)
	}
	allRepos, err := cs.st.ListRepos(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(allRepos) != 2 {
		t.Fatalf("expected 2 total repo rows (M:N link, not duplicate), got %d", len(allRepos))
	}
	shared, err := cs.st.GetRepoByRemoteURL(ctx, "github.com/acme/billing-api")
	if err != nil {
		t.Fatal(err)
	}
	if len(shared.ProjectIDs) != 2 {
		t.Fatalf("billing-api project_ids = %v, want 2 linked projects", shared.ProjectIDs)
	}

	// 6. A bad item is a 400 before anything is written: no roots saved, no project made.
	rootsBefore, _ := cs.st.GetAllSettings(ctx)
	projectsBefore, _ := cs.st.ListProjects(ctx)
	code, raw = doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/apply", map[string]any{
		"workspace_roots": []string{"~/half-applied"},
		"items": []map[string]any{
			{"project_name": "Half Applied", "remote_url": "github.com/acme/half"},
			{"project_name": "Half Applied", "remote_url": ""},
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("POST apply with a bad item = %d: %s", code, raw)
	}
	rootsAfter, _ := cs.st.GetAllSettings(ctx)
	projectsAfter, _ := cs.st.ListProjects(ctx)
	if rootsAfter[workspaceRootsSetting] != rootsBefore[workspaceRootsSetting] || len(projectsAfter) != len(projectsBefore) {
		t.Fatalf("a rejected apply wrote roots %q (was %q) or projects %d (was %d)",
			rootsAfter[workspaceRootsSetting], rootsBefore[workspaceRootsSetting], len(projectsAfter), len(projectsBefore))
	}
}
