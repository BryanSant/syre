package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// SQLiteStore implements store.Store backed by modernc.org/sqlite in WAL mode.
type SQLiteStore struct {
	db *sql.DB

	// auditInserts counts AppendAudit calls so retention pruning runs on the
	// first insert after Open and then every auditPruneEvery inserts.
	auditInserts atomic.Uint64

	// stmts keeps the store's read queries prepared (stmtcache.go).
	stmts stmtCache
}

// connPragmas are applied by the driver to every new connection in the pool (via
// the DSN), not once on whichever connection happens to run an Exec. busy_timeout
// and foreign_keys are connection-scoped, so setting them with a single Exec left
// any replacement connection (e.g. after a bad-conn error) without them.
var connPragmas = []string{
	"auto_vacuum(2)", // incremental: retention reclaims space in small steps (only applies to a new file)
	"busy_timeout(5000)",
	"foreign_keys(1)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
}

// buildDSN appends the per-connection pragmas to a database path for modernc.org/sqlite.
func buildDSN(path string) string {
	q := url.Values{}
	for _, p := range connPragmas {
		q.Add("_pragma", p)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + q.Encode()
}

// Open opens (or creates) a SQLite database at path, applies WAL pragmas, creates the
// schema in a new database and refuses one made by a different build (ErrIncompatibleSchema).
func Open(ctx context.Context, path string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// Single-writer connection prevents SQLITE_BUSY under concurrent goroutines.
	// A separate read-only pool was considered and deferred: it would touch every
	// query site (including task CRUD other work is extending) for limited gain
	// at the hub's current load.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}

	if err := applySchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	st := &SQLiteStore{db: db, stmts: stmtCache{db: db}}
	if err := st.EnsureDefaultProject(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

func (s *SQLiteStore) Close() error {
	s.stmts.close()
	return s.db.Close()
}

// DB is the hub's database, for the factory domains' own stores (their tables are in
// their own schema files, RegisterSchema). It is one connection: a domain store keeps
// its transactions short, like this store does.
func (s *SQLiteStore) DB() *sql.DB { return s.db }

func (s *SQLiteStore) UpsertWorker(ctx context.Context, w store.Worker) error {
	if w.Agents == nil {
		w.Agents = []string{}
	}
	if w.Tags == nil {
		w.Tags = map[string]string{}
	}
	if w.Isolation == "" {
		w.Isolation = "host"
	}
	if w.PermissionMode == "" {
		w.PermissionMode = protocol.PermissionFullAccess
	}
	if w.LastSeenAt.IsZero() {
		w.LastSeenAt = time.Now().UTC()
	}

	agentsJSON, err := json.Marshal(w.Agents)
	if err != nil {
		return err
	}
	tagsJSON, err := json.Marshal(w.Tags)
	if err != nil {
		return err
	}

	var factsUpdated any
	if w.FactsUpdatedAt != nil {
		factsUpdated = FormatTime(*w.FactsUpdatedAt)
	}
	if w.SID == "" {
		// Keep the sid of a known machine; mint one the first time it is seen.
		err := s.queryRow(ctx, `SELECT sid FROM workers WHERE id = ?`, w.ID).Scan(&w.SID)
		if errors.Is(err, sql.ErrNoRows) {
			w.SID, err = s.NewSID(ctx, ids.Machine)
		}
		if err != nil {
			return err
		}
	}

	_, err = s.exec(ctx, `
		INSERT INTO workers (id, sid, name, host_group, os, arch, isolation, permission_mode, agents_json, tags_json, status, last_seen_at, facts_json, facts_updated_at, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			host_group = excluded.host_group,
			os = excluded.os,
			arch = excluded.arch,
			isolation = excluded.isolation,
			permission_mode = excluded.permission_mode,
			agents_json = excluded.agents_json,
			tags_json = excluded.tags_json,
			status = excluded.status,
			last_seen_at = excluded.last_seen_at,
			facts_json = CASE WHEN excluded.facts_json != '' THEN excluded.facts_json ELSE workers.facts_json END,
			facts_updated_at = COALESCE(excluded.facts_updated_at, workers.facts_updated_at),
			version = excluded.version
	`, w.ID, w.SID, w.Name, w.HostGroup, w.OS, w.Arch, w.Isolation, string(w.PermissionMode),
		string(agentsJSON), string(tagsJSON), w.Status, FormatTime(w.LastSeenAt), w.FactsJSON, factsUpdated, w.Version)
	return err
}

func (s *SQLiteStore) TouchWorker(ctx context.Context, id string, seenAt time.Time) error {
	res, err := s.exec(ctx, `
		UPDATE workers SET status = 'online', last_seen_at = ? WHERE id = ?
	`, FormatTime(seenAt), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// MarkWorkerOffline flips worker id from online to offline and reports whether it did.
func (s *SQLiteStore) MarkWorkerOffline(ctx context.Context, id string) (bool, error) {
	res, err := s.exec(ctx, `UPDATE workers SET status = 'offline' WHERE id = ? AND status = 'online'`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *SQLiteStore) EnsureWorker(ctx context.Context, w store.Worker) (store.Worker, error) {
	if strings.TrimSpace(w.ID) == "" {
		return store.Worker{}, errors.New("worker id is required")
	}
	if w.HostGroup == "" {
		w.HostGroup = w.Name
	}
	if w.Isolation == "" {
		w.Isolation = "host"
	}
	if w.PermissionMode == "" {
		w.PermissionMode = protocol.PermissionFullAccess
	}
	if w.LastSeenAt.IsZero() {
		w.LastSeenAt = time.Now().UTC()
	}
	// Keep the sid of a known machine (the conflict clause never touches it); mint one
	// for a new row.
	sid := ""
	err := s.queryRow(ctx, `SELECT sid FROM workers WHERE id = ?`, w.ID).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		sid, err = s.NewSID(ctx, ids.Machine)
	}
	if err != nil {
		return store.Worker{}, err
	}
	if _, err := s.exec(ctx, `
		INSERT INTO workers (id, sid, name, host_group, os, arch, isolation, permission_mode, agents_json, tags_json, status, last_seen_at,
			launch, ssh_target, parent_worker_id, guest_kind, guest_target)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '[]', '{}', 'offline', ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			launch = excluded.launch,
			ssh_target = excluded.ssh_target,
			parent_worker_id = excluded.parent_worker_id,
			guest_kind = excluded.guest_kind,
			guest_target = excluded.guest_target
	`, w.ID, sid, w.Name, w.HostGroup, w.OS, w.Arch, w.Isolation, string(w.PermissionMode),
		FormatTime(w.LastSeenAt), w.Launch, w.SSHTarget, w.ParentWorkerID, w.GuestKind, w.GuestTarget); err != nil {
		return store.Worker{}, err
	}
	return s.GetWorker(ctx, w.ID)
}

func (s *SQLiteStore) SetWorkerLaunchState(ctx context.Context, id, state, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res, err := s.exec(ctx, `
		UPDATE workers SET launch_state = ?, launch_error = ?, launch_at = ? WHERE id = ?
	`, state, errMsg, FormatTime(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpdateWorkerFacts(ctx context.Context, id, factsJSON string, updatedAt time.Time) error {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	res, err := s.exec(ctx, `
		UPDATE workers SET facts_json = ?, facts_updated_at = ? WHERE id = ?
	`, factsJSON, FormatTime(updatedAt), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SetWorkerAgents replaces the agents a connected worker reports (one was installed).
func (s *SQLiteStore) SetWorkerAgents(ctx context.Context, id string, agents []string) error {
	if agents == nil {
		agents = []string{}
	}
	agentsJSON, err := json.Marshal(agents)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `UPDATE workers SET agents_json = ? WHERE id = ?`, string(agentsJSON), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) SetWorkerDefaultShell(ctx context.Context, id, shell string) error {
	res, err := s.exec(ctx, `UPDATE workers SET default_shell = ? WHERE id = ?`, shell, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) SetWorkerAgentsUseGitBash(ctx context.Context, id string, enabled bool) error {
	val := 0
	if enabled {
		val = 1
	}
	res, err := s.exec(ctx, `UPDATE workers SET agents_use_git_bash = ? WHERE id = ?`, val, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// SetWorkerPolicy stores a machine's policy JSON ("" clears it).
func (s *SQLiteStore) SetWorkerPolicy(ctx context.Context, id, policyJSON string) error {
	res, err := s.exec(ctx, `UPDATE workers SET policy_json = ? WHERE id = ?`, policyJSON, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// workerColumns is the column list scanWorker reads, in order.
const workerColumns = `id, sid, name, host_group, os, arch, isolation, permission_mode, agents_json, tags_json, status, last_seen_at, facts_json, facts_updated_at, version,
		launch, ssh_target, launch_state, launch_error, launch_at, drained, drained_at, default_shell, agents_use_git_bash, policy_json,
		parent_worker_id, guest_kind, guest_target`

func scanWorker(scanner interface{ Scan(...any) error }) (store.Worker, error) {
	var (
		w                store.Worker
		perm             string
		agentsJSON       string
		tagsJSON         string
		lastSeen         string
		factsJSON        string
		factsUpdated     sql.NullString
		launchAt         sql.NullString
		drained          int
		drainedAt        sql.NullString
		agentsUseGitBash int
	)
	if err := scanner.Scan(
		&w.ID, &w.SID, &w.Name, &w.HostGroup, &w.OS, &w.Arch, &w.Isolation, &perm,
		&agentsJSON, &tagsJSON, &w.Status, &lastSeen, &factsJSON, &factsUpdated, &w.Version,
		&w.Launch, &w.SSHTarget, &w.LaunchState, &w.LaunchError, &launchAt, &drained, &drainedAt, &w.DefaultShell, &agentsUseGitBash, &w.PolicyJSON,
		&w.ParentWorkerID, &w.GuestKind, &w.GuestTarget,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Worker{}, store.ErrNotFound
		}
		return store.Worker{}, err
	}
	w.PermissionMode = protocol.PermissionMode(perm)
	w.LastSeenAt = ParseTime(lastSeen)
	w.FactsJSON = factsJSON
	if factsUpdated.Valid && factsUpdated.String != "" {
		ft := ParseTime(factsUpdated.String)
		w.FactsUpdatedAt = &ft
	}
	if launchAt.Valid && launchAt.String != "" {
		lt := ParseTime(launchAt.String)
		w.LaunchAt = &lt
	}
	w.Drained = drained != 0
	if drainedAt.Valid && drainedAt.String != "" {
		dt := ParseTime(drainedAt.String)
		w.DrainedAt = &dt
	}
	w.AgentsUseGitBash = agentsUseGitBash != 0
	_ = json.Unmarshal([]byte(agentsJSON), &w.Agents)
	_ = json.Unmarshal([]byte(tagsJSON), &w.Tags)
	if w.Agents == nil {
		w.Agents = []string{}
	}
	if w.Tags == nil {
		w.Tags = map[string]string{}
	}
	return w, nil
}

func (s *SQLiteStore) GetWorker(ctx context.Context, id string) (store.Worker, error) {
	row := s.queryRow(ctx, `
		SELECT `+workerColumns+`
		FROM workers WHERE id = ?
	`, id)
	return scanWorker(row)
}

func (s *SQLiteStore) ListWorkers(ctx context.Context) ([]store.Worker, error) {
	rows, err := s.query(ctx, `
		SELECT `+workerColumns+`
		FROM workers ORDER BY host_group ASC, name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workers []store.Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		workers = append(workers, w)
	}
	return workers, rows.Err()
}

func (s *SQLiteStore) DeleteWorker(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Preserve task history by unlinking worker_id before deleting the worker row.
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET worker_id = NULL WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_accounts WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_vitals WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_vitals_rollup WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM worker_spool WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_credentials WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	// Its transfer key goes; grants stay (revoked by the hub) for the record.
	if _, err := tx.ExecContext(ctx, `DELETE FROM transfer_keys WHERE worker_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM workers WHERE id = ?`, id)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_ = tx.Rollback()
		return store.ErrNotFound
	}
	return tx.Commit()
}

// MarkStaleWorkersOffline flips every online worker whose last heartbeat is older
// than cutoff to offline and returns exactly the IDs it changed. It is a single
// atomic UPDATE ... RETURNING, so a heartbeat that lands concurrently can never
// cause a live worker's ID to be reported as reaped.
func (s *SQLiteStore) MarkStaleWorkersOffline(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.query(ctx, `
		UPDATE workers SET status = 'offline'
		WHERE status = 'online' AND last_seen_at < ?
		RETURNING id
	`, FormatTime(cutoff))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		stale = append(stale, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return stale, nil
}

func (s *SQLiteStore) CreateTask(ctx context.Context, t store.Task) error {
	return s.insertTask(ctx, t, store.TaskStartSpec{})
}

// CreateTaskWithStartSpec inserts a task together with its start spec in one statement,
// so the scheduler never sees the task without its selector and payload.
func (s *SQLiteStore) CreateTaskWithStartSpec(ctx context.Context, t store.Task, spec store.TaskStartSpec) error {
	return s.insertTask(ctx, t, spec)
}

func (s *SQLiteStore) insertTask(ctx context.Context, t store.Task, spec store.TaskStartSpec) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	if t.Mode == "" {
		t.Mode = protocol.TaskModeOneshot
	}
	if t.Origin == "" {
		t.Origin = protocol.TaskOriginOrchestrator
	}
	if t.PermissionMode == "" {
		t.PermissionMode = protocol.PermissionFullAccess
	}
	if t.OrphanPolicy == "" {
		t.OrphanPolicy = protocol.OrphanPolicyFail
	}
	if t.Status == "" {
		t.Status = protocol.TaskStatusQueued
	}
	if t.SessionKind == "" {
		if t.Agent == "shell" {
			t.SessionKind = "terminal"
		} else {
			t.SessionKind = "chat"
		}
	}
	if t.ProjectID == "" {
		t.ProjectID = store.DefaultProjectID
	}
	if err := s.assignIDs(ctx, ids.Task, &t.ID, &t.SID); err != nil {
		return err
	}

	var workerID any
	if t.WorkerID != "" {
		workerID = t.WorkerID
	}
	var startedAt, completedAt any
	if t.StartedAt != nil {
		startedAt = FormatTime(*t.StartedAt)
	}
	if t.CompletedAt != nil {
		completedAt = FormatTime(*t.CompletedAt)
	}
	pinned := 0
	if spec.WorkerPinned {
		pinned = 1
	}

	_, err := s.exec(ctx, `
		INSERT INTO tasks (
			id, sid, worker_id, project_id, repo_id,
			agent, model, session_kind, workdir, effective_dir, branch, mode, origin, permission_mode,
			orphan_policy, prompt, status, summary, git_summary_json, digest_json, exit_code,
			cause_json, suspended_by, parent_chat_id, title, issue_id, issue_title,
			created_at, started_at, completed_at, work_key, work_kind,
			selector_json, start_payload_json, worker_pinned
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.SID, workerID, t.ProjectID, t.RepoID,
		t.Agent, t.Model, t.SessionKind, t.Workdir, t.EffectiveDir, t.Branch, t.Mode, t.Origin, string(t.PermissionMode),
		t.OrphanPolicy, t.Prompt, t.Status, t.Summary, t.GitSummaryJSON, t.DigestJSON, t.ExitCode,
		causeJSON(t.Cause), t.SuspendedBy, t.ParentChatID, t.Title, t.IssueID, t.IssueTitle,
		FormatTime(t.CreatedAt), startedAt, completedAt, t.WorkKey, t.WorkKind,
		spec.SelectorJSON, spec.PayloadJSON, pinned)
	return err
}

// UpsertExternalTask creates or updates a passively discovered / hook-reported session row.
func (s *SQLiteStore) UpsertExternalTask(ctx context.Context, t store.Task, change store.ConversationChange) (string, protocol.TaskStatus, error) {
	if t.WorkerID == "" || t.ExternalID == "" {
		return "", "", fmt.Errorf("external task needs worker_id and external_id")
	}
	id, prev, created, err := s.upsertExternalTask(ctx, t, change)
	if created && IsUnique(err) {
		// Another report of the same session created its row since the lookup: update it.
		id, prev, _, err = s.upsertExternalTask(ctx, t, change)
	}
	return id, prev, err
}

// upsertExternalTask is one try of UpsertExternalTask; created reports that it tried to
// insert a new row.
func (s *SQLiteStore) upsertExternalTask(ctx context.Context, t store.Task, change store.ConversationChange) (id string, prev protocol.TaskStatus, created bool, err error) {
	t.ID, t.SID = "", ""
	err = s.queryRow(ctx, `SELECT id, sid, status FROM tasks WHERE worker_id = ? AND external_id = ?`, t.WorkerID, t.ExternalID).Scan(&t.ID, &t.SID, &prev)
	if errors.Is(err, sql.ErrNoRows) {
		created = true
		err = s.assignIDs(ctx, ids.Task, &t.ID, &t.SID)
	}
	if err != nil {
		return "", "", created, err
	}
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	if t.Mode == "" {
		t.Mode = protocol.TaskModeInteractive
	}
	if t.Origin == "" {
		t.Origin = protocol.TaskOriginExternal
	}
	if t.SessionKind == "" {
		t.SessionKind = "chat"
	}
	if t.PermissionMode == "" {
		t.PermissionMode = protocol.PermissionFullAccess
	}
	if t.OrphanPolicy == "" {
		t.OrphanPolicy = protocol.OrphanPolicyFail
	}
	if t.ProjectID == "" {
		t.ProjectID = store.DefaultProjectID
	}
	var startedAt any = FormatTime(now)
	var completedAt any
	if protocol.IsTerminalTaskStatus(t.Status) {
		completedAt = FormatTime(now)
	}
	var replace, restart bool // the conversation's fields; its start
	switch change {
	case store.ConversationSame:
	case store.ConversationUnused:
		replace = true
	case store.ConversationSwitched:
		replace, restart = true, true
	}
	_, err = s.exec(ctx, `
		INSERT INTO tasks (
			id, sid, external_id, worker_id, project_id, repo_id,
			agent, model, session_kind, workdir, effective_dir, branch, mode, origin, permission_mode,
			orphan_policy, title, prompt, status, summary, git_summary_json, exit_code, cause_json,
			created_at, started_at, completed_at, client, parent_task_id, continued_in_task_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			cause_json = CASE WHEN excluded.status != tasks.status AND excluded.cause_json != '' THEN excluded.cause_json ELSE tasks.cause_json END,
			project_id = excluded.project_id,
			repo_id = CASE WHEN excluded.repo_id != '' THEN excluded.repo_id ELSE tasks.repo_id END,
			model = CASE WHEN excluded.model != '' THEN excluded.model ELSE tasks.model END,
			workdir = CASE WHEN tasks.workdir = '' THEN excluded.workdir ELSE tasks.workdir END,
			effective_dir = CASE WHEN excluded.effective_dir != '' THEN excluded.effective_dir ELSE tasks.effective_dir END,
			branch = CASE WHEN excluded.branch != '' THEN excluded.branch ELSE tasks.branch END,
			client = CASE WHEN excluded.client != '' THEN excluded.client ELSE tasks.client END,
			continued_in_task_id = excluded.continued_in_task_id,
			parent_task_id = CASE WHEN excluded.parent_task_id != '' THEN excluded.parent_task_id ELSE tasks.parent_task_id END,
			status = excluded.status,
			title = CASE WHEN ? OR excluded.title != '' THEN excluded.title ELSE tasks.title END,
			summary = CASE
				WHEN ? OR excluded.summary != '' THEN excluded.summary
				WHEN tasks.status != excluded.status AND excluded.status IN ('running', 'idle', 'waiting_input') THEN ''
				ELSE tasks.summary
			END,
			git_summary_json = CASE WHEN ? OR excluded.git_summary_json != '' THEN excluded.git_summary_json ELSE tasks.git_summary_json END,
			started_at = CASE WHEN ? THEN excluded.started_at ELSE tasks.started_at END,
			completed_at = CASE WHEN excluded.completed_at IS NOT NULL THEN excluded.completed_at ELSE tasks.completed_at END,
			compacted_at = CASE WHEN excluded.completed_at IS NULL THEN NULL ELSE tasks.compacted_at END
	`, t.ID, t.SID, t.ExternalID, t.WorkerID, t.ProjectID, t.RepoID,
		t.Agent, t.Model, t.SessionKind, t.Workdir, t.EffectiveDir, t.Branch, t.Mode, t.Origin, string(t.PermissionMode),
		t.OrphanPolicy, t.Title, t.Prompt, t.Status, t.Summary, t.GitSummaryJSON, t.ExitCode, causeJSON(t.Cause),
		FormatTime(t.CreatedAt), startedAt, completedAt, t.Client, t.ParentTaskID, t.ContinuedInTaskID,
		replace, replace, replace, restart)
	if err != nil {
		return "", "", created, err
	}
	return t.ID, prev, created, nil
}

func (s *SQLiteStore) UpdateTaskAssignment(ctx context.Context, id, workerID, effectiveDir string) error {
	var wVal any
	if workerID != "" {
		wVal = workerID
	}
	res, err := s.exec(ctx, `
		UPDATE tasks
		SET worker_id = COALESCE(?, worker_id),
		    effective_dir = CASE WHEN ? != '' THEN ? ELSE effective_dir END
		WHERE id = ?
	`, wVal, effectiveDir, effectiveDir, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpdateTaskStatus(ctx context.Context, id string, status protocol.TaskStatus, summary, gitSummaryJSON string, exitCode *int, cause store.Cause) (protocol.TaskStatus, error) {
	now := FormatTime(time.Now().UTC())
	var startedExpr, completedExpr any
	if status == protocol.TaskStatusRunning {
		startedExpr = now
	}
	if protocol.IsTerminalTaskStatus(status) {
		completedExpr = now
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var prev protocol.TaskStatus
	if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&prev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", store.ErrNotFound
		}
		return "", err
	}
	cj := causeJSON(&cause)
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET status = ?,
		    summary = CASE WHEN ? != '' THEN ? ELSE summary END,
		    git_summary_json = CASE WHEN ? != '' THEN ? ELSE git_summary_json END,
		    exit_code = COALESCE(?, exit_code),
		    cause_json = CASE WHEN ? != '' THEN ? ELSE cause_json END,
		    suspended_by = CASE WHEN ? = 'suspended' THEN suspended_by ELSE '' END,
		    started_at = COALESCE(started_at, ?),
		    completed_at = COALESCE(?, completed_at),
		    compacted_at = CASE WHEN ? IS NULL THEN NULL ELSE compacted_at END
		WHERE id = ?
	`, status, summary, summary, gitSummaryJSON, gitSummaryJSON, exitCode,
		cj, cj, status, startedExpr, completedExpr, completedExpr, id); err != nil {
		return "", err
	}
	return prev, tx.Commit()
}

// SetTaskSuspendedBy records who suspended a task.
func (s *SQLiteStore) SetTaskSuspendedBy(ctx context.Context, id, by string) error {
	return s.execOne(ctx, `UPDATE tasks SET suspended_by = ? WHERE id = ?`, by, id)
}

// SetTaskParentChat records the chat that dispatched a task.
func (s *SQLiteStore) SetTaskParentChat(ctx context.Context, id, chatID string) error {
	return s.execOne(ctx, `UPDATE tasks SET parent_chat_id = ? WHERE id = ?`, chatID, id)
}

// SetTaskNarration sets (or clears) a task's one-line narration.
func (s *SQLiteStore) SetTaskNarration(ctx context.Context, id, narration string, at time.Time) error {
	var atVal any
	if narration != "" {
		atVal = FormatTime(at.UTC())
	}
	return s.execOne(ctx, `UPDATE tasks SET narration = ?, narration_at = ? WHERE id = ?`, narration, atVal, id)
}

// SetTaskIssue records the ka issue a task works on.
func (s *SQLiteStore) SetTaskIssue(ctx context.Context, id, issueID, issueTitle string) error {
	return s.execOne(ctx, `UPDATE tasks SET issue_id = ?, issue_title = ? WHERE id = ?`, issueID, issueTitle, id)
}

// SetTaskIssueFrom records the status a direct session found its issue in when it
// moved the issue to running.
func (s *SQLiteStore) SetTaskIssueFrom(ctx context.Context, id string, status store.IssueStatus) error {
	return s.execOne(ctx, `UPDATE tasks SET issue_from = ? WHERE id = ?`, status, id)
}

// SetTaskTurnEnded records when the last turn of a chat-backed task's session ended.
func (s *SQLiteStore) SetTaskTurnEnded(ctx context.Context, id string, at time.Time) error {
	return s.execOne(ctx, `UPDATE tasks SET turn_ended_at = ? WHERE id = ?`, FormatTime(at), id)
}

// SetTaskAgentActive records when a chat-backed task's agent last reported activity.
func (s *SQLiteStore) SetTaskAgentActive(ctx context.Context, id string, at time.Time) error {
	return s.execOne(ctx, `UPDATE tasks SET agent_active_at = ? WHERE id = ?`, FormatTime(at), id)
}

// execOne runs an UPDATE that must touch exactly one row (else ErrNotFound).
func (s *SQLiteStore) execOne(ctx context.Context, q string, args ...any) error {
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpdateTaskDigest(ctx context.Context, id, digestJSON string) error {
	return s.execOne(ctx, `UPDATE tasks SET digest_json = ? WHERE id = ?`, digestJSON, id)
}

func (s *SQLiteStore) AppendTaskFollowup(ctx context.Context, id string, f store.TaskFollowup) ([]store.TaskFollowup, error) {
	f.Title = strings.TrimSpace(f.Title)
	f.Why = strings.TrimSpace(f.Why)
	f.Scope = strings.TrimSpace(f.Scope)
	if f.Title == "" {
		return nil, fmt.Errorf("%w: followup title is required", store.ErrInvalidWork)
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT followups_json FROM tasks WHERE id = ?`, id).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	var list []store.TaskFollowup
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &list, protocol.JSONOptions)
	}
	list = append(list, f)
	b, err := json.Marshal(list, protocol.JSONOptions)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET followups_json = ? WHERE id = ?`, string(b), id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) UpdateTaskCheckouts(ctx context.Context, id string, checkouts []store.TaskCheckout) error {
	raw := ""
	if len(checkouts) > 0 {
		b, err := json.Marshal(checkouts, protocol.JSONOptions)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	res, err := s.exec(ctx, `UPDATE tasks SET checkouts_json = ?, checkouts_cleaned_at = NULL WHERE id = ?`, raw, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) MarkTaskCheckoutsCleaned(ctx context.Context, id string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res, err := s.exec(ctx, `UPDATE tasks SET checkouts_cleaned_at = ? WHERE id = ?`, FormatTime(at.UTC()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) ListTasksByIssue(ctx context.Context, issueID string) ([]store.Task, error) {
	rows, err := s.query(ctx, `
		SELECT `+taskSelectColumns+`
		FROM tasks WHERE issue_id = ? ORDER BY created_at DESC
	`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// pendingCheckoutCleanup selects issue tasks whose checkouts are not cleaned up yet; it
// is the condition of the partial index idx_tasks_checkout_cleanup, word for word.
const pendingCheckoutCleanup = `issue_id != '' AND checkouts_json != '' AND checkouts_cleaned_at IS NULL`

func (s *SQLiteStore) ListTasksPendingCheckoutCleanup(ctx context.Context, workerIDs []string, expiredBefore time.Time, limit int) ([]store.Task, error) {
	if len(workerIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	args := make([]any, 0, len(workerIDs)+5)
	for _, id := range workerIDs {
		args = append(args, id)
	}
	args = append(args, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled, FormatTime(expiredBefore), limit)
	rows, err := s.query(ctx, `
		SELECT `+taskSelectColumns+`
		FROM tasks
		WHERE `+pendingCheckoutCleanup+`
		  AND worker_id IN (?`+strings.Repeat(", ?", len(workerIDs)-1)+`)
		  AND NOT EXISTS (
		    SELECT 1 FROM issues i WHERE i.id = tasks.issue_id
		      AND i.status != ? AND NOT (i.status IN (?, ?) AND i.updated_at < ?))
		ORDER BY created_at ASC, rowid ASC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// activeSessionHoldersQuery lists (worker_id, task id) of every session holding a slot.
const activeSessionHoldersQuery = `
		SELECT worker_id, id FROM tasks
		WHERE mode = 'chat' AND origin != 'direct'
		  AND worker_id IS NOT NULL AND worker_id != ''
		  AND status NOT IN ('completed', 'failed', 'canceled')
		UNION
		SELECT worker_id, id FROM tasks
		WHERE origin = 'external'
		  AND worker_id IS NOT NULL AND worker_id != ''
		  AND status IN ('running', 'waiting_input')
		UNION
		SELECT worker_id, CASE WHEN task_id != '' THEN task_id ELSE id END FROM chat_sessions
		WHERE backend = 'agent' AND fleet_tools = 0
		  AND worker_id != ''
		  AND status IN ('starting', 'working', 'awaiting_decision')
		UNION
		SELECT lease_worker_id, lease_task_id FROM issues
		WHERE lease_worker_id != '' AND lease_task_id != ''
		  AND status IN ('running', 'awaiting_decision')
	`

// ListActiveSessionHolders returns, per machine, all actively working non-PTY sessions
// across managed work, direct agent chats mid-turn, and external/observed agents
// (excluding idle sessions and Orchestrator chats).
func (s *SQLiteStore) ListActiveSessionHolders(ctx context.Context) (map[string][]string, error) {
	rows, err := s.query(ctx, activeSessionHoldersQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var workerID, taskID string
		if err := rows.Scan(&workerID, &taskID); err != nil {
			return nil, err
		}
		out[workerID] = append(out[workerID], taskID)
	}
	return out, rows.Err()
}

const taskSelectColumns = `id, sid, external_id, worker_id, project_id, repo_id,
		       agent, model, session_kind, workdir, effective_dir, branch, mode, origin, permission_mode,
		       orphan_policy, prompt, status, summary, git_summary_json, digest_json, followups_json, checkouts_json, checkouts_cleaned_at, exit_code,
		       cause_json, suspended_by, parent_chat_id,
		       title, narration, narration_at, issue_id, issue_title,
		       keep, compacted_at, created_at, started_at, completed_at, peak_rss_mb, peak_cpu_pct, work_key, work_kind, client, issue_from, parent_task_id, continued_in_task_id,
		       turn_ended_at, agent_active_at`

func scanTask(scanner interface{ Scan(...any) error }) (store.Task, error) {
	var (
		t                store.Task
		workerID         sql.NullString
		perm             string
		followupsJSON    string
		checkoutsJSON    string
		checkoutsCleaned sql.NullString
		exitCode         sql.NullInt64
		cause            string
		createdAt        string
		startedAt        sql.NullString
		completedAt      sql.NullString
		narrationAt      sql.NullString
		keep             int
		compactedAt      sql.NullString
		turnEndedAt      sql.NullString
		agentActiveAt    sql.NullString
	)
	if err := scanner.Scan(
		&t.ID, &t.SID, &t.ExternalID, &workerID, &t.ProjectID, &t.RepoID,
		&t.Agent, &t.Model, &t.SessionKind, &t.Workdir, &t.EffectiveDir, &t.Branch, &t.Mode, &t.Origin, &perm,
		&t.OrphanPolicy, &t.Prompt, &t.Status, &t.Summary, &t.GitSummaryJSON, &t.DigestJSON, &followupsJSON, &checkoutsJSON, &checkoutsCleaned, &exitCode,
		&cause, &t.SuspendedBy, &t.ParentChatID,
		&t.Title, &t.Narration, &narrationAt, &t.IssueID, &t.IssueTitle,
		&keep, &compactedAt, &createdAt, &startedAt, &completedAt, &t.PeakRSSMB, &t.PeakCPUPct, &t.WorkKey, &t.WorkKind, &t.Client, &t.IssueFrom, &t.ParentTaskID, &t.ContinuedInTaskID,
		&turnEndedAt, &agentActiveAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Task{}, store.ErrNotFound
		}
		return store.Task{}, err
	}
	t.WorkerID = workerID.String
	t.PermissionMode = protocol.PermissionMode(perm)
	if strings.TrimSpace(followupsJSON) != "" {
		_ = json.Unmarshal([]byte(followupsJSON), &t.Followups, protocol.JSONOptions)
	}
	if strings.TrimSpace(checkoutsJSON) != "" {
		_ = json.Unmarshal([]byte(checkoutsJSON), &t.Checkouts, protocol.JSONOptions)
	}
	t.CheckoutsCleanedAt = ParseNullTime(checkoutsCleaned)
	t.Cause = parseCause(cause)
	if exitCode.Valid {
		ec := int(exitCode.Int64)
		t.ExitCode = &ec
	}
	t.CreatedAt = ParseTime(createdAt)
	if startedAt.Valid && startedAt.String != "" {
		st := ParseTime(startedAt.String)
		t.StartedAt = &st
	}
	if completedAt.Valid && completedAt.String != "" {
		ct := ParseTime(completedAt.String)
		t.CompletedAt = &ct
	}
	if narrationAt.Valid && narrationAt.String != "" {
		nt := ParseTime(narrationAt.String)
		t.NarrationAt = &nt
	}
	t.Keep = keep != 0
	t.CompactedAt = ParseNullTime(compactedAt)
	t.TurnEndedAt = ParseNullTime(turnEndedAt)
	t.AgentActiveAt = ParseNullTime(agentActiveAt)
	return t, nil
}

func (s *SQLiteStore) GetTask(ctx context.Context, id string) (store.Task, error) {
	row := s.queryRow(ctx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id = ?`, id)
	return scanTask(row)
}

func (s *SQLiteStore) GetExternalTask(ctx context.Context, workerID, externalID string) (store.Task, error) {
	row := s.queryRow(ctx, `SELECT `+taskSelectColumns+` FROM tasks WHERE worker_id = ? AND external_id = ?`, workerID, externalID)
	return scanTask(row)
}

func (s *SQLiteStore) ListTasks(ctx context.Context, status protocol.TaskStatus, workerID string, limit int) ([]store.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	var conds []string
	var args []any
	if status != "" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	if workerID != "" {
		conds = append(conds, "worker_id = ?")
		args = append(args, workerID)
	}

	query := `SELECT ` + taskSelectColumns + ` FROM tasks`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	return s.queryTasks(ctx, query, args...)
}

// CountProjectSlotTasks implements store.Store.
func (s *SQLiteStore) CountProjectSlotTasks(ctx context.Context, statuses []protocol.TaskStatus) (map[string]int, error) {
	out := map[string]int{}
	if len(statuses) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(statuses)+3)
	for _, st := range statuses {
		args = append(args, st)
	}
	args = append(args, protocol.TaskOriginExternal, "chat", protocol.TaskOriginDirect)
	rows, err := s.query(ctx, `SELECT project_id, COUNT(*) FROM tasks
		WHERE status IN (`+strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")+`)
		  AND origin != ? AND NOT (mode = ? AND origin = ?)
		GROUP BY project_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var project string
		var n int
		if err := rows.Scan(&project, &n); err != nil {
			return nil, err
		}
		out[project] = n
	}
	return out, rows.Err()
}

// ListOldestQueuedTasks implements store.Store.
func (s *SQLiteStore) ListOldestQueuedTasks(ctx context.Context, limit int) ([]store.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryTasks(ctx, `SELECT `+taskSelectColumns+` FROM (
		SELECT * FROM tasks WHERE status = ? ORDER BY created_at ASC LIMIT ?
	) ORDER BY created_at DESC`, protocol.TaskStatusQueued, limit)
}

// ListLiveWorkerTasks implements store.Store.
func (s *SQLiteStore) ListLiveWorkerTasks(ctx context.Context, workerID string) ([]store.Task, error) {
	return s.queryTasks(ctx, `SELECT `+taskSelectColumns+` FROM tasks
		WHERE worker_id = ? AND status NOT IN (?, ?, ?)
		ORDER BY created_at DESC`,
		workerID, protocol.TaskStatusCompleted, protocol.TaskStatusFailed, protocol.TaskStatusCanceled)
}

func (s *SQLiteStore) queryTasks(ctx context.Context, query string, args ...any) ([]store.Task, error) {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func (s *SQLiteStore) AppendEvent(ctx context.Context, e store.TaskEvent) (int64, error) {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	res, err := s.guardedExec(ctx, `
		INSERT INTO task_events (task_id, kind, message, meta_json, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, e.TaskID, e.Kind, e.Message, e.MetaJSON, FormatTime(e.CreatedAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *SQLiteStore) ListEvents(ctx context.Context, taskID string, afterID int64, limit int) ([]store.TaskEvent, error) {
	if limit <= 0 {
		limit = 200
	}
	return s.scanTaskEvents(ctx, `
		SELECT id, task_id, kind, message, meta_json, created_at
		FROM task_events
		WHERE task_id = ? AND id > ?
		ORDER BY id ASC
		LIMIT ?
	`, taskID, afterID, limit)
}

// ListLatestEvents implements store.Store.
func (s *SQLiteStore) ListLatestEvents(ctx context.Context, taskID string, limit int) ([]store.TaskEvent, error) {
	if limit <= 0 {
		return nil, nil
	}
	return s.scanTaskEvents(ctx, `
		SELECT id, task_id, kind, message, meta_json, created_at FROM (
			SELECT id, task_id, kind, message, meta_json, created_at
			FROM task_events
			WHERE task_id = ?
			ORDER BY id DESC
			LIMIT ?
		) ORDER BY id ASC
	`, taskID, limit)
}

// LatestTaskEvents implements store.Store.
func (s *SQLiteStore) LatestTaskEvents(ctx context.Context, taskIDs []string) (map[string]store.TaskEvent, error) {
	out := make(map[string]store.TaskEvent, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(taskIDs))
	for i, id := range taskIDs {
		args[i] = id
	}
	evs, err := s.scanTaskEvents(ctx, `
		SELECT id, task_id, kind, message, meta_json, created_at
		FROM task_events
		WHERE id IN (
			SELECT MAX(id) FROM task_events
			WHERE task_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(taskIDs)), ",")+`)
			GROUP BY task_id
		)`, args...)
	if err != nil {
		return nil, err
	}
	for _, e := range evs {
		out[e.TaskID] = e
	}
	return out, nil
}

func (s *SQLiteStore) scanTaskEvents(ctx context.Context, q string, args ...any) ([]store.TaskEvent, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []store.TaskEvent
	for rows.Next() {
		var e store.TaskEvent
		var ts string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.Kind, &e.Message, &e.MetaJSON, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = ParseTime(ts)
		events = append(events, e)
	}
	return events, rows.Err()
}

// chatSessionCols is the column list scanned by scanChatSession.
const chatSessionCols = `id, sid, title, title_source, provider, model, created_at, updated_at,
	backend, worker_id, agent, account_id, effort, approval_mode, cwd,
	agent_session_id, status, fleet_tools, last_error_json, mcp_token_hash,
	cause_json, suspended_by, suspended_prev, notes_cursor, question_id, fork_of, project_id, task_id, issue_id, origin, parent_chat_id,
	input_tokens, output_tokens, cache_read_tokens, cache_create_tokens`

// chatSessionSelectCols adds the retention columns (written by retention and
// SetChatKeep only) to chatSessionCols.
const chatSessionSelectCols = chatSessionCols + `, keep, compacted_at, compacted_before`

func scanChatSession(scanner interface{ Scan(...any) error }) (store.ChatSession, error) {
	var cs store.ChatSession
	var cAt, uAt string
	var fleet int
	var cause string
	var keep int
	var compactedAt, compactedBefore sql.NullString
	if err := scanner.Scan(&cs.ID, &cs.SID, &cs.Title, &cs.TitleSource, &cs.Provider, &cs.Model, &cAt, &uAt,
		&cs.Backend, &cs.WorkerID, &cs.Agent, &cs.AccountID, &cs.Effort, &cs.ApprovalMode, &cs.Cwd,
		&cs.AgentSessionID, &cs.Status, &fleet, &cs.LastErrorJSON, &cs.MCPTokenHash,
		&cause, &cs.SuspendedBy, &cs.SuspendedPrev, &cs.NotesCursor, &cs.QuestionID, &cs.ForkOf, &cs.ProjectID, &cs.TaskID, &cs.IssueID, &cs.Origin, &cs.ParentChatID,
		&cs.InputTokens, &cs.OutputTokens, &cs.CacheReadTokens, &cs.CacheCreateTokens,
		&keep, &compactedAt, &compactedBefore); err != nil {
		return store.ChatSession{}, err
	}
	cs.Keep = keep != 0
	cs.CompactedAt = ParseNullTime(compactedAt)
	cs.CompactedBefore = ParseNullTime(compactedBefore)
	cs.Cause = parseCause(cause)
	cs.FleetTools = fleet != 0
	cs.CreatedAt = ParseTime(cAt)
	cs.UpdatedAt = ParseTime(uAt)
	return cs, nil
}

func (s *SQLiteStore) CreateChatSession(ctx context.Context, cs store.ChatSession) error {
	now := time.Now().UTC()
	if cs.CreatedAt.IsZero() {
		cs.CreatedAt = now
	}
	if cs.UpdatedAt.IsZero() {
		cs.UpdatedAt = now
	}
	if cs.Backend == "" {
		cs.Backend = store.ChatBackendAgent
	}
	if cs.ProjectID == "" {
		cs.ProjectID = store.DefaultProjectID
	}
	if err := s.assignIDs(ctx, ids.Chat, &cs.ID, &cs.SID); err != nil {
		return err
	}
	_, err := s.exec(ctx, `
		INSERT INTO chat_sessions (`+chatSessionCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cs.ID, cs.SID, cs.Title, cs.TitleSource, cs.Provider, cs.Model, FormatTime(cs.CreatedAt), FormatTime(cs.UpdatedAt),
		cs.Backend, cs.WorkerID, cs.Agent, cs.AccountID, cs.Effort, cs.ApprovalMode, cs.Cwd,
		cs.AgentSessionID, cs.Status, BoolInt(cs.FleetTools), cs.LastErrorJSON, cs.MCPTokenHash,
		causeJSON(cs.Cause), cs.SuspendedBy, cs.SuspendedPrev, cs.NotesCursor, cs.QuestionID, cs.ForkOf, cs.ProjectID, cs.TaskID, cs.IssueID, cs.Origin, cs.ParentChatID,
		cs.InputTokens, cs.OutputTokens, cs.CacheReadTokens, cs.CacheCreateTokens)
	return err
}

func (s *SQLiteStore) GetChatSession(ctx context.Context, id string) (store.ChatSession, error) {
	cs, err := scanChatSession(s.queryRow(ctx, `SELECT `+chatSessionSelectCols+` FROM chat_sessions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ChatSession{}, store.ErrNotFound
	}
	return cs, err
}

func (s *SQLiteStore) ListChatSessions(ctx context.Context, limit int) ([]store.ChatSession, error) {
	if limit <= 0 {
		limit = 50
	}
	// Hidden side-conversation chats (question_id set) are not listed.
	return s.queryChatSessions(ctx, `SELECT `+chatSessionSelectCols+` FROM chat_sessions WHERE question_id = '' ORDER BY updated_at DESC LIMIT ?`, limit)
}

// ListChatSessionsByWorker returns the agent chat sessions hosted on workerID.
func (s *SQLiteStore) ListChatSessionsByWorker(ctx context.Context, workerID string) ([]store.ChatSession, error) {
	return s.queryChatSessions(ctx, `SELECT `+chatSessionSelectCols+` FROM chat_sessions
		WHERE worker_id = ? AND backend = 'agent' ORDER BY updated_at DESC`, workerID)
}

// GetChatSessionByTaskID returns the agent chat session linked to taskID.
func (s *SQLiteStore) GetChatSessionByTaskID(ctx context.Context, taskID string) (store.ChatSession, error) {
	cs, err := scanChatSession(s.queryRow(ctx, `SELECT `+chatSessionSelectCols+` FROM chat_sessions
		WHERE task_id = ? ORDER BY updated_at DESC LIMIT 1`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ChatSession{}, store.ErrNotFound
	}
	return cs, err
}

// ListChatSessionsByIssue returns the agent chat sessions linked to issueID, newest first.
func (s *SQLiteStore) ListChatSessionsByIssue(ctx context.Context, issueID string) ([]store.ChatSession, error) {
	return s.queryChatSessions(ctx, `SELECT `+chatSessionSelectCols+` FROM chat_sessions
		WHERE issue_id = ? ORDER BY updated_at DESC`, issueID)
}

func (s *SQLiteStore) queryChatSessions(ctx context.Context, q string, args ...any) ([]store.ChatSession, error) {
	return queryAll(ctx, s, scanChatSession, q, args...)
}

// UpdateChatSession writes every mutable column of an existing session.
func (s *SQLiteStore) UpdateChatSession(ctx context.Context, cs store.ChatSession) error {
	if cs.Backend == "" {
		cs.Backend = store.ChatBackendAgent
	}
	if cs.ProjectID == "" {
		cs.ProjectID = store.DefaultProjectID
	}
	res, err := s.exec(ctx, `
		UPDATE chat_sessions SET title = ?, title_source = ?, provider = ?, model = ?, updated_at = ?,
			backend = ?, worker_id = ?, agent = ?, account_id = ?, effort = ?, approval_mode = ?,
			cwd = ?, agent_session_id = ?, status = ?, fleet_tools = ?, last_error_json = ?,
			mcp_token_hash = ?, cause_json = ?, suspended_by = ?, suspended_prev = ?, notes_cursor = ?,
			project_id = ?, task_id = ?, issue_id = ?, origin = ?, parent_chat_id = ?,
			input_tokens = ?, output_tokens = ?, cache_read_tokens = ?, cache_create_tokens = ?
		WHERE id = ?
	`, cs.Title, cs.TitleSource, cs.Provider, cs.Model, FormatTime(time.Now().UTC()),
		cs.Backend, cs.WorkerID, cs.Agent, cs.AccountID, cs.Effort, cs.ApprovalMode,
		cs.Cwd, cs.AgentSessionID, cs.Status, BoolInt(cs.FleetTools), cs.LastErrorJSON,
		cs.MCPTokenHash, causeJSON(cs.Cause), cs.SuspendedBy, cs.SuspendedPrev, cs.NotesCursor,
		cs.ProjectID, cs.TaskID, cs.IssueID, cs.Origin, cs.ParentChatID,
		cs.InputTokens, cs.OutputTokens, cs.CacheReadTokens, cs.CacheCreateTokens, cs.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) RenameChatSession(ctx context.Context, id, title string) error {
	res, err := s.exec(ctx, `
		UPDATE chat_sessions SET title = ?, title_source = ?, updated_at = ? WHERE id = ?
	`, strings.TrimSpace(title), store.ChatTitleSourceUser, FormatTime(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) DeleteChatSession(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_messages WHERE session_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_events WHERE chat_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_tool_details WHERE chat_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_images WHERE chat_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM chat_sessions WHERE id = ?`, id)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_ = tx.Rollback()
		return store.ErrNotFound
	}
	return tx.Commit()
}

func (s *SQLiteStore) AppendChatMessage(ctx context.Context, m store.ChatMessage) (int64, error) {
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	ts := FormatTime(m.CreatedAt)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	res, err := tx.ExecContext(ctx, `
		INSERT INTO chat_messages (session_id, role, content, tool_json, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, m.SessionID, m.Role, m.Content, m.ToolJSON, ts)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET updated_at = ? WHERE id = ?`, ts, m.SessionID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *SQLiteStore) ListChatMessages(ctx context.Context, sessionID string) ([]store.ChatMessage, error) {
	rows, err := s.query(ctx, `
		SELECT id, session_id, role, content, tool_json, created_at
		FROM chat_messages WHERE session_id = ? ORDER BY id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []store.ChatMessage
	for rows.Next() {
		var m store.ChatMessage
		var ts string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.ToolJSON, &ts); err != nil {
			return nil, err
		}
		m.CreatedAt = ParseTime(ts)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) RecordUsage(ctx context.Context, u store.UsageEvent) error {
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	_, err := s.guardedExec(ctx, `
		INSERT INTO usage_events (provider, model, account_id, input_tokens, output_tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, u.Provider, u.Model, u.AccountID, u.InputTokens, u.OutputTokens, FormatTime(u.CreatedAt))
	return err
}

func (s *SQLiteStore) GetUsageSummary(ctx context.Context) (store.UsageSummary, error) {
	rows, err := s.query(ctx, `
		SELECT provider, model, COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0), COALESCE(SUM(requests), 0)
		FROM (
			SELECT provider, model, input_tokens, output_tokens, 1 AS requests FROM usage_events
			UNION ALL
			SELECT provider, model, input_tokens, output_tokens, requests FROM usage_daily
		)
		GROUP BY provider, model
		ORDER BY provider ASC, model ASC
	`)
	if err != nil {
		return store.UsageSummary{}, err
	}
	defer rows.Close()

	sum := store.UsageSummary{ByProvider: []store.UsageBucket{}, Quotas: []store.SubscriptionQuota{}}
	for rows.Next() {
		var b store.UsageBucket
		if err := rows.Scan(&b.Provider, &b.Model, &b.InputTokens, &b.OutputTokens, &b.Requests); err != nil {
			return store.UsageSummary{}, err
		}
		sum.TotalInputTokens += b.InputTokens
		sum.TotalOutputTokens += b.OutputTokens
		sum.TotalRequests += b.Requests
		sum.ByProvider = append(sum.ByProvider, b)
	}
	if err := rows.Err(); err != nil {
		return store.UsageSummary{}, err
	}
	if quotas, qErr := s.ListSubscriptionQuotas(ctx); qErr == nil {
		sum.Quotas = quotas
	}
	return sum, nil
}

func (s *SQLiteStore) UpsertSubscriptionQuota(ctx context.Context, q store.SubscriptionQuota) error {
	if q.UpdatedAt.IsZero() {
		q.UpdatedAt = time.Now().UTC()
	}
	if q.Label == "" {
		q.Label = q.Provider
	}
	if q.Source == "" {
		q.Source = "probe"
	}
	if q.ID == "" {
		q.ID = ids.UUID() // an existing (provider, window_label) row keeps its id
	}
	var resetAt any
	if q.ResetAt != nil {
		resetAt = FormatTime(*q.ResetAt)
	}
	_, err := s.exec(ctx, `
		INSERT INTO subscription_quotas (id, provider, label, window_label, used_percent, reset_at, source, worker_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, window_label) DO UPDATE SET
			label = excluded.label,
			used_percent = excluded.used_percent,
			reset_at = COALESCE(excluded.reset_at, subscription_quotas.reset_at),
			source = excluded.source,
			worker_id = CASE WHEN excluded.worker_id != '' THEN excluded.worker_id ELSE subscription_quotas.worker_id END,
			updated_at = excluded.updated_at
	`, q.ID, q.Provider, q.Label, q.WindowLabel, q.UsedPercent, resetAt, q.Source, q.WorkerID, FormatTime(q.UpdatedAt))
	return err
}

func (s *SQLiteStore) ListSubscriptionQuotas(ctx context.Context) ([]store.SubscriptionQuota, error) {
	rows, err := s.query(ctx, `
		SELECT id, provider, label, window_label, used_percent, reset_at, source, worker_id, updated_at
		FROM subscription_quotas
		ORDER BY provider ASC, window_label ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.SubscriptionQuota{}
	for rows.Next() {
		var q store.SubscriptionQuota
		var resetAt sql.NullString
		var updatedAt string
		if err := rows.Scan(&q.ID, &q.Provider, &q.Label, &q.WindowLabel, &q.UsedPercent, &resetAt, &q.Source, &q.WorkerID, &updatedAt); err != nil {
			return nil, err
		}
		if resetAt.Valid && resetAt.String != "" {
			rt := ParseTime(resetAt.String)
			q.ResetAt = &rt
		}
		q.UpdatedAt = ParseTime(updatedAt)
		out = append(out, q)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) GetAllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.query(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// GetSetting reads one setting; ok is false when the key is not stored.
func (s *SQLiteStore) GetSetting(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.queryRow(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

func (s *SQLiteStore) SetSettings(ctx context.Context, kv map[string]string) error {
	if len(kv) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	ts := FormatTime(time.Now().UTC())
	for k, v := range kv {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
		`, k, v, ts); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) UpsertMemory(ctx context.Context, m store.MemoryEntry) error {
	if m.Scope == "" {
		m.Scope = "fleet"
	}
	if m.ID == "" {
		m.ID = ids.UUID() // an existing (scope, key) row keeps its id
	}
	if m.MetaJSON == "" {
		m.MetaJSON = "{}"
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = time.Now().UTC()
	}
	_, err := s.exec(ctx, `
		INSERT INTO orchestrator_memory (id, scope, mem_key, summary, meta_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope, mem_key) DO UPDATE SET
			summary = excluded.summary,
			meta_json = excluded.meta_json,
			updated_at = excluded.updated_at
	`, m.ID, m.Scope, m.Key, m.Summary, m.MetaJSON, FormatTime(m.UpdatedAt))
	return err
}

func (s *SQLiteStore) ListMemory(ctx context.Context, scope string, limit int) ([]store.MemoryEntry, error) {
	if limit <= 0 {
		limit = 30
	}
	var (
		rows *sql.Rows
		err  error
	)
	if scope != "" {
		rows, err = s.query(ctx, `
			SELECT id, scope, mem_key, summary, meta_json, updated_at
			FROM orchestrator_memory WHERE scope = ?
			ORDER BY updated_at DESC LIMIT ?
		`, scope, limit)
	} else {
		rows, err = s.query(ctx, `
			SELECT id, scope, mem_key, summary, meta_json, updated_at
			FROM orchestrator_memory
			ORDER BY updated_at DESC LIMIT ?
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.MemoryEntry{}
	for rows.Next() {
		var e store.MemoryEntry
		var ts string
		if err := rows.Scan(&e.ID, &e.Scope, &e.Key, &e.Summary, &e.MetaJSON, &ts); err != nil {
			return nil, err
		}
		e.UpdatedAt = ParseTime(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteMemory(ctx context.Context, scope, key string) error {
	res, err := s.exec(ctx, `DELETE FROM orchestrator_memory WHERE scope = ? AND mem_key = ?`, scope, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}
