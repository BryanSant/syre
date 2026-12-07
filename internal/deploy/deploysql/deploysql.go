// Package deploysql is the deploy domain's store in the hub's SQLite database
// (internal/deploy). Its tables are in its own schema file (schema.sql), registered with
// the base schema so every hub database has them; it shares the hub's connection and
// appends the domain's events to the event outbox in the transaction that makes them
// true.
package deploysql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

// StorageKind is the Settings → Storage line the domain's tables make up.
const StorageKind = "deploys"

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "deploy.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: StorageKind, Label: "Releases and deploys", RowBytes: 800,
		Tables: []string{"environments", "environment_targets", "secret_sets", "deploy_heads", "releases", "deploys", "deploy_targets", "deploy_decisions"},
	}}})
}

// Store implements deploy.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ deploy.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) // written by formatTime: a zero time means the column was empty
	return t
}

func scanNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", deploy.ErrNotFound, what)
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

// isUnique reports a UNIQUE constraint failure.
func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// newSID mints a short id of kind k, checked against table.
func (s *Store) newSID(ctx context.Context, k ids.Kind, table string) (string, error) {
	return ids.New(k, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM `+table+` WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
}

// resolve returns the id of the row of table ref names (its id or sid of kind k).
func (s *Store) resolve(ctx context.Context, table string, k ids.Kind, ref, what string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no %s named", deploy.ErrNotFound, what)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if kind, _, ok := ids.Parse(ref); ok {
		if kind != k {
			return "", fmt.Errorf("%w: %s %s", deploy.ErrNotFound, what, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM `+table+` WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, what+" "+ref)
}

// appendEvents records the domain's events in tx.
func (s *Store) appendEvents(ctx context.Context, tx *sql.Tx, evs []deploy.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if s.outbox == nil {
		return errors.New("the deploy store has no event outbox")
	}
	out := make([]events.Event, len(evs))
	for i, ev := range evs {
		out[i] = ev
	}
	return s.outbox.AppendTx(ctx, tx, out...)
}

// rollback abandons tx: deferred by every transaction, it does nothing once Commit ran
// (the error it then returns, sql.ErrTxDone, says only that).
func rollback(tx *sql.Tx) {
	_ = tx.Rollback() // nothing to report: committed already, or the change is abandoned
}

// --- environments -----------------------------------------------------------------

const envCols = `id, sid, project_id, name, kind, requires_approval, position, deployer, gitops_json, created_at, updated_at`

func scanEnv(sc interface{ Scan(...any) error }) (deploy.Environment, error) {
	var (
		e                deploy.Environment
		approval         int
		gitops           string
		created, updated string
	)
	if err := sc.Scan(&e.ID, &e.SID, &e.ProjectID, &e.Name, &e.Kind, &approval, &e.Position, &e.Deployer, &gitops, &created, &updated); err != nil {
		return e, notFound(err, "environment")
	}
	e.RequiresApproval = approval != 0
	e.CreatedAt, e.UpdatedAt = parseTime(created), parseTime(updated)
	if gitops != "" {
		e.GitOps = &deploy.GitOps{}
		if err := json.Unmarshal([]byte(gitops), e.GitOps); err != nil {
			return e, fmt.Errorf("environment %s: gitops: %w", e.SID, err)
		}
	}
	return e, nil
}

// gitOpsJSON is an environment's gitops column (empty for none).
func gitOpsJSON(g *deploy.GitOps) (string, error) {
	if g == nil {
		return "", nil
	}
	b, err := json.Marshal(g)
	return string(b), err
}

// CreateEnvironment inserts an environment.
func (s *Store) CreateEnvironment(ctx context.Context, e deploy.Environment) (deploy.Environment, error) {
	if e.ID == "" {
		e.ID = ids.UUID()
	}
	sid, err := s.newSID(ctx, ids.Environment, "environments")
	if err != nil {
		return e, err
	}
	e.SID = sid
	now := time.Now().UTC()
	e.CreatedAt, e.UpdatedAt = now, now
	gitops, err := gitOpsJSON(e.GitOps)
	if err != nil {
		return e, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO environments (`+envCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.SID, e.ProjectID, e.Name, e.Kind, boolInt(e.RequiresApproval), e.Position, e.Deployer, gitops, formatTime(now), formatTime(now))
	if isUnique(err) {
		return e, fmt.Errorf("%w: the project has an environment called %s", deploy.ErrConflict, e.Name)
	}
	e.Targets = []string{}
	return e, err
}

// UpdateEnvironment replaces an environment's name, kind, approval, position, deployer
// and gitops configuration.
func (s *Store) UpdateEnvironment(ctx context.Context, e deploy.Environment) error {
	gitops, err := gitOpsJSON(e.GitOps)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE environments SET name = ?, kind = ?, requires_approval = ?, position = ?, deployer = ?,
		gitops_json = ?, updated_at = ? WHERE id = ?`, e.Name, e.Kind, boolInt(e.RequiresApproval), e.Position, e.Deployer, gitops,
		formatTime(time.Now()), e.ID)
	if isUnique(err) {
		return fmt.Errorf("%w: the project has an environment called %s", deploy.ErrConflict, e.Name)
	}
	ok, err := affected(res, err)
	if err == nil && !ok {
		return fmt.Errorf("%w: environment %s", deploy.ErrNotFound, e.ID)
	}
	return err
}

// DeleteEnvironment deletes an environment; its targets, secret sets and deploys go
// with it (foreign keys within the domain).
func (s *Store) DeleteEnvironment(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE id = ?`, id)
	return err
}

// targetsOf fills the environments' targets.
func (s *Store) targetsOf(ctx context.Context, envs []deploy.Environment) error {
	if len(envs) == 0 {
		return nil
	}
	idx := map[string]int{}
	args := make([]any, len(envs))
	for i, e := range envs {
		idx[e.ID] = i
		args[i] = e.ID
		envs[i].Targets = []string{}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT environment_id, machine_id FROM environment_targets WHERE environment_id IN (`+
		placeholders(len(envs))+`) ORDER BY created_at, machine_id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var env, machine string
		if err := rows.Scan(&env, &machine); err != nil {
			return err
		}
		envs[idx[env]].Targets = append(envs[idx[env]].Targets, machine)
	}
	return rows.Err()
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

// GetEnvironment returns an environment with its targets.
func (s *Store) GetEnvironment(ctx context.Context, id string) (deploy.Environment, error) {
	e, err := scanEnv(s.db.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE id = ?`, id))
	if err != nil {
		return e, err
	}
	envs := []deploy.Environment{e}
	if err := s.targetsOf(ctx, envs); err != nil {
		return e, err
	}
	return envs[0], nil
}

// ResolveEnvironment returns the id of an environment by id, sid or name in a project.
func (s *Store) ResolveEnvironment(ctx context.Context, projectID, ref string) (string, error) {
	if projectID != "" && ref != "" {
		var id string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM environments WHERE project_id = ? AND name = ?`, projectID, ref).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	id, err := s.resolve(ctx, "environments", ids.Environment, ref, "environment")
	if err != nil || projectID == "" {
		return id, err
	}
	var p string
	if err := s.db.QueryRowContext(ctx, `SELECT project_id FROM environments WHERE id = ?`, id).Scan(&p); err != nil || p != projectID {
		return "", fmt.Errorf("%w: environment %s is not in the project", deploy.ErrNotFound, ref)
	}
	return id, nil
}

// ListEnvironments returns environments in promotion order.
func (s *Store) ListEnvironments(ctx context.Context, projectID string) ([]deploy.Environment, error) {
	q, args := `SELECT `+envCols+` FROM environments`, []any{}
	if projectID != "" {
		q, args = q+` WHERE project_id = ?`, append(args, projectID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY project_id, position, name`, args...)
	if err != nil {
		return nil, err
	}
	var out []deploy.Environment
	for rows.Next() {
		e, err := scanEnv(rows)
		if err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		out = append(out, e)
	}
	// Closed before targetsOf queries: the hub's database has one connection.
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, s.targetsOf(ctx, out)
}

// AddTarget adds a machine to an environment.
func (s *Store) AddTarget(ctx context.Context, envID, machineID string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO environment_targets (environment_id, machine_id, created_at) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, envID, machineID, formatTime(time.Now()))
	return err
}

// RemoveTarget removes a machine from an environment.
func (s *Store) RemoveTarget(ctx context.Context, envID, machineID string) (bool, error) {
	return affected(s.db.ExecContext(ctx, `DELETE FROM environment_targets WHERE environment_id = ? AND machine_id = ?`, envID, machineID))
}

// --- secret sets ------------------------------------------------------------------

func scanSet(sc interface{ Scan(...any) error }) (deploy.SecretSet, error) {
	var (
		set     deploy.SecretSet
		keys    string
		updated string
	)
	if err := sc.Scan(&set.ID, &set.EnvironmentID, &set.Name, &keys, &set.Sealed, &updated); err != nil {
		return set, notFound(err, "secret set")
	}
	if err := json.Unmarshal([]byte(keys), &set.Keys); err != nil {
		return set, fmt.Errorf("secret set %s: keys: %w", set.Name, err)
	}
	if set.Keys == nil {
		set.Keys = []string{}
	}
	set.UpdatedAt = parseTime(updated)
	return set, nil
}

const setCols = `id, environment_id, name, keys_json, sealed, updated_at`

// PutSecretSet inserts or replaces a secret set by (environment, name).
func (s *Store) PutSecretSet(ctx context.Context, set deploy.SecretSet) error {
	keys, err := json.Marshal(set.Keys)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO secret_sets (`+setCols+`) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (environment_id, name) DO UPDATE SET keys_json = excluded.keys_json, sealed = excluded.sealed,
		updated_at = excluded.updated_at`,
		set.ID, set.EnvironmentID, set.Name, string(keys), set.Sealed, formatTime(set.UpdatedAt))
	return err
}

// GetSecretSet returns a secret set with its sealed values.
func (s *Store) GetSecretSet(ctx context.Context, envID, name string) (deploy.SecretSet, error) {
	return scanSet(s.db.QueryRowContext(ctx, `SELECT `+setCols+` FROM secret_sets WHERE environment_id = ? AND name = ?`, envID, name))
}

// ListSecretSets returns an environment's secret sets by name.
func (s *Store) ListSecretSets(ctx context.Context, envID string) ([]deploy.SecretSet, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+setCols+` FROM secret_sets WHERE environment_id = ? ORDER BY name`, envID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.SecretSet
	for rows.Next() {
		set, err := scanSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, set)
	}
	return out, rows.Err()
}

// DeleteSecretSet deletes a secret set.
func (s *Store) DeleteSecretSet(ctx context.Context, envID, name string) (bool, error) {
	return affected(s.db.ExecContext(ctx, `DELETE FROM secret_sets WHERE environment_id = ? AND name = ?`, envID, name))
}

// --- heads ------------------------------------------------------------------------

const headCols = `project_id, repo_id, repo, run_id, run_sid, sha, passed, deploy_file, compose_json, problem, finished_at,
	external, external_summary, external_url, external_digest`

// PutHead records a repo's latest run, unless the head on record is of another run that
// finished later.
func (s *Store) PutHead(ctx context.Context, h deploy.Head) (bool, error) {
	compose := h.ComposeFiles
	if compose == nil {
		compose = map[string]string{}
	}
	raw, err := json.Marshal(compose, json.Deterministic(true))
	if err != nil {
		return false, err
	}
	return affected(s.db.ExecContext(ctx, `INSERT INTO deploy_heads (`+headCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, '', '', '', '')
		ON CONFLICT (project_id, repo_id) DO UPDATE SET repo = excluded.repo, run_id = excluded.run_id, run_sid = excluded.run_sid,
		sha = excluded.sha, passed = excluded.passed, deploy_file = excluded.deploy_file, compose_json = excluded.compose_json,
		problem = CASE WHEN deploy_heads.run_id = excluded.run_id THEN deploy_heads.problem ELSE '' END,
		external = CASE WHEN deploy_heads.sha = excluded.sha THEN deploy_heads.external ELSE '' END,
		external_summary = CASE WHEN deploy_heads.sha = excluded.sha THEN deploy_heads.external_summary ELSE '' END,
		external_url = CASE WHEN deploy_heads.sha = excluded.sha THEN deploy_heads.external_url ELSE '' END,
		external_digest = CASE WHEN deploy_heads.sha = excluded.sha THEN deploy_heads.external_digest ELSE '' END,
		finished_at = excluded.finished_at
		WHERE deploy_heads.run_id = excluded.run_id OR deploy_heads.finished_at <= excluded.finished_at`,
		h.ProjectID, h.RepoID, h.Repo, h.RunID, h.RunSID, h.SHA, boolInt(h.Passed), h.DeployFile, string(raw), formatTime(h.FinishedAt)))
}

// SetHeadProblem records why a head cannot be released.
func (s *Store) SetHeadProblem(ctx context.Context, projectID, repoID, problem string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_heads SET problem = ? WHERE project_id = ? AND repo_id = ?`, problem, projectID, repoID)
	return err
}

// ListHeads returns a project's heads by repo name.
func (s *Store) ListHeads(ctx context.Context, projectID string) ([]deploy.Head, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+headCols+` FROM deploy_heads WHERE project_id = ? ORDER BY repo, repo_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.Head
	for rows.Next() {
		var (
			h                 deploy.Head
			passed            int
			compose, finished string
		)
		if err := rows.Scan(&h.ProjectID, &h.RepoID, &h.Repo, &h.RunID, &h.RunSID, &h.SHA, &passed, &h.DeployFile, &compose, &h.Problem, &finished,
			&h.External.State, &h.External.Summary, &h.External.URL, &h.External.Digest); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(compose), &h.ComposeFiles); err != nil {
			return nil, fmt.Errorf("head of %s: compose files: %w", h.Repo, err)
		}
		h.Passed, h.FinishedAt = passed != 0, parseTime(finished)
		out = append(out, h)
	}
	return out, rows.Err()
}

// SetHeadExternal records a head's external CI while its commit is still sha.
func (s *Store) SetHeadExternal(ctx context.Context, projectID, repoID, sha string, ext deploy.ExternalCheck) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_heads SET external = ?, external_summary = ?, external_url = ?, external_digest = ?
		WHERE project_id = ? AND repo_id = ? AND sha = ?`, string(ext.State), ext.Summary, ext.URL, ext.Digest, projectID, repoID, sha)
	return err
}

// GatedProjects lists the projects with a head whose external CI the gate waits for.
func (s *Store) GatedProjects(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT project_id FROM deploy_heads WHERE passed = 1 AND external IN (?, ?, ?, ?) ORDER BY project_id`,
		string(deploy.ExternalNone), string(deploy.ExternalPending), string(deploy.ExternalFailed), string(deploy.ExternalUnknown))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- release gates ----------------------------------------------------------------

// PutReleaseGate inserts or replaces a repo's release gate.
func (s *Store) PutReleaseGate(ctx context.Context, g deploy.ReleaseGate) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO release_gates (project_id, repo_id, external_checks, updated_by, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (project_id, repo_id) DO UPDATE SET external_checks = excluded.external_checks, updated_by = excluded.updated_by,
		updated_at = excluded.updated_at`, g.ProjectID, g.RepoID, boolInt(g.ExternalChecks), g.UpdatedBy, formatTime(g.UpdatedAt))
	return err
}

// ListReleaseGates returns a project's release gates.
func (s *Store) ListReleaseGates(ctx context.Context, projectID string) ([]deploy.ReleaseGate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, repo_id, external_checks, updated_by, updated_at FROM release_gates
		WHERE project_id = ? ORDER BY repo_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.ReleaseGate
	for rows.Next() {
		var (
			g   deploy.ReleaseGate
			ext int
			upd string
		)
		if err := rows.Scan(&g.ProjectID, &g.RepoID, &ext, &g.UpdatedBy, &upd); err != nil {
			return nil, err
		}
		g.ExternalChecks, g.UpdatedAt = ext != 0, parseTime(upd)
		out = append(out, g)
	}
	return out, rows.Err()
}

// --- releases ---------------------------------------------------------------------

const releaseCols = `id, sid, project_id, content_key, repos_json, services_json, created_at`

func scanRelease(sc interface{ Scan(...any) error }) (deploy.Release, error) {
	var (
		r                        deploy.Release
		repos, services, created string
	)
	if err := sc.Scan(&r.ID, &r.SID, &r.ProjectID, &r.Key, &repos, &services, &created); err != nil {
		return r, notFound(err, "release")
	}
	if err := json.Unmarshal([]byte(repos), &r.Repos); err != nil {
		return r, fmt.Errorf("release %s: repos: %w", r.SID, err)
	}
	if err := json.Unmarshal([]byte(services), &r.Services, protocol.JSONOptions); err != nil {
		return r, fmt.Errorf("release %s: services: %w", r.SID, err)
	}
	r.CreatedAt = parseTime(created)
	return r, nil
}

// CreateRelease inserts a release, or returns the project's release with its key.
func (s *Store) CreateRelease(ctx context.Context, r deploy.Release, evs func(deploy.Release) []deploy.Event) (deploy.Release, bool, error) {
	if r.ProjectID == "" || r.Key == "" {
		return r, false, errors.New("a release names its project and has a content key")
	}
	prev, err := scanRelease(s.db.QueryRowContext(ctx, `SELECT `+releaseCols+` FROM releases WHERE project_id = ? AND content_key = ?`, r.ProjectID, r.Key))
	if err == nil {
		return prev, false, nil
	}
	if !errors.Is(err, deploy.ErrNotFound) {
		return r, false, err
	}
	if r.ID == "" {
		r.ID = ids.UUID()
	}
	if r.SID == "" {
		if r.SID, err = s.newSID(ctx, ids.Release, "releases"); err != nil {
			return r, false, err
		}
	}
	for i := range r.Services {
		r.Services[i].Secrets = nil // values are never pinned
	}
	repos, err := json.Marshal(r.Repos)
	if err != nil {
		return r, false, err
	}
	services, err := json.Marshal(r.Services, protocol.JSONOptions)
	if err != nil {
		return r, false, err
	}
	r.CreatedAt = time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, false, err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, `INSERT INTO releases (`+releaseCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.SID, r.ProjectID, r.Key, string(repos), string(services), formatTime(r.CreatedAt)); err != nil {
		return r, false, err
	}
	if evs != nil {
		if err := s.appendEvents(ctx, tx, evs(r)); err != nil {
			return r, false, err
		}
	}
	return r, true, tx.Commit()
}

// GetRelease returns a release.
func (s *Store) GetRelease(ctx context.Context, id string) (deploy.Release, error) {
	return scanRelease(s.db.QueryRowContext(ctx, `SELECT `+releaseCols+` FROM releases WHERE id = ?`, id))
}

// ResolveRelease returns a release's id by id or sid.
func (s *Store) ResolveRelease(ctx context.Context, ref string) (string, error) {
	return s.resolve(ctx, "releases", ids.Release, ref, "release")
}

// ListReleases returns releases, newest first.
func (s *Store) ListReleases(ctx context.Context, projectID string, limit int) ([]deploy.Release, error) {
	q, args := `SELECT `+releaseCols+` FROM releases`, []any{}
	if projectID != "" {
		q, args = q+` WHERE project_id = ?`, append(args, projectID)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.Release
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- deploys ----------------------------------------------------------------------

const deployCols = `id, sid, project_id, release_id, environment_id, state, triggered_by, request_key, requester, approver,
	previous_release_id, error, gitops_json, created_at, approved_at, started_at, finished_at, updated_at`

func scanDeploy(sc interface{ Scan(...any) error }) (deploy.Deploy, error) {
	var (
		d                          deploy.Deploy
		gitops                     string
		created, updated           string
		approved, started, finised sql.NullString
	)
	if err := sc.Scan(&d.ID, &d.SID, &d.ProjectID, &d.ReleaseID, &d.EnvironmentID, &d.State, &d.Trigger, &d.Key, &d.Requester,
		&d.Approver, &d.PreviousReleaseID, &d.Error, &gitops, &created, &approved, &started, &finised, &updated); err != nil {
		return d, notFound(err, "deploy")
	}
	d.CreatedAt, d.UpdatedAt = parseTime(created), parseTime(updated)
	d.ApprovedAt, d.StartedAt, d.FinishedAt = scanNullTime(approved), scanNullTime(started), scanNullTime(finised)
	if gitops != "" {
		d.GitOps = &deploy.GitOpsApply{}
		if err := json.Unmarshal([]byte(gitops), d.GitOps); err != nil {
			return d, fmt.Errorf("deploy %s: gitops: %w", d.SID, err)
		}
	}
	return d, nil
}

// insertTargets adds a deploy's targets, queued.
func insertTargets(ctx context.Context, tx *sql.Tx, deployID string, targets []string) error {
	for _, m := range targets {
		if _, err := tx.ExecContext(ctx, `INSERT INTO deploy_targets (deploy_id, machine_id, state) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, deployID, m, protocol.DeployQueued); err != nil {
			return err
		}
	}
	return nil
}

// CreateDeploy inserts a deploy with its targets, or returns the deploy with its key.
func (s *Store) CreateDeploy(ctx context.Context, d deploy.Deploy, targets []string, evs func(deploy.Deploy) []deploy.Event) (deploy.Deploy, bool, error) {
	if d.Key != "" {
		prev, err := scanDeploy(s.db.QueryRowContext(ctx, `SELECT `+deployCols+` FROM deploys WHERE request_key = ?`, d.Key))
		if err == nil {
			return prev, false, nil
		}
		if !errors.Is(err, deploy.ErrNotFound) {
			return d, false, err
		}
	}
	var err error
	if d.ID == "" {
		d.ID = ids.UUID()
	}
	if d.SID == "" {
		if d.SID, err = s.newSID(ctx, ids.Deploy, "deploys"); err != nil {
			return d, false, err
		}
	}
	now := time.Now().UTC()
	d.CreatedAt, d.UpdatedAt = now, now
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return d, false, err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, `INSERT INTO deploys (`+deployCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, NULL, NULL, NULL, ?)`,
		d.ID, d.SID, d.ProjectID, d.ReleaseID, d.EnvironmentID, d.State, d.Trigger, d.Key, d.Requester, d.Approver,
		d.PreviousReleaseID, d.Error, formatTime(now), formatTime(now)); err != nil {
		return d, false, err
	}
	if err := insertTargets(ctx, tx, d.ID, targets); err != nil {
		return d, false, err
	}
	if evs != nil {
		if err := s.appendEvents(ctx, tx, evs(d)); err != nil {
			return d, false, err
		}
	}
	return d, true, tx.Commit()
}

const targetCols = `deploy_id, machine_id, state, health, rolled_back, rollback_asked, note, error, log_tail, started_at, finished_at`

func scanTarget(sc interface{ Scan(...any) error }) (deploy.Target, error) {
	var (
		t                   deploy.Target
		rolledBack, rollbck int
		started, finished   sql.NullString
	)
	if err := sc.Scan(&t.DeployID, &t.MachineID, &t.State, &t.Health, &rolledBack, &rollbck, &t.Note, &t.Error, &t.LogTail, &started, &finished); err != nil {
		return t, notFound(err, "deploy target")
	}
	t.RolledBack, t.Rollback = rolledBack != 0, rollbck != 0
	t.StartedAt, t.FinishedAt = scanNullTime(started), scanNullTime(finished)
	return t, nil
}

// GetDeploy returns a deploy with its targets.
func (s *Store) GetDeploy(ctx context.Context, id string) (deploy.Deploy, error) {
	d, err := scanDeploy(s.db.QueryRowContext(ctx, `SELECT `+deployCols+` FROM deploys WHERE id = ?`, id))
	if err != nil {
		return d, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+targetCols+` FROM deploy_targets WHERE deploy_id = ? ORDER BY machine_id`, id)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return d, err
		}
		d.Targets = append(d.Targets, t)
	}
	return d, rows.Err()
}

// ResolveDeploy returns a deploy's id by id or sid.
func (s *Store) ResolveDeploy(ctx context.Context, ref string) (string, error) {
	return s.resolve(ctx, "deploys", ids.Deploy, ref, "deploy")
}

// ListDeploys returns deploys without their targets, newest first.
func (s *Store) ListDeploys(ctx context.Context, f deploy.DeployFilter) ([]deploy.Deploy, error) {
	var (
		where []string
		args  []any
	)
	for _, c := range []struct{ col, v string }{{"project_id", f.ProjectID}, {"environment_id", f.EnvironmentID}, {"release_id", f.ReleaseID}} {
		if c.v != "" {
			where, args = append(where, c.col+" = ?"), append(args, c.v)
		}
	}
	if len(f.States) > 0 {
		where = append(where, "state IN ("+placeholders(len(f.States))+")")
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q := `SELECT ` + deployCols + ` FROM deploys`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.Deploy
	for rows.Next() {
		d, err := scanDeploy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ApproveDeploy moves a deploy awaiting approval to queued with its targets, and records
// the decision.
func (s *Store) ApproveDeploy(ctx context.Context, dec deploy.Decision, targets []string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	at := formatTime(dec.DecidedAt)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE deploys SET state = ?, approver = ?, approved_at = ?, updated_at = ?
		WHERE id = ? AND state = ?`, protocol.DeployQueued, dec.Person, at, at, dec.DeployID, protocol.DeployAwaitingApproval))
	if err != nil || !ok {
		return ok, err
	}
	if err := insertTargets(ctx, tx, dec.DeployID, targets); err != nil {
		return false, err
	}
	if err := insertDecision(ctx, tx, dec); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// DenyDeploy ends a deploy awaiting approval canceled, with evs, and records the decision.
func (s *Store) DenyDeploy(ctx context.Context, dec deploy.Decision, reason string, evs ...deploy.Event) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	at := formatTime(dec.DecidedAt)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE deploys SET state = ?, error = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND state = ?`, protocol.DeployCanceled, reason, at, at, dec.DeployID, protocol.DeployAwaitingApproval))
	if err != nil || !ok {
		return ok, err
	}
	if err := insertDecision(ctx, tx, dec); err != nil {
		return false, err
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func insertDecision(ctx context.Context, tx *sql.Tx, dec deploy.Decision) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO deploy_decisions (deploy_id, project_id, environment_id, environment_kind, verdict, person,
		available_at, decided_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, dec.DeployID, dec.ProjectID, dec.EnvironmentID, dec.EnvironmentKind,
		dec.Verdict, dec.Person, formatTime(dec.AvailableAt), formatTime(dec.DecidedAt))
	return err
}

// ListDecisions returns decisions on deploys, newest first.
func (s *Store) ListDecisions(ctx context.Context, f deploy.DecisionFilter) ([]deploy.Decision, error) {
	q, args := `SELECT deploy_id, project_id, environment_id, environment_kind, verdict, person, available_at, decided_at
		FROM deploy_decisions WHERE decided_at >= ?`, []any{formatTime(f.Since)}
	if f.ProjectID != "" {
		q, args = q+` AND project_id = ?`, append(args, f.ProjectID)
	}
	q += ` ORDER BY decided_at DESC, deploy_id`
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.Decision
	for rows.Next() {
		var (
			d                  deploy.Decision
			available, decided string
		)
		if err := rows.Scan(&d.DeployID, &d.ProjectID, &d.EnvironmentID, &d.EnvironmentKind, &d.Verdict, &d.Person, &available, &decided); err != nil {
			return nil, err
		}
		d.AvailableAt, d.DecidedAt = parseTime(available), parseTime(decided)
		out = append(out, d)
	}
	return out, rows.Err()
}

// deleteByID deletes the rows of table whose id is in ids, in batches.
func (s *Store) deleteByID(ctx context.Context, table string, ids []string) (int, error) {
	n := 0
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 200)]
		ids = ids[len(batch):]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE id IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return n, err
		}
		k, err := res.RowsAffected()
		if err != nil {
			return n, err
		}
		n += int(k)
	}
	return n, nil
}

// DeleteDeploys deletes deploys and their targets.
func (s *Store) DeleteDeploys(ctx context.Context, ids []string) (int, error) {
	return s.deleteByID(ctx, "deploys", ids)
}

// DeleteReleases deletes releases and their deploys.
func (s *Store) DeleteReleases(ctx context.Context, ids []string) (int, error) {
	return s.deleteByID(ctx, "releases", ids)
}

// StartDeploy records the environment's release when the deploy started (once).
func (s *Store) StartDeploy(ctx context.Context, id, previousReleaseID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploys SET previous_release_id = ?, started_at = ?, state = ?, updated_at = ?
		WHERE id = ? AND started_at IS NULL AND state = ?`,
		previousReleaseID, formatTime(at), protocol.DeployApplying, formatTime(at), id, protocol.DeployQueued)
	return err
}

// SetDeployGitOps records what a gitops deploy did in its manifests repo.
func (s *Store) SetDeployGitOps(ctx context.Context, id string, g deploy.GitOpsApply) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE deploys SET gitops_json = ?, updated_at = ? WHERE id = ?`, string(b), formatTime(time.Now()), id)
	return err
}

// finalStates are the deploy states a deploy ends in.
var finalStates = []any{protocol.DeploySucceeded, protocol.DeployFailed, protocol.DeployRolledBack, protocol.DeployCanceled}

// SetDeployState moves a deploy that has not ended to state.
func (s *Store) SetDeployState(ctx context.Context, id string, state protocol.DeployState) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploys SET state = ?, updated_at = ? WHERE id = ? AND state NOT IN (`+placeholders(len(finalStates))+`)`,
		append([]any{state, formatTime(time.Now()), id}, finalStates...)...)
	return err
}

// FinishDeploy ends a deploy that has not ended, with evs.
func (s *Store) FinishDeploy(ctx context.Context, id string, state protocol.DeployState, errMsg string, at time.Time, evs ...deploy.Event) (bool, error) {
	if !state.Final() {
		return false, errors.New("not a final deploy state: " + string(state))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	now := formatTime(at)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE deploys SET state = ?, error = ?, finished_at = ?, updated_at = ?
		WHERE id = ? AND state NOT IN (`+placeholders(len(finalStates))+`)`,
		append([]any{state, errMsg, now, now, id}, finalStates...)...))
	if err != nil || !ok {
		return ok, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deploy_targets SET state = ?, finished_at = ? WHERE deploy_id = ? AND state IN (?, ?, ?)`,
		protocol.DeployCanceled, now, id, protocol.DeployQueued, protocol.DeployApplying, protocol.DeployHealthCheck); err != nil {
		return false, err
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ClaimTarget moves a queued target to applying.
func (s *Store) ClaimTarget(ctx context.Context, deployID, machineID string, at time.Time) (bool, error) {
	return affected(s.db.ExecContext(ctx, `UPDATE deploy_targets SET state = ?, started_at = ?, note = '', error = ''
		WHERE deploy_id = ? AND machine_id = ? AND state = ?`, protocol.DeployApplying, formatTime(at), deployID, machineID, protocol.DeployQueued))
}

// RequeueTarget returns an applying target to queued.
func (s *Store) RequeueTarget(ctx context.Context, deployID, machineID, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_targets SET state = ?, started_at = NULL, note = ?
		WHERE deploy_id = ? AND machine_id = ? AND state = ?`, protocol.DeployQueued, note, deployID, machineID, protocol.DeployApplying)
	return err
}

// UpdateTarget records a progress report of a target that has not ended.
func (s *Store) UpdateTarget(ctx context.Context, deployID, machineID string, state protocol.DeployState, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_targets SET state = ?, note = ? WHERE deploy_id = ? AND machine_id = ? AND state IN (?, ?)`,
		state, note, deployID, machineID, protocol.DeployApplying, protocol.DeployHealthCheck)
	return err
}

// FinishTarget records how a target ended.
func (s *Store) FinishTarget(ctx context.Context, t deploy.Target, at time.Time) (bool, error) {
	return affected(s.db.ExecContext(ctx, `UPDATE deploy_targets SET state = ?, health = CASE WHEN ? != '' THEN ? ELSE health END,
		rolled_back = ?, error = ?, log_tail = CASE WHEN ? != '' THEN ? ELSE log_tail END, finished_at = ?
		WHERE deploy_id = ? AND machine_id = ? AND (state IN (?, ?, ?) OR (state = ? AND rollback_asked = 1))`,
		t.State, t.Health, t.Health, boolInt(t.RolledBack), t.Error, t.LogTail, t.LogTail, formatTime(at), t.DeployID, t.MachineID,
		protocol.DeployQueued, protocol.DeployApplying, protocol.DeployHealthCheck, protocol.DeploySucceeded))
}

// SetTargetRollback records that the hub asked a succeeded target to roll back.
func (s *Store) SetTargetRollback(ctx context.Context, deployID, machineID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE deploy_targets SET rollback_asked = 1 WHERE deploy_id = ? AND machine_id = ? AND state = ?`,
		deployID, machineID, protocol.DeploySucceeded)
	return err
}

// ListTargets returns targets in these states (on machineID, or every machine for "").
func (s *Store) ListTargets(ctx context.Context, machineID string, states ...protocol.DeployState) ([]deploy.Target, error) {
	var (
		where []string
		args  []any
	)
	if machineID != "" {
		where, args = append(where, "machine_id = ?"), append(args, machineID)
	}
	if len(states) > 0 {
		where = append(where, "state IN ("+placeholders(len(states))+")")
		for _, st := range states {
			args = append(args, st)
		}
	}
	q := `SELECT ` + targetCols + ` FROM deploy_targets`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY deploy_id, machine_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deploy.Target
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteProject deletes everything of a project.
func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	for _, q := range []string{
		`DELETE FROM deploys WHERE project_id = ?`,
		`DELETE FROM deploy_decisions WHERE project_id = ?`,
		`DELETE FROM releases WHERE project_id = ?`,
		`DELETE FROM environments WHERE project_id = ?`,
		`DELETE FROM deploy_heads WHERE project_id = ?`,
		`DELETE FROM release_gates WHERE project_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, projectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteRepo deletes a repo's heads and release gates.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	for _, q := range []string{`DELETE FROM deploy_heads WHERE repo_id = ?`, `DELETE FROM release_gates WHERE repo_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, repoID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
