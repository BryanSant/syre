package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Pipeline runs at a commit and their steps (docs/design/factory.md, "Pipeline runs").

const pipelineRunCols = `id, sid, project_id, repo_id, ref, sha, triggered_by, task_id, worker_id, state, error,
	requires_json, refusals, digest_json, created_at, started_at, finished_at, updated_at`

func scanPipelineRun(sc interface{ Scan(...any) error }) (store.PipelineRun, error) {
	var (
		r                 store.PipelineRun
		requires          string
		created, updated  string
		started, finished sql.NullString
	)
	if err := sc.Scan(&r.ID, &r.SID, &r.ProjectID, &r.RepoID, &r.Ref, &r.SHA, &r.Trigger, &r.TaskID, &r.WorkerID,
		&r.State, &r.Error, &requires, &r.Refusals, &r.DigestJSON, &created, &started, &finished, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.PipelineRun{}, store.ErrNotFound
		}
		return store.PipelineRun{}, err
	}
	if requires != "" && requires != "{}" {
		_ = json.Unmarshal([]byte(requires), &r.Requires)
	}
	r.CreatedAt = parseTime(created)
	r.UpdatedAt = parseTime(updated)
	r.StartedAt = scanNullTime(started)
	r.FinishedAt = scanNullTime(finished)
	return r, nil
}

func requiresJSON(h store.IssueHints) string {
	b, err := json.Marshal(h)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// CreatePipelineRun inserts a run.
func (s *SQLiteStore) CreatePipelineRun(ctx context.Context, r store.PipelineRun) (store.PipelineRun, error) {
	if r.ProjectID == "" || r.RepoID == "" {
		return r, errors.New("a pipeline run names its project and repo")
	}
	if err := s.assignIDs(ctx, ids.PipelineRun, &r.ID, &r.SID); err != nil {
		return r, err
	}
	now := time.Now().UTC()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	r.UpdatedAt = now
	if r.State == "" {
		r.State = protocol.PipelineQueued
	}
	if r.Trigger == "" {
		r.Trigger = store.PipelineTriggerManual
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pipeline_runs (`+pipelineRunCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.SID, r.ProjectID, r.RepoID, r.Ref, r.SHA, r.Trigger, r.TaskID, r.WorkerID, r.State, r.Error,
		requiresJSON(r.Requires), r.Refusals, r.DigestJSON, formatTime(r.CreatedAt), nullTime(r.StartedAt), nullTime(r.FinishedAt),
		formatTime(r.UpdatedAt))
	if err != nil {
		return r, err
	}
	return r, nil
}

// GetPipelineRun returns a run with its steps.
func (s *SQLiteStore) GetPipelineRun(ctx context.Context, id string) (store.PipelineRun, error) {
	r, err := scanPipelineRun(s.db.QueryRowContext(ctx, `SELECT `+pipelineRunCols+` FROM pipeline_runs WHERE id = ?`, id))
	if err != nil {
		return r, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+pipelineStepCols+` FROM pipeline_steps WHERE run_id = ? ORDER BY idx`, id)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		st, err := scanPipelineStep(rows)
		if err != nil {
			return r, err
		}
		r.Steps = append(r.Steps, st)
	}
	return r, rows.Err()
}

// ListPipelineRuns returns runs without their steps, newest first.
func (s *SQLiteStore) ListPipelineRuns(ctx context.Context, f store.PipelineRunFilter) ([]store.PipelineRun, error) {
	var (
		where []string
		args  []any
	)
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.RepoID != "" {
		where, args = append(where, "repo_id = ?"), append(args, f.RepoID)
	}
	if f.WorkerID != "" {
		where, args = append(where, "worker_id = ?"), append(args, f.WorkerID)
	}
	if f.Ref != "" {
		where, args = append(where, "ref = ?"), append(args, f.Ref)
	}
	if len(f.States) > 0 {
		where = append(where, "state IN ("+strings.TrimSuffix(strings.Repeat("?, ", len(f.States)), ", ")+")")
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q := `SELECT ` + pipelineRunCols + ` FROM pipeline_runs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC`
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	q += ` LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PipelineRun
	for rows.Next() {
		r, err := scanPipelineRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimPipelineRun moves a queued run to running on workerID.
func (s *SQLiteStore) ClaimPipelineRun(ctx context.Context, id, workerID string, at time.Time) (bool, error) {
	now := formatTime(at)
	res, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET state = ?, worker_id = ?, started_at = ?, error = '', updated_at = ?
		WHERE id = ? AND state = ?`, protocol.PipelineRunning, workerID, now, now, id, protocol.PipelineQueued)
	return affected(res, err)
}

// RequeuePipelineRun returns a running run to queued.
func (s *SQLiteStore) RequeuePipelineRun(ctx context.Context, id string, requires store.IssueHints, note string, refused int) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET state = ?, worker_id = '', started_at = NULL, error = ?,
		requires_json = ?, refusals = refusals + ?, updated_at = ? WHERE id = ? AND state = ?`,
		protocol.PipelineQueued, note, requiresJSON(requires), max(refused, 0), formatTime(time.Now()), id, protocol.PipelineRunning)
	ok, err := affected(res, err)
	if err != nil || !ok {
		return ok, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pipeline_steps WHERE run_id = ?`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SetPipelineRunRequires replaces a run's requires.
func (s *SQLiteStore) SetPipelineRunRequires(ctx context.Context, id string, requires store.IssueHints) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET requires_json = ?, updated_at = ? WHERE id = ?`,
		requiresJSON(requires), formatTime(time.Now()), id)
	return err
}

// SetPipelineRunSHA records the commit a run resolved its ref to.
func (s *SQLiteStore) SetPipelineRunSHA(ctx context.Context, id, sha string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET sha = ?, updated_at = ? WHERE id = ? AND sha = ''`,
		sha, formatTime(time.Now()), id)
	return err
}

// FinishPipelineRun ends a queued or running run and records its artifacts.
func (s *SQLiteStore) FinishPipelineRun(ctx context.Context, end store.PipelineRunEnd) (bool, error) {
	if !protocol.PipelineFinal(end.State) {
		return false, errors.New("not a final pipeline run state: " + end.State)
	}
	if len(end.Artifacts) > 0 && end.State != protocol.PipelinePassed {
		return false, errors.New("only a passed run has artifacts")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := formatTime(end.At)
	res, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET state = ?, sha = CASE WHEN ? != '' THEN ? ELSE sha END,
		error = ?, digest_json = ?, finished_at = ?, updated_at = ? WHERE id = ? AND state IN (?, ?)`,
		end.State, end.SHA, end.SHA, end.Error, end.DigestJSON, now, now, end.ID, protocol.PipelineQueued, protocol.PipelineRunning)
	if ok, err := affected(res, err); err != nil || !ok {
		return ok, err
	}
	if len(end.Artifacts) > 0 {
		var projectID, repoID, sha string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, repo_id, sha FROM pipeline_runs WHERE id = ?`, end.ID).Scan(&projectID, &repoID, &sha); err != nil {
			return false, err
		}
		for _, a := range end.Artifacts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifacts (`+artifactCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				ids.UUID(), end.ID, projectID, repoID, sha, a.Step, a.Name, a.Path, a.Digest, a.Size, now); err != nil {
				return false, err
			}
		}
	}
	return true, tx.Commit()
}

const artifactCols = `id, run_id, project_id, repo_id, sha, step, name, path, digest, size, created_at`

func scanArtifact(sc interface{ Scan(...any) error }) (store.Artifact, error) {
	var (
		a       store.Artifact
		created string
	)
	if err := sc.Scan(&a.ID, &a.RunID, &a.ProjectID, &a.RepoID, &a.SHA, &a.Step, &a.Name, &a.Path, &a.Digest, &a.Size, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Artifact{}, store.ErrNotFound
		}
		return store.Artifact{}, err
	}
	a.CreatedAt = parseTime(created)
	return a, nil
}

// ListArtifacts returns artifacts, the newest run's first, then by name.
func (s *SQLiteStore) ListArtifacts(ctx context.Context, f store.ArtifactFilter) ([]store.Artifact, error) {
	var (
		where []string
		args  []any
	)
	for _, c := range []struct{ col, v string }{{"run_id", f.RunID}, {"repo_id", f.RepoID}, {"sha", f.SHA}, {"name", f.Name}, {"digest", f.Digest}} {
		if c.v != "" {
			where, args = append(where, c.col+" = ?"), append(args, c.v)
		}
	}
	q := `SELECT ` + artifactCols + ` FROM artifacts`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 || limit > 5000 {
		limit = 5000
	}
	q += ` ORDER BY created_at DESC, run_id DESC, name LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Artifact
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// FindArtifact returns the artifact called name of the newest run of repoID at sha.
func (s *SQLiteStore) FindArtifact(ctx context.Context, repoID, sha, name string) (store.Artifact, error) {
	if repoID == "" || sha == "" || name == "" {
		return store.Artifact{}, store.ErrNotFound
	}
	return scanArtifact(s.db.QueryRowContext(ctx, `SELECT `+artifactCols+` FROM artifacts
		WHERE repo_id = ? AND sha = ? AND name = ? ORDER BY created_at DESC, run_id DESC LIMIT 1`, repoID, sha, name))
}

// ArtifactDigests returns every digest an artifact names, once each.
func (s *SQLiteStore) ArtifactDigests(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT digest FROM artifacts`)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

const pipelineStepCols = `run_id, idx, name, run, release, state, exit_code, duration_ms, started_at, finished_at, output_tail`

func scanPipelineStep(sc interface{ Scan(...any) error }) (store.PipelineStep, error) {
	var (
		st                store.PipelineStep
		release           int
		started, finished sql.NullString
	)
	if err := sc.Scan(&st.RunID, &st.Index, &st.Name, &st.Run, &release, &st.State, &st.Exit, &st.DurationMS,
		&started, &finished, &st.OutputTail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.PipelineStep{}, store.ErrNotFound
		}
		return store.PipelineStep{}, err
	}
	st.Release = release != 0
	st.StartedAt = scanNullTime(started)
	st.FinishedAt = scanNullTime(finished)
	return st, nil
}

// UpsertPipelineStep inserts or replaces one step of a run.
func (s *SQLiteStore) UpsertPipelineStep(ctx context.Context, st store.PipelineStep) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pipeline_steps (`+pipelineStepCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id, idx) DO UPDATE SET name = excluded.name, run = excluded.run, release = excluded.release,
			state = excluded.state, exit_code = excluded.exit_code, duration_ms = excluded.duration_ms,
			started_at = excluded.started_at, finished_at = excluded.finished_at, output_tail = excluded.output_tail`,
		st.RunID, st.Index, st.Name, st.Run, boolToInt(st.Release), st.State, st.Exit, st.DurationMS,
		nullTime(st.StartedAt), nullTime(st.FinishedAt), st.OutputTail)
	return err
}

// GetPipelineStep returns one step with its output tail.
func (s *SQLiteStore) GetPipelineStep(ctx context.Context, runID string, index int) (store.PipelineStep, error) {
	return scanPipelineStep(s.db.QueryRowContext(ctx, `SELECT `+pipelineStepCols+` FROM pipeline_steps WHERE run_id = ? AND idx = ?`, runID, index))
}

// affected reports whether an UPDATE changed a row.
func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
