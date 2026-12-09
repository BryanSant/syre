package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// The schema is one file, edited in place. A second file in migrations/ would be an
// upgrade path, which Syre does not have.
func TestSchemaIsOneFile(t *testing.T) {
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != schemaFile {
		t.Fatalf("migrations/ holds %v; want only %s: edit the schema in place, never add an upgrade file", names, schemaFile)
	}
}

// The checksum is taken over the embedded file's bytes, so the file must be LF on every
// checkout (.gitattributes: *.sql text eol=lf). A CRLF copy would build a syre whose
// checksum differs from every release's: it would refuse every database and update.
func TestSchemaHasNoCarriageReturn(t *testing.T) {
	if i := strings.IndexByte(schemaSQL, '\r'); i >= 0 {
		line := strings.Count(schemaSQL[:i], "\n") + 1
		t.Fatalf("migrations/%s has a carriage return on line %d: the schema must be LF only "+
			"(check .gitattributes and core.autocrlf, then check the file out again)", schemaFile, line)
	}
}

// A database made by a different build (another schema checksum, another recorded file
// set, or no schema record) is refused and left exactly as it was.
func TestOpenRefusesOtherSchemaUntouched(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]string{
		"different checksum":  `UPDATE schema_migrations SET checksum = 'deadbeef'`,
		"extra recorded file": `INSERT INTO schema_migrations VALUES ('002_extra.sql', '2026-01-01T00:00:00Z', 'x')`,
		"other recorded file": `UPDATE schema_migrations SET name = '001_init.sql'`,
		"no schema record":    `DROP TABLE schema_migrations`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "other.db")
			st, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SetSettings(ctx, map[string]string{"k": "v"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.ExecContext(ctx, setup); err != nil {
				t.Fatal(err)
			}
			before := dumpDB(t, st.db)
			_ = st.Close()

			_, err = Open(ctx, path)
			if !errors.Is(err, ErrIncompatibleSchema) {
				t.Fatalf("Open(other db) err = %v, want ErrIncompatibleSchema", err)
			}
			if !strings.Contains(err.Error(), "syre setup") {
				t.Fatalf("refusal %q does not name the remedy", err)
			}

			db, err := sql.Open("sqlite", buildDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if after := dumpDB(t, db); after != before {
				t.Fatalf("refused database changed:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// dumpDB renders the schema, the schema record and the settings of db as text.
func dumpDB(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT type || ' ' || name || ' ' || COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`,
		`SELECT name || ' ' || checksum FROM schema_migrations ORDER BY name`,
		`SELECT key || '=' || value FROM settings ORDER BY key`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			fmt.Fprintf(&b, "%s: %v\n", q, err)
			continue
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			b.WriteString(s + "\n")
		}
		_ = rows.Close()
	}
	return b.String()
}

func TestReopenCurrentSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "k.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	st, err = Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = st.Close()
}

func TestNewSIDAndDefaults(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	projects, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].ID != store.DefaultProjectID || projects[0].SID != ids.DefaultProjectSID {
		t.Fatalf("defaults = %+v", projects)
	}
	for kind := range idTables {
		sid, err := st.NewSID(ctx, kind)
		if err != nil || !ids.Valid(kind, sid) {
			t.Fatalf("NewSID(%s) = %q, %v", kind, sid, err)
		}
	}
	if _, err := st.NewSID(ctx, "NOPE"); err == nil {
		t.Fatal("NewSID(unknown kind) succeeded")
	}
}

// Every Create* mints a UUIDv7 id and a valid sid of its kind when both are empty, and
// ResolveID finds the record by either.
func TestCreateMintsIDAndSIDAndResolvesBoth(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if err := st.UpsertWorker(ctx, store.Worker{ID: ids.UUID(), Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	workers, _ := st.ListWorkers(ctx)
	w := workers[0]
	if err := st.CreateProject(ctx, store.Project{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	ps, _ := st.ListProjects(ctx)
	p := ps[len(ps)-1]
	if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{p.ID}, Name: "r", RemoteURL: "https://github.com/org/r.git"}); err != nil {
		t.Fatal(err)
	}
	rs, _ := st.ListRepos(ctx, p.ID)
	r := rs[0]
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: p.ID, Kind: store.IssueKindFeature, Title: "ship it"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctx, store.Task{WorkerID: w.ID, Agent: "claude", Workdir: "/r", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	ts, _ := st.ListTasks(ctx, "", "", 1)
	task := ts[0]
	if err := st.CreateChatSession(ctx, store.ChatSession{Title: "c", Provider: "claude", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	cs, _ := st.ListChatSessions(ctx, 1)
	chat := cs[0]

	for _, rec := range []struct {
		kind    ids.Kind
		id, sid string
	}{
		{ids.Machine, w.ID, w.SID},
		{ids.Project, p.ID, p.SID},
		{ids.Repo, r.ID, r.SID},
		{ids.Issue, tk.ID, tk.SID},
		{ids.Task, task.ID, task.SID},
		{ids.Chat, chat.ID, chat.SID},
	} {
		if !ids.IsUUIDv7(rec.id) || !ids.Valid(rec.kind, rec.sid) {
			t.Errorf("%s: id %q / sid %q", rec.kind, rec.id, rec.sid)
			continue
		}
		for _, ref := range []string{rec.id, rec.sid} {
			if got, err := st.ResolveID(ctx, rec.kind, ref); err != nil || got != rec.id {
				t.Errorf("ResolveID(%s, %q) = %q, %v; want %q", rec.kind, ref, got, err, rec.id)
			}
		}
	}

	// Unknown refs and sids of the wrong kind are not found.
	for _, ref := range []string{"", ids.UUID(), "tzzzzz", chat.SID} {
		if _, err := st.ResolveID(ctx, ids.Task, ref); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("ResolveID(task, %q) err = %v, want ErrNotFound", ref, err)
		}
	}
	if got, err := st.ResolveID(ctx, ids.Project, ids.DefaultProjectSID); err != nil || got != store.DefaultProjectID {
		t.Errorf("ResolveID(default project sid) = %q, %v", got, err)
	}
}

// A worker's sid is minted on first upsert and survives later upserts.
func TestUpsertWorkerKeepsSID(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	w := store.Worker{ID: ids.UUID(), Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	first, _ := st.GetWorker(ctx, w.ID)
	if !ids.Valid(ids.Machine, first.SID) {
		t.Fatalf("worker sid %q", first.SID)
	}
	w.Name = "renamed"
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	again, _ := st.GetWorker(ctx, w.ID)
	if again.SID != first.SID || again.Name != "renamed" {
		t.Fatalf("sid changed or update lost: %+v vs %+v", again, first)
	}
}

// A discovered session maps (worker_id, external_id) to one task with a t- sid.
func TestUpsertExternalTaskStableIdentity(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	ext := store.Task{WorkerID: wid, ExternalID: "claude:abc", Agent: "claude", Workdir: "/x", Prompt: "p", Status: "running", Client: "vscode-agent-host"}
	id1, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	ext.Status, ext.Client = "completed", "" // a later report without the client keeps it
	id2, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame)
	if err != nil || id2 != id1 {
		t.Fatalf("repeat upsert = %q, %v; want %q", id2, err, id1)
	}
	got, err := st.GetTask(ctx, id1)
	if err != nil || !ids.IsUUIDv7(got.ID) || !ids.Valid(ids.Task, got.SID) || got.Status != "completed" || got.Client != "vscode-agent-host" {
		t.Fatalf("external task = %+v, %v", got, err)
	}
}

// Concurrent first reports of one discovered session make one task, none failing.
func TestUpsertExternalTaskConcurrentFirstReports(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	got := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			got[i], _, errs[i] = st.UpsertExternalTask(ctx, store.Task{WorkerID: wid, ExternalID: "claude:race", Agent: "claude", Workdir: "/x", Status: "running"}, store.ConversationSame)
		})
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || got[i] != got[0] {
			t.Fatalf("report %d = %q, %v; want %q", i, got[i], errs[i], got[0])
		}
	}
}

// A session first reported before its cwd was known (agy writes the conversation
// before its workspace) gets the workdir from a later report; a known one stays.
func TestUpsertExternalTaskFillsWorkdirLater(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	ext := store.Task{WorkerID: wid, ExternalID: "agy:abc", Agent: "agy", Status: "running"}
	id, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	ext.Workdir, ext.EffectiveDir = "/work", "/work"
	if _, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, id); got.Workdir != "/work" || got.EffectiveDir != "/work" {
		t.Fatalf("workdir = %q, effective %q; want /work", got.Workdir, got.EffectiveDir)
	}
	ext.Workdir, ext.EffectiveDir = "/elsewhere", ""
	if _, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, id); got.Workdir != "/work" {
		t.Fatalf("workdir = %q after a later report; want it kept as /work", got.Workdir)
	}
}

func TestUpsertExternalTaskTitleAndRetitle(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	ext := store.Task{WorkerID: wid, ExternalID: "claude:t1", Agent: "claude", Status: "running", Title: "Initial title"}
	id, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, id); got.Title != "Initial title" || got.Summary != "" {
		t.Fatalf("initial = title %q summary %q", got.Title, got.Summary)
	}
	// A later report with no title preserves the existing title.
	ext.Title = ""
	if _, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, id); got.Title != "Initial title" {
		t.Fatalf("empty update clobbered title: %q", got.Title)
	}
	// A retitle updates the stored title.
	ext.Title = "Updated title"
	if _, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, id); got.Title != "Updated title" {
		t.Fatalf("retitle = %q, want Updated title", got.Title)
	}
}

// A row's conversation fields follow the conversation it shows: a switch (/clear,
// /resume) replaces them and restarts the row's start; a ready report replaces them but
// keeps the start, however often it comes; the same conversation keeps what it has.
func TestUpsertExternalTaskConversationChange(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	ext := store.Task{WorkerID: wid, ExternalID: "agy:c1", Agent: "agy", Status: "running", Title: "Fixing flicker",
		Summary: "editing transcript.tsx", GitSummaryJSON: `{"dirty_files":["a.tsx"]}`}
	id, _, err := st.UpsertExternalTask(ctx, ext, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	long := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	setStart := func() {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET started_at = ? WHERE id = ?`, formatTime(long), id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, change store.ConversationChange, wantTitle string, wantKeptStart bool) {
		t.Helper()
		if _, _, err := st.UpsertExternalTask(ctx, ext, change); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		kept := got.StartedAt != nil && got.StartedAt.Equal(long)
		if got.Title != wantTitle || kept != wantKeptStart {
			t.Fatalf("%s: title %q started %v; want title %q, start kept %v", name, got.Title, got.StartedAt, wantTitle, wantKeptStart)
		}
		if wantTitle == "" && (got.Summary != "" || got.GitSummaryJSON != "") {
			t.Fatalf("%s: summary %q git %q; want both cleared", name, got.Summary, got.GitSummaryJSON)
		}
	}

	setStart()
	ext.Title, ext.Summary, ext.GitSummaryJSON = "", "", ""
	check("same conversation, empty report", store.ConversationSame, "Fixing flicker", true)

	ext.Status = "idle"
	check("ready", store.ConversationUnused, "", true)
	check("ready again", store.ConversationUnused, "", true)

	ext.Status, ext.Title = "running", "Fixing flicker"
	check("same conversation", store.ConversationSame, "Fixing flicker", true)
	ext.Title = ""
	check("switched (/clear)", store.ConversationSwitched, "", false)

	setStart()
	ext.Title = "Resumed earlier work"
	check("switched (/resume)", store.ConversationSwitched, "Resumed earlier work", false)
}

func TestUpsertExternalTaskClearsStaleSummaryOnReopen(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	wid := ids.UUID()
	if err := st.UpsertWorker(ctx, store.Worker{ID: wid, Name: "w", HostGroup: "w", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	id, _, err := st.UpsertExternalTask(ctx, store.Task{
		WorkerID:   wid,
		ExternalID: "ext-reopen",
		Agent:      "claude",
		Status:     "completed",
		Title:      "Syre impl",
		Summary:    "session ended before reconnect",
	}, store.ConversationSame)
	if err != nil {
		t.Fatal(err)
	}
	// Worker reconnects and re-reports the session as running with an empty summary.
	if _, _, err := st.UpsertExternalTask(ctx, store.Task{
		WorkerID:   wid,
		ExternalID: "ext-reopen",
		Agent:      "claude",
		Status:     "running",
		Title:      "Syre impl",
	}, store.ConversationSame); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" || got.Summary != "" {
		t.Fatalf("expected reopened running task with cleared summary, got status=%q summary=%q", got.Status, got.Summary)
	}
}
