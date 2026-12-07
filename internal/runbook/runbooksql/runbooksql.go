// Package runbooksql is the runbook domain's store in the hub's SQLite database
// (internal/runbook). Its tables are in its own schema file (schema.sql), registered with
// the base schema; it shares the hub's connection and appends the domain's events to the
// event outbox in the transaction that makes them true.
package runbooksql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

// StorageKind is the Settings → Storage line the domain's tables make up.
const StorageKind = "runbooks"

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "runbook.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: StorageKind, Label: "Runbooks", RowBytes: 2000,
		Tables: []string{"runbook_revisions", "runbook_proofs", "runbook_applications", "runbook_targets", "runbook_grants"},
	}}})
}

// Store implements runbook.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ runbook.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) // written by formatTime: a zero time means the column was empty
	return t
}

func nullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", runbook.ErrNotFound, what)
	}
	return err
}

func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func toJSON(v any) string {
	b, err := json.Marshal(v, protocol.JSONOptions)
	if err != nil {
		return "null"
	}
	return string(b)
}

func fromJSON[T any](s string) T {
	var v T
	if s != "" {
		_ = json.Unmarshal([]byte(s), &v, protocol.JSONOptions) // written by toJSON: a bad value reads as empty
	}
	return v
}

func rollback(tx *sql.Tx) {
	_ = tx.Rollback() // nothing to report: committed already, or the change is abandoned
}

func (s *Store) appendEvents(ctx context.Context, tx *sql.Tx, evs []runbook.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if s.outbox == nil {
		return errors.New("the runbook store has no event outbox")
	}
	out := make([]events.Event, len(evs))
	for i, ev := range evs {
		out[i] = ev
	}
	return s.outbox.AppendTx(ctx, tx, out...)
}

func (s *Store) newSID(ctx context.Context, k ids.Kind, table string) (string, error) {
	return ids.New(k, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM `+table+` WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
}

func (s *Store) resolve(ctx context.Context, table string, k ids.Kind, ref, what string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no %s named", runbook.ErrNotFound, what)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if kind, _, ok := ids.Parse(ref); ok {
		if kind != k {
			return "", fmt.Errorf("%w: %s %s", runbook.ErrNotFound, what, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM `+table+` WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, what+" "+ref)
}

// --- revisions ------------------------------------------------------------------------

const revCols = `id, project_id, repo_id, repo, sha, run_id, run_sid, digest, host_file, scripts_json, steps_json, privileged, problem, created_at`

func scanRev(sc interface{ Scan(...any) error }, content bool) (runbook.Revision, error) {
	var (
		r                       runbook.Revision
		scripts, steps, created string
		privileged              int
	)
	if err := sc.Scan(&r.ID, &r.ProjectID, &r.RepoID, &r.Repo, &r.SHA, &r.RunID, &r.RunSID, &r.Digest, &r.HostFile, &scripts, &steps,
		&privileged, &r.Problem, &created); err != nil {
		return r, notFound(err, "runbook revision")
	}
	r.Scripts = fromJSON[[]runbook.Script](scripts)
	r.Steps = fromJSON[[]protocol.RunbookStep](steps)
	r.Privileged, r.CreatedAt = privileged != 0, parseTime(created)
	if r.Scripts == nil {
		r.Scripts = []runbook.Script{}
	}
	if r.Steps == nil {
		r.Steps = []protocol.RunbookStep{}
	}
	if !content {
		r.HostFile = ""
		for i := range r.Scripts {
			r.Scripts[i].Content = ""
		}
	}
	return r, nil
}

// PutRevision records a revision, once per repo and commit.
func (s *Store) PutRevision(ctx context.Context, r runbook.Revision) (runbook.Revision, bool, error) {
	if r.ID == "" {
		r.ID = ids.UUID()
	}
	r.CreatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO runbook_revisions (`+revCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ProjectID, r.RepoID, r.Repo, r.SHA, r.RunID, r.RunSID, r.Digest, r.HostFile, toJSON(r.Scripts), toJSON(r.Steps),
		boolInt(r.Privileged), r.Problem, formatTime(r.CreatedAt))
	if isUnique(err) {
		row := s.db.QueryRowContext(ctx, `SELECT `+revCols+` FROM runbook_revisions WHERE repo_id = ? AND sha = ?`, r.RepoID, r.SHA)
		got, err := scanRev(row, true)
		return got, false, err
	}
	if err != nil {
		return r, false, err
	}
	return r, true, nil
}

// GetRevision returns a revision with its scripts' content.
func (s *Store) GetRevision(ctx context.Context, id string) (runbook.Revision, error) {
	return scanRev(s.db.QueryRowContext(ctx, `SELECT `+revCols+` FROM runbook_revisions WHERE id = ?`, id), true)
}

// LatestRevision returns a repo's newest revision.
func (s *Store) LatestRevision(ctx context.Context, repoID string) (runbook.Revision, error) {
	return scanRev(s.db.QueryRowContext(ctx, `SELECT `+revCols+` FROM runbook_revisions WHERE repo_id = ?
		ORDER BY created_at DESC LIMIT 1`, repoID), true)
}

// LatestRevisions returns each repo's newest revision in a project.
func (s *Store) LatestRevisions(ctx context.Context, projectID string) ([]runbook.Revision, error) {
	q := `SELECT ` + revCols + ` FROM runbook_revisions r WHERE created_at = (SELECT MAX(created_at) FROM runbook_revisions x WHERE x.repo_id = r.repo_id)`
	var args []any
	if projectID != "" {
		q += ` AND project_id = ?`
		args = append(args, projectID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY repo`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runbook.Revision
	for rows.Next() {
		r, err := scanRev(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- proofs ---------------------------------------------------------------------------

const proofCols = `id, sid, project_id, repo_id, revision_id, digest, image, arch, state, machine_id, backend, error, refusals,
	first_json, second_json, created_at, started_at, finished_at`

func scanProof(sc interface{ Scan(...any) error }) (runbook.Proof, error) {
	var (
		p                      runbook.Proof
		first, second, created string
		started, finished      sql.NullString
	)
	if err := sc.Scan(&p.ID, &p.SID, &p.ProjectID, &p.RepoID, &p.RevisionID, &p.Digest, &p.Image, &p.Arch, &p.State, &p.MachineID,
		&p.Backend, &p.Error, &p.Refusals, &first, &second, &created, &started, &finished); err != nil {
		return p, notFound(err, "runbook proof")
	}
	p.First = fromJSON[[]protocol.RunbookStepReport](first)
	p.Second = fromJSON[[]protocol.RunbookStepReport](second)
	p.CreatedAt, p.StartedAt, p.FinishedAt = parseTime(created), nullTime(started), nullTime(finished)
	return p, nil
}

// CreateProof inserts a proof.
func (s *Store) CreateProof(ctx context.Context, p runbook.Proof) (runbook.Proof, error) {
	if p.ID == "" {
		p.ID = ids.UUID()
	}
	sid, err := s.newSID(ctx, ids.RunbookProof, "runbook_proofs")
	if err != nil {
		return p, err
	}
	p.SID, p.CreatedAt = sid, time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `INSERT INTO runbook_proofs (id, sid, project_id, repo_id, revision_id, digest, image, arch, state,
		error, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.SID, p.ProjectID, p.RepoID, p.RevisionID, p.Digest, p.Image, p.Arch, p.State, p.Error, formatTime(p.CreatedAt))
	return p, err
}

// GetProof returns a proof.
func (s *Store) GetProof(ctx context.Context, id string) (runbook.Proof, error) {
	return scanProof(s.db.QueryRowContext(ctx, `SELECT `+proofCols+` FROM runbook_proofs WHERE id = ?`, id))
}

// ResolveProof returns the id of the proof ref names.
func (s *Store) ResolveProof(ctx context.Context, ref string) (string, error) {
	return s.resolve(ctx, "runbook_proofs", ids.RunbookProof, ref, "runbook proof")
}

// LatestProof returns the newest proof of digest on image and arch.
func (s *Store) LatestProof(ctx context.Context, digest, image, arch string) (runbook.Proof, error) {
	return scanProof(s.db.QueryRowContext(ctx, `SELECT `+proofCols+` FROM runbook_proofs WHERE digest = ? AND image = ? AND arch = ?
		ORDER BY created_at DESC LIMIT 1`, digest, image, arch))
}

// ListProofs returns proofs in these states, oldest first.
func (s *Store) ListProofs(ctx context.Context, digest string, states ...protocol.ProofState) ([]runbook.Proof, error) {
	q := `SELECT ` + proofCols + ` FROM runbook_proofs WHERE 1 = 1`
	var args []any
	if digest != "" {
		q += ` AND digest = ?`
		args = append(args, digest)
	}
	if len(states) > 0 {
		q += ` AND state IN (?` + strings.Repeat(", ?", len(states)-1) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runbook.Proof
	for rows.Next() {
		p, err := scanProof(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ClaimProof moves a queued proof to running on machine.
func (s *Store) ClaimProof(ctx context.Context, id, machine string, at time.Time) (bool, error) {
	return affected(s.db.ExecContext(ctx, `UPDATE runbook_proofs SET state = ?, machine_id = ?, started_at = ? WHERE id = ? AND state = ?`,
		protocol.ProofRunning, machine, formatTime(at), id, protocol.ProofQueued))
}

// RequeueProof returns a running proof to queued.
func (s *Store) RequeueProof(ctx context.Context, id string, refused bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runbook_proofs SET state = ?, machine_id = '', started_at = NULL, refusals = refusals + ?
		WHERE id = ? AND state = ?`, protocol.ProofQueued, boolInt(refused), id, protocol.ProofRunning)
	return err
}

// FinishProof ends a proof that has not ended.
func (s *Store) FinishProof(ctx context.Context, p runbook.Proof, at time.Time) (bool, error) {
	return affected(s.db.ExecContext(ctx, `UPDATE runbook_proofs SET state = ?, backend = ?, error = ?, first_json = ?, second_json = ?,
		finished_at = ? WHERE id = ? AND (state IN (?, ?) OR (state = ? AND finished_at IS NULL))`,
		p.State, p.Backend, p.Error, toJSON(nonNilSteps(p.First)), toJSON(nonNilSteps(p.Second)), formatTime(at), p.ID,
		protocol.ProofQueued, protocol.ProofRunning, p.State))
}

func nonNilSteps(s []protocol.RunbookStepReport) []protocol.RunbookStepReport {
	if s == nil {
		return []protocol.RunbookStepReport{}
	}
	return s
}

// --- applications ---------------------------------------------------------------------

const appCols = `id, sid, project_id, repo_id, revision_id, digest, environment_id, state, reasons_json, requester, approver, key,
	error, created_at, approved_at, started_at, finished_at, updated_at`

func scanApp(sc interface{ Scan(...any) error }) (runbook.Application, error) {
	var (
		a                           runbook.Application
		reasons, created, updated   string
		approved, started, finished sql.NullString
	)
	if err := sc.Scan(&a.ID, &a.SID, &a.ProjectID, &a.RepoID, &a.RevisionID, &a.Digest, &a.EnvironmentID, &a.State, &reasons,
		&a.Requester, &a.Approver, &a.Key, &a.Error, &created, &approved, &started, &finished, &updated); err != nil {
		return a, notFound(err, "runbook application")
	}
	a.Reasons = fromJSON[[]runbook.Reason](reasons)
	a.CreatedAt, a.UpdatedAt = parseTime(created), parseTime(updated)
	a.ApprovedAt, a.StartedAt, a.FinishedAt = nullTime(approved), nullTime(started), nullTime(finished)
	return a, nil
}

// CreateApplication inserts an application with its targets, once per Key.
func (s *Store) CreateApplication(ctx context.Context, a runbook.Application) (runbook.Application, bool, error) {
	if a.Key != "" {
		row := s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM runbook_applications WHERE key = ?`, a.Key)
		if got, err := scanApp(row); err == nil {
			return got, false, nil
		}
	}
	if a.ID == "" {
		a.ID = ids.UUID()
	}
	sid, err := s.newSID(ctx, ids.RunbookApplication, "runbook_applications")
	if err != nil {
		return a, false, err
	}
	now := time.Now().UTC()
	a.SID, a.CreatedAt, a.UpdatedAt = sid, now, now
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, false, err
	}
	defer rollback(tx)
	_, err = tx.ExecContext(ctx, `INSERT INTO runbook_applications (`+appCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, ?)`,
		a.ID, a.SID, a.ProjectID, a.RepoID, a.RevisionID, a.Digest, a.EnvironmentID, a.State, toJSON(nonNilReasons(a.Reasons)), a.Requester,
		a.Approver, a.Key, a.Error, formatTime(now), formatTime(now))
	if err != nil {
		return a, false, err
	}
	for _, t := range a.Targets {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runbook_targets (application_id, machine_id, image, arch, state) VALUES (?, ?, ?, ?, ?)`,
			a.ID, t.MachineID, t.Image, t.Arch, t.State); err != nil {
			return a, false, err
		}
	}
	return a, true, tx.Commit()
}

func nonNilReasons(r []runbook.Reason) []runbook.Reason {
	if r == nil {
		return []runbook.Reason{}
	}
	return r
}

// GetApplication returns an application with its targets.
func (s *Store) GetApplication(ctx context.Context, id string) (runbook.Application, error) {
	a, err := scanApp(s.db.QueryRowContext(ctx, `SELECT `+appCols+` FROM runbook_applications WHERE id = ?`, id))
	if err != nil {
		return a, err
	}
	a.Targets, err = s.targets(ctx, `WHERE application_id = ? ORDER BY machine_id`, id)
	return a, err
}

// ResolveApplication returns the id of the application ref names.
func (s *Store) ResolveApplication(ctx context.Context, ref string) (string, error) {
	return s.resolve(ctx, "runbook_applications", ids.RunbookApplication, ref, "runbook application")
}

// ListApplications returns applications without their targets, newest first.
func (s *Store) ListApplications(ctx context.Context, f runbook.ApplicationFilter) ([]runbook.Application, error) {
	q := `SELECT ` + appCols + ` FROM runbook_applications WHERE 1 = 1`
	var args []any
	for _, c := range []struct{ col, v string }{{"project_id", f.ProjectID}, {"environment_id", f.EnvironmentID}, {"repo_id", f.RepoID}} {
		if c.v != "" {
			q += ` AND ` + c.col + ` = ?`
			args = append(args, c.v)
		}
	}
	if len(f.States) > 0 {
		q += ` AND state IN (?` + strings.Repeat(", ?", len(f.States)-1) + `)`
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q += ` ORDER BY created_at DESC`
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runbook.Application
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func statesIn(states []runbook.State) (string, []any) {
	args := make([]any, len(states))
	for i, st := range states {
		args[i] = st
	}
	return `(?` + strings.Repeat(", ?", len(states)-1) + `)`, args
}

// SetApplicationState moves an application from one of from to state.
func (s *Store) SetApplicationState(ctx context.Context, id string, from []runbook.State, state runbook.State, reasons []runbook.Reason,
	targets runbook.TargetState, evs ...runbook.Event) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	in, args := statesIn(from)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE runbook_applications SET state = ?, reasons_json = ?, updated_at = ? WHERE id = ? AND state IN `+in,
		append([]any{state, toJSON(nonNilReasons(reasons)), formatTime(time.Now()), id}, args...)...))
	if err != nil || !ok {
		return false, err
	}
	if targets != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE runbook_targets SET state = ? WHERE application_id = ? AND state IN (?, ?)`,
			targets, id, runbook.TargetWaiting, runbook.TargetPlanned); err != nil {
			return false, err
		}
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ApproveApplication moves an application awaiting approval to queued and records g.
func (s *Store) ApproveApplication(ctx context.Context, id string, g runbook.Grant) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	at := formatTime(g.ApprovedAt)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE runbook_applications SET state = ?, approver = ?, approved_at = ?, updated_at = ?
		WHERE id = ? AND state = ?`, runbook.StateQueued, g.Approver, at, at, id, runbook.StateAwaitingApproval))
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runbook_targets SET state = ? WHERE application_id = ? AND state = ?`,
		runbook.TargetQueued, id, runbook.TargetWaiting); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO runbook_grants (environment_id, repo_id, digest, privileged, scripts_json, approver,
		application_id, approved_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (environment_id, repo_id, digest) DO UPDATE SET approver = excluded.approver,
		application_id = excluded.application_id, approved_at = excluded.approved_at`,
		g.EnvironmentID, g.RepoID, g.Digest, boolInt(g.Privileged), toJSON(g.Scripts), g.Approver, g.ApplicationID, at); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// FinishApplication ends an application that has not ended.
func (s *Store) FinishApplication(ctx context.Context, id string, state runbook.State, errMsg string, at time.Time, evs ...runbook.Event) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	in, args := statesIn([]runbook.State{runbook.StateSucceeded, runbook.StateFailed, runbook.StateCanceled})
	ok, err := affected(tx.ExecContext(ctx, `UPDATE runbook_applications SET state = ?, error = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND state NOT IN `+in, append([]any{state, errMsg, formatTime(at), formatTime(at), id}, args...)...))
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runbook_targets SET state = ?, finished_at = ? WHERE application_id = ? AND state IN (?, ?, ?, ?)`,
		runbook.TargetCanceled, formatTime(at), id, runbook.TargetWaiting, runbook.TargetQueued, runbook.TargetApplying, runbook.TargetPlanned); err != nil {
		return false, err
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// --- targets ----------------------------------------------------------------------------

const targetCols = `application_id, machine_id, image, arch, state, steps_json, plan_json, error, started_at, finished_at`

func (s *Store) targets(ctx context.Context, where string, args ...any) ([]runbook.Target, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+targetCols+` FROM runbook_targets `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runbook.Target
	for rows.Next() {
		var (
			t                 runbook.Target
			steps, plan       string
			started, finished sql.NullString
		)
		if err := rows.Scan(&t.ApplicationID, &t.MachineID, &t.Image, &t.Arch, &t.State, &steps, &plan, &t.Error, &started, &finished); err != nil {
			return nil, err
		}
		t.Steps = fromJSON[[]protocol.RunbookStepReport](steps)
		t.Plan = fromJSON[[]protocol.RunbookStepReport](plan)
		t.StartedAt, t.FinishedAt = nullTime(started), nullTime(finished)
		out = append(out, t)
	}
	return out, rows.Err()
}

// ClaimTarget moves a queued target to applying, and its application.
func (s *Store) ClaimTarget(ctx context.Context, appID, machine string, at time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE runbook_targets SET state = ?, started_at = ?, steps_json = '[]' WHERE application_id = ?
		AND machine_id = ? AND state = ?`, runbook.TargetApplying, formatTime(at), appID, machine, runbook.TargetQueued))
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runbook_applications SET state = ?, started_at = COALESCE(started_at, ?), updated_at = ?
		WHERE id = ? AND state IN (?, ?)`, runbook.StateApplying, formatTime(at), formatTime(at), appID, runbook.StateQueued, runbook.StateApplying); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RequeueTarget returns an applying target to queued.
func (s *Store) RequeueTarget(ctx context.Context, appID, machine string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runbook_targets SET state = ?, started_at = NULL WHERE application_id = ? AND machine_id = ? AND state = ?`,
		runbook.TargetQueued, appID, machine, runbook.TargetApplying)
	return err
}

// PutTargetStep records one step of an applying target.
func (s *Store) PutTargetStep(ctx context.Context, appID, machine string, step protocol.RunbookStepReport) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT steps_json FROM runbook_targets WHERE application_id = ? AND machine_id = ? AND state = ?`,
		appID, machine, runbook.TargetApplying).Scan(&raw); err != nil {
		return notFound(err, "applying runbook target")
	}
	steps := fromJSON[[]protocol.RunbookStepReport](raw)
	for len(steps) <= step.Index {
		steps = append(steps, protocol.RunbookStepReport{Index: len(steps), Outcome: protocol.RunbookStepPending})
	}
	if step.Index >= 0 {
		steps[step.Index] = step
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runbook_targets SET steps_json = ? WHERE application_id = ? AND machine_id = ?`,
		toJSON(steps), appID, machine); err != nil {
		return err
	}
	return tx.Commit()
}

// PlanTarget records an applying target's plan pass.
func (s *Store) PlanTarget(ctx context.Context, appID, machine string, plan []protocol.RunbookStepReport) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runbook_targets SET state = ?, plan_json = ?, steps_json = '[]', started_at = NULL
		WHERE application_id = ? AND machine_id = ? AND state = ?`, runbook.TargetPlanned, toJSON(plan), appID, machine, runbook.TargetApplying)
	return err
}

// FinishTarget ends a target that has not ended.
func (s *Store) FinishTarget(ctx context.Context, t runbook.Target, at time.Time) (bool, error) {
	q := `UPDATE runbook_targets SET state = ?, error = ?, finished_at = ?`
	args := []any{t.State, t.Error, formatTime(at)}
	if t.Steps != nil {
		q += `, steps_json = ?`
		args = append(args, toJSON(t.Steps))
	}
	args = append(args, t.ApplicationID, t.MachineID, runbook.TargetWaiting, runbook.TargetQueued, runbook.TargetApplying)
	return affected(s.db.ExecContext(ctx, q+` WHERE application_id = ? AND machine_id = ? AND state IN (?, ?, ?)`, args...))
}

// ListTargets returns targets in these states, of machine.
func (s *Store) ListTargets(ctx context.Context, machine string, states ...runbook.TargetState) ([]runbook.Target, error) {
	where := `WHERE 1 = 1`
	var args []any
	if machine != "" {
		where += ` AND machine_id = ?`
		args = append(args, machine)
	}
	if len(states) > 0 {
		where += ` AND state IN (?` + strings.Repeat(", ?", len(states)-1) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	return s.targets(ctx, where+` ORDER BY application_id, machine_id`, args...)
}

// --- grants and history ---------------------------------------------------------------

// GetGrant returns an environment's grant of repoID's digest.
func (s *Store) GetGrant(ctx context.Context, envID, repoID, digest string) (runbook.Grant, error) {
	var (
		g                 runbook.Grant
		privileged        int
		scripts, approved string
	)
	err := s.db.QueryRowContext(ctx, `SELECT environment_id, repo_id, digest, privileged, scripts_json, approver, application_id, approved_at
		FROM runbook_grants WHERE environment_id = ? AND repo_id = ? AND digest = ?`, envID, repoID, digest).Scan(
		&g.EnvironmentID, &g.RepoID, &g.Digest, &privileged, &scripts, &g.Approver, &g.ApplicationID, &approved)
	if err != nil {
		return g, notFound(err, "runbook grant")
	}
	g.Privileged, g.Scripts, g.ApprovedAt = privileged != 0, fromJSON[[]runbook.Script](scripts), parseTime(approved)
	return g, nil
}

// LastApplied returns the revision of repoID that last succeeded in envID.
func (s *Store) LastApplied(ctx context.Context, envID, repoID string) (runbook.Revision, error) {
	var revID string
	err := s.db.QueryRowContext(ctx, `SELECT revision_id FROM runbook_applications WHERE environment_id = ? AND repo_id = ? AND state = ?
		ORDER BY finished_at DESC LIMIT 1`, envID, repoID, runbook.StateSucceeded).Scan(&revID)
	if err != nil {
		return runbook.Revision{}, notFound(err, "runbook applied in the environment")
	}
	return s.GetRevision(ctx, revID)
}

// DeleteRepo deletes a repo's records.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	return s.deleteWhere(ctx, "repo_id", repoID)
}

// DeleteProject deletes a project's records.
func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	return s.deleteWhere(ctx, "project_id", projectID)
}

func (s *Store) deleteWhere(ctx context.Context, col, v string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if col == "repo_id" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM runbook_grants WHERE repo_id = ?`, v); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `DELETE FROM runbook_grants WHERE repo_id IN (SELECT repo_id FROM runbook_revisions WHERE project_id = ?)`, v); err != nil {
		return err
	}
	// Proofs and applications go with their revisions (foreign keys within the domain).
	if _, err := tx.ExecContext(ctx, `DELETE FROM runbook_revisions WHERE `+col+` = ?`, v); err != nil {
		return err
	}
	return tx.Commit()
}
