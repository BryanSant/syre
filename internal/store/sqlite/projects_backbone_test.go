package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

func TestDefaultProjectNamedAdHocAndProtected(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	p, err := st.GetProject(ctx, store.DefaultProjectID)
	if err != nil {
		t.Fatalf("GetProject(default): %v", err)
	}
	if p.Name != "Ad-hoc" || !p.IsDefault || p.SID != ids.DefaultProjectSID {
		t.Fatalf("default project = %+v, want name=Ad-hoc is_default=true sid=%s", p, ids.DefaultProjectSID)
	}
	if err := st.DeleteProject(ctx, store.DefaultProjectID); !errors.Is(err, store.ErrProtectedDefault) {
		t.Fatalf("DeleteProject(default) = %v, want ErrProtectedDefault", err)
	}
}

func TestProjectNameCaseInsensitiveUniqueness(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Cannot collide with built-in Ad-hoc (any case).
	if err := st.CreateProject(ctx, store.Project{Name: "ad-hoc"}); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("CreateProject(ad-hoc) = %v, want ErrDuplicate", err)
	}

	p1 := store.Project{ID: ids.UUID(), Name: "Platform"}
	if err := st.CreateProject(ctx, p1); err != nil {
		t.Fatalf("CreateProject(Platform): %v", err)
	}
	if err := st.CreateProject(ctx, store.Project{Name: "platform"}); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("CreateProject(platform) = %v, want ErrDuplicate", err)
	}
	if err := st.CreateProject(ctx, store.Project{Name: "PLATFORM"}); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("CreateProject(PLATFORM) = %v, want ErrDuplicate", err)
	}

	p2 := store.Project{ID: ids.UUID(), Name: "Billing"}
	if err := st.CreateProject(ctx, p2); err != nil {
		t.Fatalf("CreateProject(Billing): %v", err)
	}
	// Renaming p2 to collide with p1 fails with ErrDuplicate.
	p2Got, err := st.GetProject(ctx, p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	p2Got.Name = "pLaTfOrM"
	if err := st.UpdateProject(ctx, p2Got); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("UpdateProject(duplicate) = %v, want ErrDuplicate", err)
	}
	// Changing only case on the same project succeeds.
	p1Got, err := st.GetProject(ctx, p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	p1Got.Name = "PLATFORM"
	if err := st.UpdateProject(ctx, p1Got); err != nil {
		t.Fatalf("UpdateProject(same project case change): %v", err)
	}
}

func TestChatSessionProjectIDAndDeleteProjectRehome(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	proj := store.Project{ID: ids.UUID(), Name: "Core"}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}

	// Empty ProjectID defaults to Ad-hoc.
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c-def", Title: "Default chat"}); err != nil {
		t.Fatal(err)
	}
	gotDef, err := st.GetChatSession(ctx, "c-def")
	if err != nil {
		t.Fatal(err)
	}
	if gotDef.ProjectID != store.DefaultProjectID {
		t.Fatalf("default chat project_id = %q, want %q", gotDef.ProjectID, store.DefaultProjectID)
	}

	// Explicit ProjectID persists and can be updated.
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c-proj", Title: "Core chat", ProjectID: proj.ID}); err != nil {
		t.Fatal(err)
	}
	gotProj, err := st.GetChatSession(ctx, "c-proj")
	if err != nil {
		t.Fatal(err)
	}
	if gotProj.ProjectID != proj.ID {
		t.Fatalf("core chat project_id = %q, want %q", gotProj.ProjectID, proj.ID)
	}

	// Deleting the project re-homes its chats to Ad-hoc.
	if err := st.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}
	rehomed, err := st.GetChatSession(ctx, "c-proj")
	if err != nil {
		t.Fatal(err)
	}
	if rehomed.ProjectID != store.DefaultProjectID {
		t.Fatalf("rehomed chat project_id = %q, want %q", rehomed.ProjectID, store.DefaultProjectID)
	}
}

func TestMoveTicketAcrossProjectsSubtreeAndBindings(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	projA := store.Project{ID: ids.UUID(), Name: "Alpha"}
	projB := store.Project{ID: ids.UUID(), Name: "Beta"}
	if err := st.CreateProject(ctx, projA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, projB); err != nil {
		t.Fatal(err)
	}
	repoA := store.Repo{ID: ids.UUID(), ProjectIDs: []string{projA.ID}, Name: "repo-a", RemoteURL: "https://github.com/acme/a.git"}
	if err := st.CreateRepo(ctx, repoA); err != nil {
		t.Fatal(err)
	}

	// Build initiative -> epic -> feature -> bug in projA, with repoA bindings.
	initT, err := st.CreateTicket(ctx, store.Ticket{ProjectID: projA.ID, Kind: store.TicketKindInitiative, Title: "Init"})
	if err != nil {
		t.Fatal(err)
	}
	epicT, err := st.CreateTicket(ctx, store.Ticket{ProjectID: projA.ID, ParentID: initT.ID, Kind: store.TicketKindEpic, Title: "Epic"})
	if err != nil {
		t.Fatal(err)
	}
	featT, err := st.CreateTicket(ctx, store.Ticket{ProjectID: projA.ID, ParentID: epicT.ID, Kind: store.TicketKindFeature, Title: "Feature"})
	if err != nil {
		t.Fatal(err)
	}
	bugT, err := st.CreateTicket(ctx, store.Ticket{ProjectID: projA.ID, ParentID: featT.ID, Kind: store.TicketKindBug, Title: "Sub-bug"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tkID := range []string{epicT.ID, featT.ID, bugT.ID} {
		if err := st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tkID, RepoID: repoA.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Moving to a nonexistent project fails with ErrNotFound.
	badMove := featT
	badMove.ProjectID = ids.UUID()
	if _, err := st.UpdateTicket(ctx, badMove); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("move to nonexistent project = %v, want ErrNotFound", err)
	}

	// Moving epicT to projB without changing ParentID detaches from initT (still in projA),
	// moves epicT + featT + bugT to projB, and clears their repoA bindings.
	moveEpic := epicT
	moveEpic.ProjectID = projB.ID
	updatedEpic, err := st.UpdateTicket(ctx, moveEpic)
	if err != nil {
		t.Fatalf("move epic across projects: %v", err)
	}
	if updatedEpic.ProjectID != projB.ID || updatedEpic.ParentID != "" {
		t.Fatalf("moved epic = %+v, want project=%s parent=''", updatedEpic, projB.ID)
	}
	// initT stayed in projA.
	gotInit, _ := st.GetTicket(ctx, initT.ID)
	if gotInit.ProjectID != projA.ID {
		t.Fatalf("initiative moved unexpectedly: %+v", gotInit)
	}
	// featT and bugT moved to projB and kept their parent links within the subtree.
	gotFeat, _ := st.GetTicket(ctx, featT.ID)
	gotBug, _ := st.GetTicket(ctx, bugT.ID)
	if gotFeat.ProjectID != projB.ID || gotFeat.ParentID != epicT.ID {
		t.Fatalf("moved feature = %+v", gotFeat)
	}
	if gotBug.ProjectID != projB.ID || gotBug.ParentID != featT.ID {
		t.Fatalf("moved bug = %+v", gotBug)
	}
	// Repo bindings from projA were cleared across the entire moved subtree.
	for _, tkID := range []string{epicT.ID, featT.ID, bugT.ID} {
		bindings, err := st.ListTicketRepoBindings(ctx, tkID)
		if err != nil {
			t.Fatal(err)
		}
		if len(bindings) != 0 {
			t.Fatalf("ticket %s still has stale repo bindings after move: %+v", tkID, bindings)
		}
	}

	// Explicitly reparenting into a parent in the old project while moving fails.
	badReparent := gotBug
	badReparent.ProjectID = projB.ID
	badReparent.ParentID = initT.ID // in projA
	if _, err := st.UpdateTicket(ctx, badReparent); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("explicit cross-project parent = %v, want ErrInvalidWork", err)
	}
}

func TestProjectReposM2MAndDeleteProject(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	pA := store.Project{ID: ids.UUID(), Name: "Alpha"}
	pB := store.Project{ID: ids.UUID(), Name: "Beta"}
	if err := st.CreateProject(ctx, pA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateProject(ctx, pB); err != nil {
		t.Fatal(err)
	}

	shared := store.Repo{ID: ids.UUID(), ProjectIDs: []string{pA.ID}, Name: "shared", RemoteURL: "https://github.com/acme/shared.git"}
	excl := store.Repo{ID: ids.UUID(), ProjectIDs: []string{pA.ID}, Name: "alpha-only", RemoteURL: "https://github.com/acme/alpha-only.git"}
	if err := st.CreateRepo(ctx, shared); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRepo(ctx, excl); err != nil {
		t.Fatal(err)
	}

	// Link shared repo to pB.
	if err := st.LinkRepoToProject(ctx, pB.ID, shared.ID); err != nil {
		t.Fatalf("LinkRepoToProject: %v", err)
	}
	got, err := st.GetRepo(ctx, shared.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ProjectIDs) != 2 || !got.HasProject(pA.ID) || !got.HasProject(pB.ID) {
		t.Fatalf("shared repo ProjectIDs = %v, want [%s %s]", got.ProjectIDs, pA.ID, pB.ID)
	}
	if _, ok := got.UnambiguousProjectID(); ok {
		t.Fatalf("shared repo should be ambiguous across 2 non-default projects")
	}

	// ListProjectRepos returns shared under both projects.
	reposB, err := st.ListProjectRepos(ctx, pB.ID)
	if err != nil || len(reposB) != 1 || reposB[0].ID != shared.ID {
		t.Fatalf("ListProjectRepos(pB) = %+v, err=%v", reposB, err)
	}

	// Ticket in pB can bind to shared repo, but not to alpha-only.
	tkB, err := st.CreateTicket(ctx, store.Ticket{ProjectID: pB.ID, Kind: store.TicketKindFeature, Title: "B feat"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tkB.ID, RepoID: shared.ID}); err != nil {
		t.Fatalf("PutTicketRepoBinding(shared in pB): %v", err)
	}
	if err := st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tkB.ID, RepoID: excl.ID}); !errors.Is(err, store.ErrInvalidWork) {
		t.Fatalf("PutTicketRepoBinding(excl in pB) = %v, want ErrInvalidWork", err)
	}

	// Deleting pA removes alpha-only, but keeps shared linked to pB.
	if err := st.DeleteProject(ctx, pA.ID); err != nil {
		t.Fatalf("DeleteProject(pA): %v", err)
	}
	if _, err := st.GetRepo(ctx, excl.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("alpha-only after DeleteProject(pA) = %v, want ErrNotFound", err)
	}
	gotAfterDel, err := st.GetRepo(ctx, shared.ID)
	if err != nil {
		t.Fatalf("shared repo disappeared after DeleteProject(pA): %v", err)
	}
	if len(gotAfterDel.ProjectIDs) != 1 || gotAfterDel.ProjectIDs[0] != pB.ID {
		t.Fatalf("shared repo after DeleteProject(pA) = %+v, want only %s", gotAfterDel, pB.ID)
	}
	if pid, ok := gotAfterDel.UnambiguousProjectID(); !ok || pid != pB.ID {
		t.Fatalf("UnambiguousProjectID after unlink = (%q, %v), want (%q, true)", pid, ok, pB.ID)
	}

	// Unlinking shared from its last project (pB) deletes the repo row.
	deleted, err := st.UnlinkRepoFromProject(ctx, pB.ID, shared.ID)
	if err != nil || !deleted {
		t.Fatalf("UnlinkRepoFromProject(last) = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, err := st.GetRepo(ctx, shared.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetRepo after final unlink = %v, want ErrNotFound", err)
	}
}
