package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"testing"
	"time"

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
	repoA := store.Repo{ID: ids.UUID(), ProjectID: projA.ID, Name: "repo-a", RemoteURL: "https://github.com/acme/a.git"}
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

func TestMigration022UpgradeBackfillAndDedupe(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		t.Fatal(err)
	}

	// Apply migrations 001..021 manually (everything before 022).
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL, checksum TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var pre []string
	for _, e := range entries {
		if !e.IsDir() && e.Name() < "022_" {
			pre = append(pre, e.Name())
		}
	}
	sort.Strings(pre)
	for _, name := range pre {
		content, err := fs.ReadFile(migrationsFS, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(content)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		sum := sha256.Sum256(content)
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations (name, applied_at, checksum) VALUES (?, ?, ?)`,
			name, formatTime(time.Now().UTC()), hex.EncodeToString(sum[:])); err != nil {
			t.Fatal(err)
		}
	}

	now := formatTime(time.Now().UTC())
	later := formatTime(time.Now().UTC().Add(time.Second))
	// Seed old 'Default' project, a user-created 'Ad-hoc' collision, and two 'Billing'/'billing' duplicates.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO projects (id, sid, name, is_default, created_at) VALUES
			(?, ?, 'Default', 1, ?),
			('p-adhoc-dup', 'p-addup', 'Ad-hoc', 0, ?),
			('p-bill-1', 'p-bill1', 'Billing', 0, ?),
			('p-bill-2', 'p-bill2', 'billing', 0, ?)
	`, store.DefaultProjectID, ids.DefaultProjectSID, now, later, now, later); err != nil {
		t.Fatal(err)
	}
	// Seed a ticket and task in p-bill-1, and three chat_sessions.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tickets (id, sid, project_id, kind, title, created_at, updated_at)
		VALUES ('tk-1', 'tk-11111', 'p-bill-1', 'feature', 'T1', ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tasks (id, sid, project_id, agent, workdir, prompt, status, created_at)
		VALUES ('t-1', 't-11111', 'p-bill-1', 'claude', '/tmp', 'hi', 'completed', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO chat_sessions (id, sid, title, provider, model, ticket_id, task_id, created_at, updated_at) VALUES
			('c-ticket', 'c-tk111', 'From ticket', '', '', 'tk-1', '', ?, ?),
			('c-task',   'c-ta111', 'From task',   '', '', '', 't-1', ?, ?),
			('c-adhoc',  'c-ad111', 'Standalone',  '', '', '', '', ?, ?)
	`, now, now, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Now Open() runs migration 022.
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open after pre-022 DB: %v", err)
	}
	defer st.Close()

	pDef, err := st.GetProject(ctx, store.DefaultProjectID)
	if err != nil || pDef.Name != "Ad-hoc" {
		t.Fatalf("default project = %+v, %v; want Ad-hoc", pDef, err)
	}
	pAdDup, err := st.GetProject(ctx, "p-adhoc-dup")
	if err != nil || pAdDup.Name != "Ad-hoc (p-addup)" {
		t.Fatalf("deduped Ad-hoc project = %+v, %v", pAdDup, err)
	}
	pBill1, _ := st.GetProject(ctx, "p-bill-1")
	pBill2, _ := st.GetProject(ctx, "p-bill-2")
	if pBill1.Name != "Billing" || pBill2.Name != "billing (p-bill2)" {
		t.Fatalf("billing projects = %q / %q", pBill1.Name, pBill2.Name)
	}

	cTk, err := st.GetChatSession(ctx, "c-ticket")
	if err != nil || cTk.ProjectID != "p-bill-1" {
		t.Fatalf("c-ticket = %+v, %v; want project_id=p-bill-1", cTk, err)
	}
	cTa, err := st.GetChatSession(ctx, "c-task")
	if err != nil || cTa.ProjectID != "p-bill-1" {
		t.Fatalf("c-task = %+v, %v; want project_id=p-bill-1", cTa, err)
	}
	cAd, err := st.GetChatSession(ctx, "c-adhoc")
	if err != nil || cAd.ProjectID != store.DefaultProjectID {
		t.Fatalf("c-adhoc = %+v, %v; want project_id=%s", cAd, err, store.DefaultProjectID)
	}
}
