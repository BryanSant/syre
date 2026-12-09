package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestTrackerREST(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	if err := cs.st.CreateProject(ctx, store.Project{Name: "tracked"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]

	if code, _ := cs.api(t, http.MethodPost, "/api/projects/"+proj.ID+"/trackers", map[string]any{"kind": "trello"}); code != http.StatusBadRequest {
		t.Fatalf("unknown kind: %d", code)
	}
	// A Jira tracker takes its token from the hub's forge credentials: with none for the
	// site, a sync says so (and asks nothing of Jira).
	cs.h.SetForge(&fakeForge{})
	code, raw := cs.api(t, http.MethodPost, "/api/projects/"+proj.ID+"/trackers", map[string]any{
		"kind": "jira", "config": map[string]any{"site": "https://acme.atlassian.net", "project": "PLAT", "email": "bot@acme.dev"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create jira: %d %s", code, raw)
	}
	var jiraTrk store.Tracker
	if err := json.Unmarshal(raw, &jiraTrk); err != nil {
		t.Fatal(err)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/trackers/"+jiraTrk.ID+"/sync", nil)
	if code != http.StatusBadGateway || !strings.Contains(string(raw), "no credential") || !strings.Contains(string(raw), "acme.atlassian.net") {
		t.Fatalf("sync without a token: %d %s", code, raw)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/projects/"+proj.ID+"/trackers", map[string]any{
		"kind":   "ka",
		"config": map[string]any{"store_url": filepath.Join(t.TempDir(), "missing.git"), "project": "syre", "clone_dir": t.TempDir()},
	})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	var trk store.Tracker
	if err := json.Unmarshal(raw, &trk); err != nil || trk.Kind != "ka" || !trk.Enabled {
		t.Fatalf("created tracker %+v (%v)", trk, err)
	}
	// A second tracker of the same kind made at once gets its own id.
	code, raw = cs.api(t, http.MethodPost, "/api/projects/"+proj.ID+"/trackers", map[string]any{
		"kind":   "ka",
		"config": map[string]any{"store_url": filepath.Join(t.TempDir(), "other.git"), "project": "other", "clone_dir": t.TempDir()},
	})
	var trk2 store.Tracker
	if code != http.StatusCreated || json.Unmarshal(raw, &trk2) != nil || trk2.ID == trk.ID {
		t.Fatalf("second ka tracker: %d %s (first %s)", code, raw, trk.ID)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/trackers/"+trk.ID+"/sync", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("sync against a missing store: %d %s", code, raw)
	}
	if got, _ := cs.st.GetTracker(ctx, trk.ID); got.LastError == "" {
		t.Fatal("the sync error was not recorded on the tracker")
	}
	if code, raw := cs.api(t, http.MethodGet, "/api/projects/"+proj.ID+"/trackers", nil); code != http.StatusOK || len(raw) == 0 {
		t.Fatalf("list: %d %s", code, raw)
	}
	if code, _ := cs.api(t, http.MethodDelete, "/api/trackers/"+trk.ID, nil); code != http.StatusOK {
		t.Fatalf("delete: %d", code)
	}
	if _, err := cs.st.GetTracker(ctx, trk.ID); err == nil {
		t.Fatal("tracker still exists after delete")
	}
}
