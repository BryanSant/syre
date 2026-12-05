package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestDispatchUnitOrdering(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	ts := func(mins int) time.Time { return base.Add(time.Duration(mins) * time.Minute) }

	// Hierarchy:
	// Initiative I1 (P2, t+0):
	//   Epic E1 (P2, t+1): T1_run (running, P2), T1_ready (ready, P2, t+10)
	//   Epic E2 (P2, t+2): T2_ready (ready, P2, t+11)
	// Initiative I2 (P1, t+3):
	//   Epic E3 (P1, t+4): T3_ready (ready, P1, t+12), T3_ready2 (ready, P2, t+13)
	// Standalone:
	//   T_solo (ready, P0, t+14)
	i1 := store.Issue{ID: "i1", ProjectID: "p1", Kind: store.IssueKindInitiative, Priority: "P2", Status: store.IssueStatusBacklog, CreatedAt: ts(0)}
	e1 := store.Issue{ID: "e1", ProjectID: "p1", ParentID: "i1", Kind: store.IssueKindEpic, Priority: "P2", Status: store.IssueStatusBacklog, CreatedAt: ts(1)}
	e2 := store.Issue{ID: "e2", ProjectID: "p1", ParentID: "i1", Kind: store.IssueKindEpic, Priority: "P2", Status: store.IssueStatusBacklog, CreatedAt: ts(2)}
	i2 := store.Issue{ID: "i2", ProjectID: "p1", Kind: store.IssueKindInitiative, Priority: "P1", Status: store.IssueStatusBacklog, CreatedAt: ts(3)}
	e3 := store.Issue{ID: "e3", ProjectID: "p1", ParentID: "i2", Kind: store.IssueKindEpic, Priority: "P1", Status: store.IssueStatusBacklog, CreatedAt: ts(4)}

	t1Run := store.Issue{ID: "t1-run", ProjectID: "p1", ParentID: "e1", Kind: store.IssueKindFeature, Priority: "P2", Status: store.IssueStatusRunning, CreatedAt: ts(9)}
	t1Ready := store.Issue{ID: "t1-ready", ProjectID: "p1", ParentID: "e1", Kind: store.IssueKindFeature, Priority: "P2", Status: store.IssueStatusReady, CreatedAt: ts(10)}
	t2Ready := store.Issue{ID: "t2-ready", ProjectID: "p1", ParentID: "e2", Kind: store.IssueKindFeature, Priority: "P2", Status: store.IssueStatusReady, CreatedAt: ts(11)}
	t3Ready := store.Issue{ID: "t3-ready", ProjectID: "p1", ParentID: "e3", Kind: store.IssueKindFeature, Priority: "P1", Status: store.IssueStatusReady, CreatedAt: ts(12)}
	t3Ready2 := store.Issue{ID: "t3-ready2", ProjectID: "p1", ParentID: "e3", Kind: store.IssueKindFeature, Priority: "P2", Status: store.IssueStatusReady, CreatedAt: ts(13)}
	tSolo := store.Issue{ID: "t-solo", ProjectID: "p1", Kind: store.IssueKindBug, Priority: "P0", Status: store.IssueStatusReady, CreatedAt: ts(14)}

	all := map[string][]store.Issue{
		"p1": {i1, e1, e2, i2, e3, t1Run, t1Ready, t2Ready, t3Ready, t3Ready2, tSolo},
	}
	ready := []store.Issue{tSolo, t3Ready, t1Ready, t2Ready, t3Ready2}

	issueIDs := func(list []store.Issue) []string {
		out := make([]string, len(list))
		for i, tk := range list {
			out[i] = tk.ID
		}
		return out
	}

	t.Run("epic_default", func(t *testing.T) {
		got := issueIDs(orderDispatchableIssues(ready, all, func(string) string { return store.DispatchUnitEpic }))
		// E1 is in progress -> t1-ready first.
		// Remaining not-started groups by priority: t-solo (P0), then E3 (P1: t3-ready, t3-ready2 together!), then E2 (P2: t2-ready).
		want := []string{"t1-ready", "t-solo", "t3-ready", "t3-ready2", "t2-ready"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("epic order = %v, want %v", got, want)
		}
	})

	t.Run("initiative", func(t *testing.T) {
		got := issueIDs(orderDispatchableIssues(ready, all, func(string) string { return store.DispatchUnitInitiative }))
		// I1 is in progress (via t1-run under E1) -> all of I1 first (E1 in progress -> t1-ready, then E2 -> t2-ready).
		// Then not-started: t-solo (P0), then I2/E3 (P1: t3-ready, t3-ready2).
		want := []string{"t1-ready", "t2-ready", "t-solo", "t3-ready", "t3-ready2"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("initiative order = %v, want %v", got, want)
		}
	})

	t.Run("issue", func(t *testing.T) {
		got := issueIDs(orderDispatchableIssues(ready, all, func(string) string { return store.DispatchUnitIssue }))
		// Pure global priority then created_at: P0 (t-solo), P1 (t3-ready), P2s by created_at (t1-ready, t2-ready, t3-ready2).
		want := []string{"t-solo", "t3-ready", "t1-ready", "t2-ready", "t3-ready2"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("issue order = %v, want %v", got, want)
		}
	})
}

func TestDispatchUnitEndToEnd_ScheduleDispatchableIssues(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		fleetUnit      string
		projectUnit    string
		wantDispatched string
	}{
		{name: "fleet_default_epic", fleetUnit: "", projectUnit: "", wantDispatched: "e1-next"},
		{name: "project_override_issue", fleetUnit: "epic", projectUnit: "issue", wantDispatched: "e2-p0"},
		{name: "fleet_initiative", fleetUnit: "initiative", projectUnit: "", wantDispatched: "i1-e2-next"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := newChatServer(t)
			ctx := context.Background()

			if tc.fleetUnit != "" {
				if err := cs.st.SetSettings(ctx, map[string]string{dispatchUnitSetting: tc.fleetUnit}); err != nil {
					t.Fatal(err)
				}
			}

			proj, repo := createProjectAndRepo(t, cs.st, "Proj-"+tc.name, true, false)
			if tc.projectUnit != "" {
				proj.DispatchUnit = tc.projectUnit
				if err := cs.st.UpdateProject(ctx, proj); err != nil {
					t.Fatal(err)
				}
			}

			init1, err := cs.st.CreateIssue(ctx, store.Issue{
				ProjectID: proj.ID, Kind: store.IssueKindInitiative, Title: "Init 1", Priority: "P2", Status: store.IssueStatusBacklog,
			})
			if err != nil {
				t.Fatal(err)
			}
			epic1, err := cs.st.CreateIssue(ctx, store.Issue{
				ProjectID: proj.ID, ParentID: init1.ID, Kind: store.IssueKindEpic, Title: "Epic 1", Priority: "P2", Status: store.IssueStatusBacklog,
			})
			if err != nil {
				t.Fatal(err)
			}
			epic1b, err := cs.st.CreateIssue(ctx, store.Issue{
				ProjectID: proj.ID, ParentID: init1.ID, Kind: store.IssueKindEpic, Title: "Epic 1B", Priority: "P2", Status: store.IssueStatusBacklog,
			})
			if err != nil {
				t.Fatal(err)
			}
			epic2, err := cs.st.CreateIssue(ctx, store.Issue{
				ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Epic 2", Priority: "P0", Status: store.IssueStatusBacklog,
			})
			if err != nil {
				t.Fatal(err)
			}

			// Completed sibling in Epic 1 marks both Epic 1 and Init 1 as in progress.
			if _, err := cs.st.CreateIssue(ctx, store.Issue{
				ProjectID: proj.ID, ParentID: epic1.ID, Kind: store.IssueKindFeature, Title: "e1-done", Priority: "P2", Status: store.IssueStatusDone,
			}); err != nil {
				t.Fatal(err)
			}

			addReady := func(parentID, title, prio string) store.Issue {
				tk, err := cs.st.CreateIssue(ctx, store.Issue{
					ProjectID: proj.ID, ParentID: parentID, Kind: store.IssueKindFeature, Title: title, Priority: prio, Status: store.IssueStatusReady,
					Hints: store.IssueHints{Agent: "mock"},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
					t.Fatal(err)
				}
				return tk
			}

			var target store.Issue
			if tc.name == "fleet_initiative" {
				// No ready issue in Epic 1 itself; Epic 1B is under the same in-progress Initiative 1.
				target = addReady(epic1b.ID, "i1-e2-next", "P2")
				_ = addReady(epic2.ID, "e2-p0", "P0")
			} else {
				tE1 := addReady(epic1.ID, "e1-next", "P2")
				tE2 := addReady(epic2.ID, "e2-p0", "P0")
				if tc.wantDispatched == "e1-next" {
					target = tE1
				} else {
					target = tE2
				}
			}

			// Single worker with 1 slot -> only the top-ordered ready issue will be claimed!
			fw := cs.connectAgentWorker(t, "w-one", "box-one", mockAccount("mock", true))
			wRow, err := cs.st.GetWorker(ctx, "w-one")
			if err != nil {
				t.Fatal(err)
			}
			wRow.MaxConcurrent = 1
			if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
				t.Fatal(err)
			}

			cs.h.SchedulePending(ctx)
			_ = fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

			got, err := cs.st.GetIssue(ctx, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != store.IssueStatusRunning {
				allTks, _ := cs.st.ListIssues(ctx, store.IssueFilter{ProjectID: proj.ID, Limit: 20})
				t.Fatalf("target %q status=%q, want running; all=%+v", target.Title, got.Status, allTks)
			}
		})
	}
}

func TestPlacementEpicAffinityAndFallback(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	proj, repo := createProjectAndRepo(t, cs.st, "AffinityProj", false, false)
	epic, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Epic Affinity", Priority: "P1", Status: store.IssueStatusBacklog,
	})
	if err != nil {
		t.Fatal(err)
	}
	sib1, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Sibling 1", Priority: "P1", Status: store.IssueStatusReady,
		Hints: store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sib2, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Sibling 2", Priority: "P1", Status: store.IssueStatusReady,
		Hints: store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sib1.ID, sib2.ID} {
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: id, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Connect two identical workers, each with 2 slots.
	fwA := cs.connectAgentWorker(t, "w-a", "box-a", mockAccount("mock", true))
	fwB := cs.connectAgentWorker(t, "w-b", "box-b", mockAccount("mock", true))
	for _, wid := range []string{"w-a", "w-b"} {
		wRow, err := cs.st.GetWorker(ctx, wid)
		if err != nil {
			t.Fatal(err)
		}
		wRow.MaxConcurrent = 2
		if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
			t.Fatal(err)
		}
	}

	// Lease sib1 onto w-a so w-a has 1/2 slots used and hosts the epic.
	if _, claimed, err := cs.st.ClaimIssue(ctx, sib1.ID, "w-a", "task-sib1", time.Now().UTC(), 10*time.Minute); err != nil || !claimed {
		t.Fatalf("ClaimIssue sib1: claimed=%v err=%v", claimed, err)
	}

	// 1. ExplainPlacement for sib2 with default epic_affinity=true -> picks w-a and reports affinity!
	exRes, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		ProjectID: proj.ID,
		IssueID:   sib2.ID,
		RepoPath:  "~",
		Prompt:    "work on sibling",
		Agent:     "mock",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("ExplainPlacement(default): %v", err)
	}
	if exRes.Placement == nil {
		t.Fatalf("expected PlacementExplanation")
	}
	if exRes.Placement.DispatchUnit != store.DispatchUnitEpic {
		t.Errorf("DispatchUnit = %q, want %q", exRes.Placement.DispatchUnit, store.DispatchUnitEpic)
	}
	if exRes.Placement.WorkerID != "w-a" {
		t.Fatalf("ExplainPlacement chose %q, want w-a (epic affinity); detail=%+v", exRes.Placement.WorkerID, exRes.Placement.Detail)
	}
	if exRes.Placement.EpicAffinity == nil || !exRes.Placement.EpicAffinity.Enabled || !exRes.Placement.EpicAffinity.Matched || exRes.Placement.EpicAffinity.Bonus <= 0 {
		t.Fatalf("unexpected EpicAffinity explanation: %+v", exRes.Placement.EpicAffinity)
	}
	if exRes.Placement.EpicAffinity.EpicID != epic.ID {
		t.Errorf("EpicID = %q, want %q", exRes.Placement.EpicAffinity.EpicID, epic.ID)
	}

	// 2. Disable epic_affinity on the project -> ExplainPlacement picks idle w-b (better spread) and reports disabled.
	// The work is known (it has a profile): unknown work rotates across the machines by
	// headroom, and both report the same.
	if err := cs.st.UpsertWorkProfile(ctx, store.WorkProfile{WorkKey: exRes.Placement.WorkKey, MachineClass: "linux/amd64", Runs: 3, PeakRSSMaxMB: 2000}); err != nil {
		t.Fatal(err)
	}
	affOff := false
	proj.EpicAffinity = &affOff
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	exOff, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		ProjectID: proj.ID,
		IssueID:   sib2.ID,
		RepoPath:  "~",
		Prompt:    "work on sibling",
		Agent:     "mock",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("ExplainPlacement(disabled): %v", err)
	}
	if exOff.Placement.WorkerID != "w-b" {
		t.Fatalf("with epic_affinity=false, chose %q, want idle w-b", exOff.Placement.WorkerID)
	}
	if exOff.Placement.EpicAffinity == nil || exOff.Placement.EpicAffinity.Enabled {
		t.Fatalf("expected EpicAffinity.Enabled=false, got %+v", exOff.Placement.EpicAffinity)
	}

	// 3. Re-enable epic_affinity, make w-a FULL (MaxConcurrent=1 while hosting sib1) -> falls back to idle w-b!
	affOn := true
	proj.EpicAffinity = &affOn
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	wA, _ := cs.st.GetWorker(ctx, "w-a")
	wA.MaxConcurrent = 1
	if err := cs.st.UpsertWorker(ctx, wA); err != nil {
		t.Fatal(err)
	}
	exFull, err := cs.svc.DispatchTask(ctx, DispatchRequest{
		ProjectID: proj.ID,
		IssueID:   sib2.ID,
		RepoPath:  "~",
		Prompt:    "work on sibling",
		Agent:     "mock",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("ExplainPlacement(full): %v", err)
	}
	if exFull.Placement.WorkerID != "w-b" {
		t.Fatalf("when w-a is full, chose %q, want fallback w-b", exFull.Placement.WorkerID)
	}
	if exFull.Placement.EpicAffinity == nil || !exFull.Placement.EpicAffinity.Enabled || exFull.Placement.EpicAffinity.Matched {
		t.Fatalf("expected enabled=true matched=false on fallback, got %+v", exFull.Placement.EpicAffinity)
	}
	if !strings.Contains(exFull.Placement.EpicAffinity.Reason, "fell back") {
		t.Errorf("expected fallback reason, got %q", exFull.Placement.EpicAffinity.Reason)
	}

	// 4. Actual scheduler pass with w-a full also dispatches sib2 onto w-b (utilizing idle capacity).
	proj.Autopilot = true
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	cs.h.SchedulePending(ctx)
	_ = fwB.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	_ = fwA // keep reference live
	curSib2, err := cs.st.GetIssue(ctx, sib2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if curSib2.Lease == nil || curSib2.Lease.WorkerID != "w-b" {
		t.Fatalf("sib2 lease = %+v, want worker w-b", curSib2.Lease)
	}
}

func TestDispatchPolicyRESTSettingsAndProjects(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			if err := json.MarshalWrite(&buf, body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		cs.srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. GET /api/settings returns defaults: dispatch_unit="epic", epic_affinity=true.
	rr := doJSON(http.MethodGet, "/api/settings", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/settings status=%d body=%s", rr.Code, rr.Body.String())
	}
	var sr settingsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	if sr.DispatchUnit != store.DispatchUnitEpic || !sr.EpicAffinity {
		t.Fatalf("default settings = (%q, %v), want (epic, true)", sr.DispatchUnit, sr.EpicAffinity)
	}

	// 2. PUT /api/settings rejects invalid dispatch_unit.
	rr = doJSON(http.MethodPut, "/api/settings", map[string]any{"dispatch_unit": "sprint"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid dispatch_unit status=%d, want 400", rr.Code)
	}
	rr = doJSON(http.MethodPut, "/api/settings", map[string]any{"dispatch_unit": ""})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty fleet dispatch_unit status=%d, want 400", rr.Code)
	}

	// 3. PUT /api/settings accepts valid dispatch_unit & epic_affinity.
	rr = doJSON(http.MethodPut, "/api/settings", map[string]any{"dispatch_unit": "initiative", "epic_affinity": false})
	if rr.Code != http.StatusOK {
		t.Fatalf("valid PUT /api/settings status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doJSON(http.MethodGet, "/api/settings", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &sr); err != nil {
		t.Fatal(err)
	}
	if sr.DispatchUnit != store.DispatchUnitInitiative || sr.EpicAffinity {
		t.Fatalf("updated settings = (%q, %v), want (initiative, false)", sr.DispatchUnit, sr.EpicAffinity)
	}

	// 4. POST /api/projects validates dispatch_unit and persists overrides.
	rr = doJSON(http.MethodPost, "/api/projects", map[string]any{"name": "BadProj", "dispatch_unit": "invalid"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/projects invalid dispatch_unit status=%d, want 400", rr.Code)
	}
	rr = doJSON(http.MethodPost, "/api/projects", map[string]any{
		"name":          "PolicyProj",
		"dispatch_unit": "issue",
		"epic_affinity": true,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/projects status=%d body=%s", rr.Code, rr.Body.String())
	}
	var proj store.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &proj); err != nil {
		t.Fatal(err)
	}
	if proj.DispatchUnit != store.DispatchUnitIssue || proj.EpicAffinity == nil || !*proj.EpicAffinity {
		t.Fatalf("created project policy = (%q, %v), want (issue, true)", proj.DispatchUnit, proj.EpicAffinity)
	}

	// 5. PATCH /api/projects/{id} rejects invalid dispatch_unit and updates valid values (including "" to inherit).
	rr = doJSON(http.MethodPatch, "/api/projects/"+proj.ID, map[string]any{"dispatch_unit": "bogus"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid dispatch_unit status=%d, want 400", rr.Code)
	}
	rr = doJSON(http.MethodPatch, "/api/projects/"+proj.ID, map[string]any{"dispatch_unit": "", "epic_affinity": false})
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH valid policy status=%d body=%s", rr.Code, rr.Body.String())
	}
	var updated store.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.DispatchUnit != "" || updated.EpicAffinity == nil || *updated.EpicAffinity {
		t.Fatalf("updated project policy = (%q, %v), want (\"\", false)", updated.DispatchUnit, updated.EpicAffinity)
	}
}

func TestExplainPlacementREST_RecentSiblingAttemptAffinity(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	proj, repo := createProjectAndRepo(t, cs.st, "RecentAffProj", false, false)
	proj.DispatchUnit = store.DispatchUnitInitiative
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	epic, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Epic Recent", Priority: "P1", Status: store.IssueStatusBacklog,
	})
	if err != nil {
		t.Fatal(err)
	}
	sibDone, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Done Sibling", Priority: "P1", Status: store.IssueStatusDone,
	})
	if err != nil {
		t.Fatal(err)
	}
	sibNext, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Next Sibling", Priority: "P1", Status: store.IssueStatusReady,
		Hints: store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: sibNext.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	_ = cs.connectAgentWorker(t, "w-a", "box-a", mockAccount("mock", true))
	_ = cs.connectAgentWorker(t, "w-b", "box-b", mockAccount("mock", true))
	for _, wid := range []string{"w-a", "w-b"} {
		wRow, _ := cs.st.GetWorker(ctx, wid)
		wRow.MaxConcurrent = 2
		_ = cs.st.UpsertWorker(ctx, wRow)
	}

	// Record a completed attempt for sibDone on w-b (no active lease).
	if err := cs.st.CreateTask(ctx, store.Task{
		ID:        "task-done-1",
		ProjectID: proj.ID,
		IssueID:   sibDone.ID,
		WorkerID:  "w-b",
		Agent:     "mock",
		Status:    protocol.TaskStatusCompleted,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{
		IssueID:  sibDone.ID,
		TaskID:   "task-done-1",
		WorkerID: "w-b",
		Agent:    "mock",
		Status:   store.AttemptCompleted,
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	_ = json.MarshalWrite(&buf, DispatchRequest{
		ProjectID: proj.ID,
		IssueID:   sibNext.ID,
		RepoPath:  "~",
		Prompt:    "work on sibling",
		Agent:     "mock",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/placement/explain", &buf)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	cs.srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/placement/explain status=%d body=%s", rr.Code, rr.Body.String())
	}
	var res DispatchResult
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Placement == nil {
		t.Fatalf("expected PlacementExplanation in response")
	}
	if res.Placement.WorkerID != "w-b" {
		t.Fatalf("recent sibling affinity chose %q, want w-b; detail=%+v", res.Placement.WorkerID, res.Placement.Detail)
	}
	if res.Placement.DispatchUnit != store.DispatchUnitInitiative {
		t.Errorf("DispatchUnit = %q, want initiative", res.Placement.DispatchUnit)
	}
	if res.Placement.EpicAffinity == nil || !res.Placement.EpicAffinity.Matched || res.Placement.EpicAffinity.Bonus <= 0 {
		t.Fatalf("expected matched EpicAffinity with bonus > 0, got %+v", res.Placement.EpicAffinity)
	}
}
