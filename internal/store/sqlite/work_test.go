package sqlite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestProjectsAndReposRegistry(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Project with autonomy defaults.
	proj := store.Project{
		ID:   ids.UUID(),
		Name: "Billing",
		Autonomy: store.AutonomyPolicy{
			RetryLimit:        intPtr(3),
			CrossReview:       boolPtr(true),
			EscalateOnBlocker: boolPtr(false),
			ExpandScope:       boolPtr(true),
		},
		DeliveryMode: "pr_merge",
		MergeStyle:   "squash",
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	gotP, err := st.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if gotP.Autonomy.RetryLimit == nil || *gotP.Autonomy.RetryLimit != 3 ||
		gotP.Autonomy.CrossReview == nil || !*gotP.Autonomy.CrossReview ||
		gotP.Autonomy.EscalateOnBlocker == nil || *gotP.Autonomy.EscalateOnBlocker ||
		gotP.DeliveryMode != "pr_merge" || gotP.MergeStyle != "squash" {
		t.Fatalf("unexpected project roundtrip: %+v", gotP)
	}

	gotP.Autonomy.RetryLimit = intPtr(1)
	if err := st.UpdateProject(ctx, gotP); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	gotP2, _ := st.GetProject(ctx, proj.ID)
	if *gotP2.Autonomy.RetryLimit != 1 {
		t.Fatalf("UpdateProject did not persist: %+v", gotP2)
	}

	// Default project cannot be deleted.
	if err := st.DeleteProject(ctx, store.DefaultProjectID); !errors.Is(err, store.ErrProtectedDefault) {
		t.Fatalf("DeleteProject(default) = %v, want ErrProtectedDefault", err)
	}

	// Repos keyed by remote_url per project.
	r1 := store.Repo{
		ID:            ids.UUID(),
		ProjectIDs:    []string{proj.ID},
		Name:          "api",
		RemoteURL:     "https://github.com/acme/api.git",
		DefaultBranch: "main",
		Pipeline:      "[[step]]\nname = \"test\"\nrun = \"go test ./pkg/...\"\n",
		DeliveryMode:  "direct",
		MergeStyle:    "rebase",
	}
	if err := st.CreateRepo(ctx, r1); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	// Duplicate remote_url in same project must fail.
	if err := st.CreateRepo(ctx, store.Repo{
		ProjectIDs: []string{proj.ID},
		Name:       "api-dup",
		RemoteURL:  "https://github.com/acme/api.git",
	}); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate remote_url err = %v, want ErrDuplicate", err)
	}
	// Same remote_url in another project is allowed.
	if err := st.CreateRepo(ctx, store.Repo{
		ProjectIDs: []string{store.DefaultProjectID},
		Name:       "api",
		RemoteURL:  "https://github.com/acme/api.git",
	}); err != nil {
		t.Fatalf("same remote_url in different project failed: %v", err)
	}
	// Missing remote_url is rejected.
	if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "bad"}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("empty remote_url err = %v, want ErrInvalidWork", err)
	}

	gotR, err := st.GetRepo(ctx, r1.ID)
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if gotR.DefaultBranch != "main" || gotR.Pipeline != r1.Pipeline || gotR.RemoteURL != r1.RemoteURL {
		t.Fatalf("unexpected repo roundtrip: %+v", gotR)
	}

	gotR.DefaultBranch = "trunk"
	gotR.Pipeline = ""
	if err := st.UpdateRepo(ctx, gotR); err != nil {
		t.Fatalf("UpdateRepo: %v", err)
	}
	gotR2, _ := st.GetRepo(ctx, r1.ID)
	if gotR2.DefaultBranch != "trunk" || gotR2.Pipeline != "" {
		t.Fatalf("UpdateRepo did not persist: %+v", gotR2)
	}

	// Deleting a project re-homes tasks to DefaultProjectID and clears repo_id.
	if err := st.CreateTask(ctx, store.Task{
		ID:        "t-rehome",
		ProjectID: proj.ID,
		RepoID:    r1.ID,
		Agent:     "claude",
		Workdir:   "/work/api",
		Prompt:    "hi",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	gotT, err := st.GetTask(ctx, "t-rehome")
	if err != nil {
		t.Fatal(err)
	}
	if gotT.ProjectID != store.DefaultProjectID || gotT.RepoID != "" {
		t.Fatalf("task not rehomed on project delete: %+v", gotT)
	}
}

func TestIssuesCRUDAndHierarchyValidation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	projA := store.Project{ID: ids.UUID(), Name: "ProjA"}
	projB := store.Project{ID: ids.UUID(), Name: "ProjB"}
	if err := st.CreateProject(ctx, projA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, projB); err != nil {
		t.Fatal(err)
	}

	// Create initiative -> epic -> feature -> bug (sub-issue).
	initT, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		Kind:      store.IssueKindInitiative,
		Title:     "Autopilot",
		Priority:  "P0",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatalf("create initiative: %v", err)
	}
	if !ids.IsUUIDv7(initT.ID) || !ids.Valid(ids.Issue, initT.SID) {
		t.Fatalf("bad issue ids: %s / %s", initT.ID, initT.SID)
	}

	epicT, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  initT.ID,
		Kind:      store.IssueKindEpic,
		Title:     "Work model",
		Priority:  "P1",
	})
	if err != nil {
		t.Fatalf("create epic under initiative: %v", err)
	}
	if epicT.Status != store.IssueStatusBacklog {
		t.Fatalf("default status = %q, want backlog", epicT.Status)
	}

	featT, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  epicT.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Schema and store",
		Body:      "Implement work model tables",
		Acceptance: []store.AcceptanceItem{
			{Text: "Schema compiles", Done: true},
			{Text: "Tests pass", Done: false},
		},
		Labels:    []string{"backend", "sqlite"},
		Priority:  "P1",
		Status:    store.IssueStatusRunning,
		VerifyCmd: "go test ./internal/store/...",
		Hints: store.IssueHints{
			Agent:    "claude",
			Model:    "opus",
			OS:       "darwin",
			GPU:      true,
			MinRAMGB: 16,
			Tools:    []string{"go", "git"},
		},
		Autonomy: store.AutonomyPolicy{
			RetryLimit:  intPtr(2),
			CrossReview: boolPtr(true),
		},
	})
	if err != nil {
		t.Fatalf("create feature under epic: %v", err)
	}

	gotFeat, err := st.GetIssue(ctx, featT.ID)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if len(gotFeat.Acceptance) != 2 || !gotFeat.Acceptance[0].Done || gotFeat.Acceptance[1].Done ||
		len(gotFeat.Labels) != 2 || gotFeat.Hints.Agent != "claude" || !gotFeat.Hints.GPU ||
		gotFeat.Autonomy.RetryLimit == nil || *gotFeat.Autonomy.RetryLimit != 2 {
		t.Fatalf("issue roundtrip mismatch: %+v", gotFeat)
	}

	// Sub-issue under feature is allowed by ka rules.
	subBug, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  featT.ID,
		Kind:      store.IssueKindBug,
		Title:     "Fix edge case",
	})
	if err != nil {
		t.Fatalf("create bug under feature: %v", err)
	}

	// Invalid hierarchy cases (ka spec §4.5):
	// 1. Initiative cannot have any parent.
	if _, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  epicT.ID,
		Kind:      store.IssueKindInitiative,
		Title:     "Bad initiative",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("initiative with parent err = %v, want ErrInvalidWork", err)
	}
	// 2. Epic cannot have an epic parent.
	if _, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  epicT.ID,
		Kind:      store.IssueKindEpic,
		Title:     "Nested epic",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("epic under epic err = %v, want ErrInvalidWork", err)
	}
	// 3. Epic cannot have a feature parent.
	if _, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projA.ID,
		ParentID:  featT.ID,
		Kind:      store.IssueKindEpic,
		Title:     "Epic under feature",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("epic under feature err = %v, want ErrInvalidWork", err)
	}
	// 4. Cross-project parent is rejected.
	if _, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: projB.ID,
		ParentID:  epicT.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Cross project",
	}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("cross-project parent err = %v, want ErrInvalidWork", err)
	}
	// 5. Demoting initiative to feature while it has an epic child must fail.
	badDemote := initT
	badDemote.Kind = store.IssueKindFeature
	if _, err := st.UpdateIssue(ctx, badDemote); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("demoting initiative with epic child err = %v, want ErrInvalidWork", err)
	}
	// 6. Parent cycle (setting featT's parent to subBug) must fail with ErrCycle.
	cycFeat := featT
	cycFeat.ParentID = subBug.ID
	if _, err := st.UpdateIssue(ctx, cycFeat); !errors.Is(err, store.ErrCycle) {
		t.Fatalf("parent cycle err = %v, want ErrCycle", err)
	}

	// ListIssues filtering.
	byParent, err := st.ListIssues(ctx, store.IssueFilter{ProjectID: projA.ID, ParentID: epicT.ID})
	if err != nil || len(byParent) != 1 || byParent[0].ID != featT.ID {
		t.Fatalf("ListIssues(parent) = %+v, %v", byParent, err)
	}
	byStatus, err := st.ListIssues(ctx, store.IssueFilter{ProjectID: projA.ID, Status: store.IssueStatusRunning})
	if err != nil || len(byStatus) != 1 || byStatus[0].ID != featT.ID {
		t.Fatalf("ListIssues(status) = %+v, %v", byStatus, err)
	}
	roots, err := st.ListIssues(ctx, store.IssueFilter{ProjectID: projA.ID, RootOnly: true})
	if err != nil || len(roots) != 1 || roots[0].ID != initT.ID {
		t.Fatalf("ListIssues(RootOnly) = %+v, %v", roots, err)
	}
}

func TestIssueEdgesCycleRejection(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	mk := func(title string) store.Issue {
		t.Helper()
		tk, err := st.CreateIssue(ctx, store.Issue{
			ProjectID: store.DefaultProjectID,
			Kind:      store.IssueKindFeature,
			Title:     title,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	a, b, c, d := mk("A"), mk("B"), mk("C"), mk("D")

	// Self-loop rejected.
	if err := st.AddIssueEdge(ctx, a.ID, a.ID); !errors.Is(err, store.ErrCycle) {
		t.Fatalf("self-loop err = %v, want ErrCycle", err)
	}

	// A blocked_by B, B blocked_by C.
	if err := st.AddIssueEdge(ctx, a.ID, b.ID); err != nil {
		t.Fatalf("A->B: %v", err)
	}
	if err := st.AddIssueEdge(ctx, b.ID, c.ID); err != nil {
		t.Fatalf("B->C: %v", err)
	}
	// Direct 2-node cycle B blocked_by A rejected.
	if err := st.AddIssueEdge(ctx, b.ID, a.ID); !errors.Is(err, store.ErrCycle) {
		t.Fatalf("2-node cycle err = %v, want ErrCycle", err)
	}
	// Transitive 3-node cycle C blocked_by A rejected.
	if err := st.AddIssueEdge(ctx, c.ID, a.ID); !errors.Is(err, store.ErrCycle) {
		t.Fatalf("3-node cycle err = %v, want ErrCycle", err)
	}
	// Diamond DAG allowed: A blocked_by D, D blocked_by C.
	if err := st.AddIssueEdge(ctx, a.ID, d.ID); err != nil {
		t.Fatalf("A->D: %v", err)
	}
	if err := st.AddIssueEdge(ctx, d.ID, c.ID); err != nil {
		t.Fatalf("D->C: %v", err)
	}

	edges, err := st.ListIssueEdges(ctx, a.ID)
	if err != nil || len(edges) != 2 {
		t.Fatalf("ListIssueEdges(A) = %+v, %v", edges, err)
	}
	blocking, err := st.ListIssueBlocking(ctx, c.ID)
	if err != nil || len(blocking) != 2 {
		t.Fatalf("ListIssueBlocking(C) = %+v, %v", blocking, err)
	}

	// Removing B->C breaks the chain so C->A becomes valid.
	if err := st.RemoveIssueEdge(ctx, b.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveIssueEdge(ctx, d.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.AddIssueEdge(ctx, c.ID, a.ID); err != nil {
		t.Fatalf("C->A after removing chain failed: %v", err)
	}
}

func TestIssueRepoBindingsAndExternalRefs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	otherProj := store.Project{ID: ids.UUID(), Name: "Other"}
	if err := st.CreateProject(ctx, otherProj); err != nil {
		t.Fatal(err)
	}
	repo1 := store.Repo{ID: ids.UUID(), ProjectIDs: []string{store.DefaultProjectID}, Name: "api", RemoteURL: "https://github.com/org/api.git"}
	repoOther := store.Repo{ID: ids.UUID(), ProjectIDs: []string{otherProj.ID}, Name: "other", RemoteURL: "https://github.com/org/other.git"}
	if err := st.CreateRepo(ctx, repo1); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRepo(ctx, repoOther); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Bind me"})
	if err != nil {
		t.Fatal(err)
	}

	// Cross-project repo binding rejected.
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoOther.ID}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("cross-project binding err = %v, want ErrInvalidWork", err)
	}

	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{
		IssueID:      tk.ID,
		RepoID:       repo1.ID,
		BaseBranch:   "main",
		TargetBranch: "feat/bind",
	}); err != nil {
		t.Fatalf("PutIssueRepoBinding: %v", err)
	}
	// Upsert updates branches.
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{
		IssueID:      tk.ID,
		RepoID:       repo1.ID,
		BaseBranch:   "develop",
		TargetBranch: "feat/bind-v2",
	}); err != nil {
		t.Fatal(err)
	}
	bindings, err := st.ListIssueRepoBindings(ctx, tk.ID)
	if err != nil || len(bindings) != 1 || bindings[0].BaseBranch != "develop" || bindings[0].TargetBranch != "feat/bind-v2" {
		t.Fatalf("ListIssueRepoBindings = %+v, %v", bindings, err)
	}
	if err := st.RemoveIssueRepoBinding(ctx, tk.ID, repo1.ID); err != nil {
		t.Fatal(err)
	}

	// External refs.
	if err := st.PutExternalRef(ctx, store.ExternalRef{
		IssueID:    tk.ID,
		Tracker:    "ka",
		ExternalID: "SYR-Y03N8",
		URL:        "https://example.com/SYR-Y03N8",
		Version:    "v1",
	}); err != nil {
		t.Fatalf("PutExternalRef: %v", err)
	}
	refs, err := st.ListExternalRefs(ctx, tk.ID)
	if err != nil || len(refs) != 1 || refs[0].ExternalID != "SYR-Y03N8" || refs[0].Version != "v1" {
		t.Fatalf("ListExternalRefs = %+v, %v", refs, err)
	}
	if err := st.RemoveExternalRef(ctx, tk.ID, "ka", "SYR-Y03N8"); err != nil {
		t.Fatal(err)
	}
}

func TestIssueRollupsComputed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	initT, err := st.CreateIssue(ctx, store.Issue{Kind: store.IssueKindInitiative, Title: "Init"})
	if err != nil {
		t.Fatal(err)
	}
	epic1, err := st.CreateIssue(ctx, store.Issue{ParentID: initT.ID, Kind: store.IssueKindEpic, Title: "Epic 1"})
	if err != nil {
		t.Fatal(err)
	}
	epic2, err := st.CreateIssue(ctx, store.Issue{ParentID: initT.ID, Kind: store.IssueKindEpic, Title: "Epic 2"})
	if err != nil {
		t.Fatal(err)
	}

	// Under epic1: 1 done, 1 running, 1 ready blocked by running.
	tDone, _ := st.CreateIssue(ctx, store.Issue{ParentID: epic1.ID, Kind: store.IssueKindFeature, Title: "Done", Status: store.IssueStatusDone})
	tRun, _ := st.CreateIssue(ctx, store.Issue{ParentID: epic1.ID, Kind: store.IssueKindFeature, Title: "Running", Status: store.IssueStatusRunning})
	tBlockedByEdge, _ := st.CreateIssue(ctx, store.Issue{ParentID: epic1.ID, Kind: store.IssueKindFeature, Title: "Blocked", Status: store.IssueStatusReady})
	if err := st.AddIssueEdge(ctx, tBlockedByEdge.ID, tRun.ID); err != nil {
		t.Fatal(err)
	}
	// Under epic2: 1 awaiting_decision (counts as blocked), 1 ready blocked by tDone (NOT blocked since blocker is done).
	_, _ = st.CreateIssue(ctx, store.Issue{ParentID: epic2.ID, Kind: store.IssueKindBug, Title: "Needs human", Status: store.IssueStatusAwaitingDecision})
	tUnblocked, _ := st.CreateIssue(ctx, store.Issue{ParentID: epic2.ID, Kind: store.IssueKindChore, Title: "Ready", Status: store.IssueStatusReady})
	if err := st.AddIssueEdge(ctx, tUnblocked.ID, tDone.ID); err != nil {
		t.Fatal(err)
	}

	rEpic1, err := st.GetIssueRollup(ctx, epic1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rEpic1.Total != 3 || rEpic1.Done != 1 || rEpic1.Running != 1 || rEpic1.Blocked != 1 {
		t.Fatalf("epic1 rollup = %+v, want total=3 done=1 running=1 blocked=1", rEpic1)
	}

	rEpic2, err := st.GetIssueRollup(ctx, epic2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rEpic2.Total != 2 || rEpic2.Done != 0 || rEpic2.Running != 0 || rEpic2.Blocked != 1 {
		t.Fatalf("epic2 rollup = %+v, want total=2 done=0 running=0 blocked=1", rEpic2)
	}

	// Initiative rolls up all non-container descendants across both epics (5 total, not 7).
	rInit, err := st.GetIssueRollup(ctx, initT.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rInit.Total != 5 || rInit.Done != 1 || rInit.Running != 1 || rInit.Blocked != 2 {
		t.Fatalf("initiative rollup = %+v, want total=5 done=1 running=1 blocked=2", rInit)
	}

	// Complete tRun -> tBlockedByEdge is no longer blocked, done becomes 2, running becomes 0.
	tRun.Status = store.IssueStatusDone
	if _, err := st.UpdateIssue(ctx, tRun); err != nil {
		t.Fatal(err)
	}
	rInitAfter, err := st.GetIssueRollup(ctx, initT.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rInitAfter.Total != 5 || rInitAfter.Done != 2 || rInitAfter.Running != 0 || rInitAfter.Blocked != 1 {
		t.Fatalf("initiative rollup after completion = %+v, want total=5 done=2 running=0 blocked=1", rInitAfter)
	}
}

// Two spellings of one remote registered at once make one repo linked to both
// projects: the unique index is on the normalized remote, not the raw URL.
func TestCreateRepoConcurrentSpellingsMakeOneRepo(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	spellings := []string{
		"https://github.com/acme/api.git",
		"git@github.com:acme/api.git",
		"https://GitHub.com/acme/api",
		"ssh://git@github.com/acme/api.git",
	}
	var pids []string
	for i := range spellings {
		if err := st.CreateProject(ctx, store.Project{Name: fmt.Sprintf("P%d", i)}); err != nil {
			t.Fatal(err)
		}
		projs, err := st.ListProjects(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, projs[len(projs)-1].ID)
	}
	var wg sync.WaitGroup
	errs := make([]error, len(spellings))
	for i, u := range spellings {
		wg.Go(func() {
			errs[i] = st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{pids[i]}, Name: "api", RemoteURL: u})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("CreateRepo(%q): %v", spellings[i], err)
		}
	}
	repos, err := st.ListRepos(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || len(repos[0].ProjectIDs) != len(spellings) {
		t.Fatalf("repos = %+v, want one repo in %d projects", repos, len(spellings))
	}
}
