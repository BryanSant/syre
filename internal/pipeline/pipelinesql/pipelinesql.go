// Package pipelinesql is the pipeline domain's store in the hub's SQLite database
// (internal/pipeline). Its tables are in its own schema file (schema.sql), registered
// with the base schema so every hub database has them; it shares the hub's connection
// and appends the domain's events to the event outbox in the transaction that makes
// them true.
package pipelinesql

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
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

// StorageKind is the Settings → Storage line the domain's tables make up.
const StorageKind = "pipeline_runs"

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "pipeline.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: StorageKind, Label: "Pipeline runs", RowBytes: 600,
		Tables: []string{"pipeline_runs", "pipeline_steps", "artifacts", "pipeline_images"},
	}}})
}

// Store implements pipeline.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ pipeline.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s)
	return t
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func scanNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

// notFound turns sql.ErrNoRows into pipeline.ErrNotFound.
func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", pipeline.ErrNotFound, what)
	}
	return err
}

// affected reports whether an UPDATE changed a row.
func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

const runCols = `id, sid, project_id, repo_id, ref, sha, triggered_by, trigger_key, task_id, worker_id, state, error,
	requires_json, refusals, digest_json, created_at, started_at, finished_at, updated_at`

func scanRun(sc interface{ Scan(...any) error }) (pipeline.Run, error) {
	var (
		r                 pipeline.Run
		requires          string
		created, updated  string
		started, finished sql.NullString
	)
	if err := sc.Scan(&r.ID, &r.SID, &r.ProjectID, &r.RepoID, &r.Ref, &r.SHA, &r.Trigger, &r.Key, &r.TaskID, &r.WorkerID,
		&r.State, &r.Error, &requires, &r.Refusals, &r.DigestJSON, &created, &started, &finished, &updated); err != nil {
		return pipeline.Run{}, notFound(err, "pipeline run")
	}
	if requires != "" && requires != "{}" {
		// Read as "no requirements", the run could be placed on a machine it cannot use.
		if err := json.Unmarshal([]byte(requires), &r.Requires); err != nil {
			return pipeline.Run{}, fmt.Errorf("pipeline run %s: read its requirements: %w", r.ID, err)
		}
	}
	r.CreatedAt = parseTime(created)
	r.UpdatedAt = parseTime(updated)
	r.StartedAt = scanNullTime(started)
	r.FinishedAt = scanNullTime(finished)
	return r, nil
}

func requiresJSON(h fleet.Requires) string {
	b, err := json.Marshal(h)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// newSID mints a run's short id, checked against the table.
func (s *Store) newSID(ctx context.Context) (string, error) {
	return ids.New(ids.PipelineRun, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM pipeline_runs WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
}

// CreateRun inserts a run, or returns the run that has its Key already.
func (s *Store) CreateRun(ctx context.Context, r pipeline.Run) (pipeline.Run, error) {
	if r.ProjectID == "" || r.RepoID == "" {
		return r, errors.New("a pipeline run names its project and repo")
	}
	if r.Key != "" {
		prev, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM pipeline_runs WHERE trigger_key = ?`, r.Key))
		if err == nil {
			return prev, nil
		}
		if !errors.Is(err, pipeline.ErrNotFound) {
			return r, err
		}
	}
	if r.ID == "" {
		r.ID = ids.UUID()
	}
	if r.SID == "" {
		sid, err := s.newSID(ctx)
		if err != nil {
			return r, err
		}
		r.SID = sid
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
		r.Trigger = pipeline.TriggerManual
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pipeline_runs (`+runCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.SID, r.ProjectID, r.RepoID, r.Ref, r.SHA, r.Trigger, r.Key, r.TaskID, r.WorkerID, r.State, r.Error,
		requiresJSON(r.Requires), r.Refusals, r.DigestJSON, formatTime(r.CreatedAt), nullTime(r.StartedAt), nullTime(r.FinishedAt),
		formatTime(r.UpdatedAt))
	if err != nil {
		return r, err
	}
	return r, nil
}

// GetRun returns a run with its steps.
func (s *Store) GetRun(ctx context.Context, id string) (pipeline.Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM pipeline_runs WHERE id = ?`, id))
	if err != nil {
		return r, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+stepCols+` FROM pipeline_steps WHERE run_id = ? ORDER BY idx`, id)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return r, err
		}
		r.Steps = append(r.Steps, st)
	}
	return r, rows.Err()
}

// ResolveRun returns the id of the run ref names (its id or sid).
func (s *Store) ResolveRun(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no pipeline run named", pipeline.ErrNotFound)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if k, _, ok := ids.Parse(ref); ok {
		if k != ids.PipelineRun {
			return "", fmt.Errorf("%w: pipeline run %s", pipeline.ErrNotFound, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM pipeline_runs WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, "pipeline run "+ref)
}

// ListRuns returns runs without their steps, newest first (oldest first with
// f.OldestFirst).
func (s *Store) ListRuns(ctx context.Context, f pipeline.RunFilter) ([]pipeline.Run, error) {
	var (
		where []string
		args  []any
	)
	for _, c := range []struct{ col, v string }{{"project_id", f.ProjectID}, {"repo_id", f.RepoID}, {"worker_id", f.WorkerID}, {"ref", f.Ref}} {
		if c.v != "" {
			where, args = append(where, c.col+" = ?"), append(args, c.v)
		}
	}
	if len(f.States) > 0 {
		where = append(where, "state IN ("+strings.TrimSuffix(strings.Repeat("?, ", len(f.States)), ", ")+")")
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q := `SELECT ` + runCols + ` FROM pipeline_runs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	if f.OldestFirst {
		q += ` ORDER BY created_at, id`
	} else {
		q += ` ORDER BY created_at DESC, id DESC`
	}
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
	var out []pipeline.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimRun moves a queued run to running on workerID.
func (s *Store) ClaimRun(ctx context.Context, id, workerID string, at time.Time) (bool, error) {
	now := formatTime(at)
	res, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET state = ?, worker_id = ?, started_at = ?, error = '', updated_at = ?
		WHERE id = ? AND state = ?`, protocol.PipelineRunning, workerID, now, now, id, protocol.PipelineQueued)
	return affected(res, err)
}

// RequeueRun returns a running run to queued.
func (s *Store) RequeueRun(ctx context.Context, id string, requires fleet.Requires, note string, refused int) (bool, error) {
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

// SetRunRequires replaces a run's requires.
func (s *Store) SetRunRequires(ctx context.Context, id string, requires fleet.Requires) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET requires_json = ?, updated_at = ? WHERE id = ?`,
		requiresJSON(requires), formatTime(time.Now()), id)
	return err
}

// SetRunSHA records the commit a run resolved its ref to.
func (s *Store) SetRunSHA(ctx context.Context, id, sha string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET sha = ?, updated_at = ? WHERE id = ? AND sha = ''`,
		sha, formatTime(time.Now()), id)
	return err
}

// FinishRun ends a queued or running run and records its artifacts and evs.
func (s *Store) FinishRun(ctx context.Context, end pipeline.RunEnd, evs ...events.Event) (bool, error) {
	if !protocol.PipelineFinal(end.State) {
		return false, errors.New("not a final pipeline run state: " + end.State)
	}
	if (len(end.Artifacts) > 0 || len(end.Images) > 0) && end.State != protocol.PipelinePassed {
		return false, errors.New("only a passed run has artifacts and images")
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
	if len(end.Artifacts) > 0 || len(end.Images) > 0 {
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
		for _, im := range end.Images {
			blobs, err := json.Marshal(nonNil(im.Blobs))
			if err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO pipeline_images (`+imageCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				ids.UUID(), end.ID, projectID, repoID, sha, im.Name, im.Digest, im.MediaType, im.ManifestSize, im.Size, im.Platform, im.Reference,
				string(blobs), now); err != nil {
				return false, err
			}
		}
	}
	if len(evs) > 0 {
		if s.outbox == nil {
			return false, errors.New("the pipeline store has no event outbox")
		}
		if err := s.outbox.AppendTx(ctx, tx, evs...); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// DeleteRuns deletes the runs of a repo or a project, with their steps and artifacts.
func (s *Store) DeleteRuns(ctx context.Context, projectID, repoID string) (int64, error) {
	col, v := "repo_id", repoID
	if projectID != "" {
		col, v = "project_id", projectID
	}
	if v == "" {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM pipeline_runs WHERE `+col+` = ?`, v)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const artifactCols = `id, run_id, project_id, repo_id, sha, step, name, path, digest, size, created_at`

func scanArtifact(sc interface{ Scan(...any) error }) (pipeline.Artifact, error) {
	var (
		a       pipeline.Artifact
		created string
	)
	if err := sc.Scan(&a.ID, &a.RunID, &a.ProjectID, &a.RepoID, &a.SHA, &a.Step, &a.Name, &a.Path, &a.Digest, &a.Size, &created); err != nil {
		return pipeline.Artifact{}, notFound(err, "artifact")
	}
	a.CreatedAt = parseTime(created)
	return a, nil
}

// ListArtifacts returns artifacts, the newest run's first, then by name.
func (s *Store) ListArtifacts(ctx context.Context, f pipeline.ArtifactFilter) ([]pipeline.Artifact, error) {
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
	var out []pipeline.Artifact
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
func (s *Store) FindArtifact(ctx context.Context, repoID, sha, name string) (pipeline.Artifact, error) {
	if repoID == "" || sha == "" || name == "" {
		return pipeline.Artifact{}, fmt.Errorf("%w: artifact", pipeline.ErrNotFound)
	}
	return scanArtifact(s.db.QueryRowContext(ctx, `SELECT `+artifactCols+` FROM artifacts
		WHERE repo_id = ? AND sha = ? AND name = ? ORDER BY created_at DESC, run_id DESC LIMIT 1`, repoID, sha, name))
}

// Digests returns every digest an artifact or an image names, once each.
func (s *Store) Digests(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT digest FROM artifacts
		UNION SELECT digest FROM pipeline_images
		UNION SELECT j.value FROM pipeline_images, json_each(pipeline_images.blobs_json) j`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

const imageCols = `id, run_id, project_id, repo_id, sha, name, digest, media_type, manifest_size, size, platform, reference, blobs_json, created_at`

func scanImage(sc interface{ Scan(...any) error }) (pipeline.Image, error) {
	var (
		im             pipeline.Image
		blobs, created string
	)
	if err := sc.Scan(&im.ID, &im.RunID, &im.ProjectID, &im.RepoID, &im.SHA, &im.Name, &im.Digest, &im.MediaType, &im.ManifestSize, &im.Size,
		&im.Platform, &im.Reference, &blobs, &created); err != nil {
		return pipeline.Image{}, notFound(err, "image")
	}
	if err := json.Unmarshal([]byte(blobs), &im.Blobs); err != nil {
		return pipeline.Image{}, fmt.Errorf("image %s: blobs: %w", im.Name, err)
	}
	im.CreatedAt = parseTime(created)
	return im, nil
}

func scanImages(rows *sql.Rows, err error) ([]pipeline.Image, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pipeline.Image
	for rows.Next() {
		im, err := scanImage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// ListImages returns images, the newest run's first, then by name.
func (s *Store) ListImages(ctx context.Context, f pipeline.ImageFilter) ([]pipeline.Image, error) {
	var (
		where []string
		args  []any
	)
	for _, c := range []struct{ col, v string }{{"run_id", f.RunID}, {"repo_id", f.RepoID}, {"sha", f.SHA}, {"name", f.Name}} {
		if c.v != "" {
			where, args = append(where, c.col+" = ?"), append(args, c.v)
		}
	}
	q := `SELECT ` + imageCols + ` FROM pipeline_images`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 || limit > 5000 {
		limit = 5000
	}
	q += ` ORDER BY created_at DESC, run_id DESC, name LIMIT ?`
	args = append(args, limit)
	return scanImages(s.db.QueryContext(ctx, q, args...))
}

// FindImage returns the image called name of the newest run of repoID at sha.
func (s *Store) FindImage(ctx context.Context, repoID, sha, name string) (pipeline.Image, error) {
	if repoID == "" || sha == "" || name == "" {
		return pipeline.Image{}, fmt.Errorf("%w: image", pipeline.ErrNotFound)
	}
	return scanImage(s.db.QueryRowContext(ctx, `SELECT `+imageCols+` FROM pipeline_images
		WHERE repo_id = ? AND sha = ? AND name = ? ORDER BY created_at DESC, run_id DESC LIMIT 1`, repoID, sha, name))
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

const stepCols = `run_id, idx, name, run, release, state, exit_code, duration_ms, started_at, finished_at, output_tail`

func scanStep(sc interface{ Scan(...any) error }) (pipeline.Step, error) {
	var (
		st                pipeline.Step
		release           int
		started, finished sql.NullString
	)
	if err := sc.Scan(&st.RunID, &st.Index, &st.Name, &st.Run, &release, &st.State, &st.Exit, &st.DurationMS,
		&started, &finished, &st.OutputTail); err != nil {
		return pipeline.Step{}, notFound(err, "pipeline step")
	}
	st.Release = release != 0
	st.StartedAt = scanNullTime(started)
	st.FinishedAt = scanNullTime(finished)
	return st, nil
}

// UpsertStep inserts or replaces one step of a run.
func (s *Store) UpsertStep(ctx context.Context, st pipeline.Step) error {
	release := 0
	if st.Release {
		release = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO pipeline_steps (`+stepCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id, idx) DO UPDATE SET name = excluded.name, run = excluded.run, release = excluded.release,
			state = excluded.state, exit_code = excluded.exit_code, duration_ms = excluded.duration_ms,
			started_at = excluded.started_at, finished_at = excluded.finished_at, output_tail = excluded.output_tail`,
		st.RunID, st.Index, st.Name, st.Run, release, st.State, st.Exit, st.DurationMS,
		nullTime(st.StartedAt), nullTime(st.FinishedAt), st.OutputTail)
	return err
}

// GetStep returns one step with its output tail.
func (s *Store) GetStep(ctx context.Context, runID string, index int) (pipeline.Step, error) {
	return scanStep(s.db.QueryRowContext(ctx, `SELECT `+stepCols+` FROM pipeline_steps WHERE run_id = ? AND idx = ?`, runID, index))
}

// keptPassedRuns selects the ids of each repo's last n passed runs (n is the query's
// first argument).
const keptPassedRuns = `SELECT id FROM (
	SELECT id, ROW_NUMBER() OVER (PARTITION BY repo_id ORDER BY created_at DESC, id DESC) AS rn
	FROM pipeline_runs WHERE state = '` + protocol.PipelinePassed + `') WHERE rn <= ?`

// finalStates is the SQL list of the states a run ends in.
var finalStates = `('` + strings.Join([]string{protocol.PipelinePassed, protocol.PipelineFailed, protocol.PipelineCanceled,
	protocol.PipelineError, protocol.PipelineSkipped}, `', '`) + `')`

// Compact drops the artifacts of runs that are not among their repo's last
// r.KeepPassed passed runs (unless keep names the digest), then ended runs that
// finished before now - r.EndedFor, are not among those passed runs and hold no
// artifact, with their steps. Each batch is one short transaction of at most limit
// rows.
func (s *Store) Compact(ctx context.Context, now time.Time, r pipeline.Retention, keep []string, limit int) (pipeline.Compacted, error) {
	var res pipeline.Compacted
	if limit <= 0 {
		limit = 500
	}
	keepRuns := max(r.KeepPassed, 0)
	if keep == nil {
		keep = []string{}
	}
	keepJSON, err := json.Marshal(keep)
	if err != nil {
		return res, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()
	del, err := tx.ExecContext(ctx, `
		DELETE FROM artifacts WHERE id IN (
			SELECT a.id FROM artifacts a
			WHERE a.run_id NOT IN (`+keptPassedRuns+`)
			  AND a.digest NOT IN (SELECT value FROM json_each(?))
			LIMIT ?)
	`, keepRuns, string(keepJSON), limit)
	if err != nil {
		return res, err
	}
	n, _ := del.RowsAffected()
	res.Rows += n
	// Images go like artifacts (none whose digest another domain needs); the service then
	// drops their tags in the registry, so the list of what went is returned.
	if budget := int64(limit) - n; budget > 0 {
		gone, err := scanImages(tx.QueryContext(ctx, `
			SELECT `+imageCols+` FROM pipeline_images
			WHERE run_id NOT IN (`+keptPassedRuns+`)
			  AND digest NOT IN (SELECT value FROM json_each(?))
			LIMIT ?`, keepRuns, string(keepJSON), budget))
		if err != nil {
			return res, err
		}
		for _, im := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pipeline_images WHERE id = ?`, im.ID); err != nil {
				return res, err
			}
		}
		n += int64(len(gone))
		res.Rows += int64(len(gone))
		res.Images = gone
	}
	if budget := int64(limit) - n; budget > 0 {
		del, err := tx.ExecContext(ctx, `
			DELETE FROM pipeline_runs WHERE id IN (
				SELECT pr.id FROM pipeline_runs pr
				WHERE pr.state IN `+finalStates+` AND pr.finished_at IS NOT NULL AND pr.finished_at < ?
				  AND pr.id NOT IN (`+keptPassedRuns+`)
				  AND NOT EXISTS (SELECT 1 FROM artifacts a WHERE a.run_id = pr.id)
				  AND NOT EXISTS (SELECT 1 FROM pipeline_images i WHERE i.run_id = pr.id)
				ORDER BY pr.finished_at LIMIT ?)
		`, formatTime(now.Add(-r.EndedFor)), keepRuns, budget)
		if err != nil {
			return res, err
		}
		m, _ := del.RowsAffected()
		res.Rows += m
		res.Items += int(m)
		res.Done = m < budget
	}
	return res, tx.Commit()
}
