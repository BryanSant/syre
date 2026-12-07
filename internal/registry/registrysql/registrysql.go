// Package registrysql is the registry's store in the hub's SQLite database
// (internal/registry). Its tables are in their own schema file (schema.sql), registered
// with the base schema; it shares the hub's connection.
package registrysql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/registry"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "registry.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "registry", Label: "Registry", RowBytes: 300,
		Tables: []string{"registry_repos", "registry_blobs", "registry_manifests", "registry_manifest_refs", "registry_tags", "registry_uploads",
			"registry_credentials", "registry_push_targets", "registry_pushes"},
	}}})
}

// Store implements registry.Store.
type Store struct{ db *sql.DB }

var _ registry.Store = (*Store)(nil)

// New returns the store in db.
func New(db *sql.DB) *Store { return &Store{db: db} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) //nolint:errcheck // the columns are only ever written by formatTime
	return t
}

func notFound(what string) error { return fmt.Errorf("%w: %s", registry.ErrNotFound, what) }

// --- repositories -----------------------------------------------------------------

const repoCols = `id, project_id, path, created_at, updated_at`

func scanRepo(row interface{ Scan(...any) error }) (registry.Repository, error) {
	var r registry.Repository
	var created, updated string
	if err := row.Scan(&r.ID, &r.ProjectID, &r.Path, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return registry.Repository{}, notFound("repository")
		}
		return registry.Repository{}, err
	}
	r.CreatedAt, r.UpdatedAt = parseTime(created), parseTime(updated)
	return r, nil
}

func (s *Store) EnsureRepo(ctx context.Context, projectID, path string, at time.Time) (registry.Repository, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return registry.Repository{}, err
	}
	now := formatTime(at)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO registry_repos (`+repoCols+`) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (project_id, path) DO NOTHING`, id.String(), projectID, path, now, now); err != nil {
		return registry.Repository{}, err
	}
	return s.GetRepo(ctx, projectID, path)
}

func (s *Store) GetRepo(ctx context.Context, projectID, path string) (registry.Repository, error) {
	return scanRepo(s.db.QueryRowContext(ctx, `SELECT `+repoCols+` FROM registry_repos WHERE project_id = ? AND path = ?`, projectID, path))
}

func (s *Store) GetRepoByID(ctx context.Context, id string) (registry.Repository, error) {
	return scanRepo(s.db.QueryRowContext(ctx, `SELECT `+repoCols+` FROM registry_repos WHERE id = ?`, id))
}

func (s *Store) ListRepos(ctx context.Context, projectID string) ([]registry.Repository, error) {
	q, args := `SELECT `+repoCols+` FROM registry_repos ORDER BY project_id, path`, []any{}
	if projectID != "" {
		q, args = `SELECT `+repoCols+` FROM registry_repos WHERE project_id = ? ORDER BY path`, []any{projectID}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.Repository
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteProject(ctx context.Context, projectID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_repos WHERE project_id = ?`, projectID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// touchRepo marks a repository changed (an upload, a manifest, a tag).
func touchRepo(ctx context.Context, ex interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, repoID string, at time.Time) error {
	_, err := ex.ExecContext(ctx, `UPDATE registry_repos SET updated_at = ? WHERE id = ?`, formatTime(at), repoID)
	return err
}

// --- blobs ------------------------------------------------------------------------

func (s *Store) LinkBlob(ctx context.Context, repoID string, d blob.Digest, size int64, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO registry_blobs (repo_id, digest, size, linked_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (repo_id, digest) DO UPDATE SET linked_at = excluded.linked_at, size = excluded.size`,
		repoID, string(d), size, formatTime(at)); err != nil {
		return err
	}
	if err := touchRepo(ctx, tx, repoID, at); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetLink(ctx context.Context, repoID string, d blob.Digest) (registry.Link, error) {
	var l registry.Link
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT digest, size, linked_at FROM registry_blobs WHERE repo_id = ? AND digest = ?`, repoID, string(d)).
		Scan(&l.Digest, &l.Size, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.Link{}, notFound("blob " + string(d))
	}
	l.LinkedAt = parseTime(at)
	return l, err
}

func (s *Store) UnlinkBlob(ctx context.Context, repoID string, d blob.Digest) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_blobs WHERE repo_id = ? AND digest = ?`, repoID, string(d))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { //nolint:errcheck // SQLite always reports it
		return notFound("blob " + string(d))
	}
	return nil
}

// --- manifests --------------------------------------------------------------------

const manifestCols = `digest, media_type, size, artifact_type, subject, annotations_json, created_at`

func scanManifest(repoID string, row interface{ Scan(...any) error }) (registry.Manifest, error) {
	m := registry.Manifest{RepoID: repoID}
	var ann, created string
	if err := row.Scan(&m.Digest, &m.MediaType, &m.Size, &m.ArtifactType, &m.Subject, &ann, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return registry.Manifest{}, notFound("manifest")
		}
		return registry.Manifest{}, err
	}
	if ann != "" && ann != "{}" {
		if err := json.Unmarshal([]byte(ann), &m.Annotations); err != nil {
			return registry.Manifest{}, fmt.Errorf("annotations of %s: %w", m.Digest, err)
		}
	}
	m.CreatedAt = parseTime(created)
	return m, nil
}

func (s *Store) PutManifest(ctx context.Context, m registry.Manifest, tag string, at time.Time) error {
	ann := "{}"
	if len(m.Annotations) > 0 {
		b, err := json.Marshal(m.Annotations)
		if err != nil {
			return err
		}
		ann = string(b)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `INSERT INTO registry_manifests (repo_id, `+manifestCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo_id, digest) DO NOTHING`,
		m.RepoID, string(m.Digest), m.MediaType, m.Size, m.ArtifactType, string(m.Subject), ann, formatTime(m.CreatedAt))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 { //nolint:errcheck // SQLite always reports it
		for _, r := range m.Refs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO registry_manifest_refs (repo_id, manifest, digest, size, kind) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT DO NOTHING`, m.RepoID, string(m.Digest), string(r.Digest), r.Size, string(r.Kind)); err != nil {
				return err
			}
		}
	}
	if tag != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO registry_tags (repo_id, tag, digest, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (repo_id, tag) DO UPDATE SET digest = excluded.digest, updated_at = excluded.updated_at`,
			m.RepoID, tag, string(m.Digest), formatTime(at)); err != nil {
			return err
		}
	}
	if err := touchRepo(ctx, tx, m.RepoID, at); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetManifest(ctx context.Context, repoID string, d blob.Digest) (registry.Manifest, error) {
	return scanManifest(repoID, s.db.QueryRowContext(ctx, `SELECT `+manifestCols+` FROM registry_manifests WHERE repo_id = ? AND digest = ?`,
		repoID, string(d)))
}

func (s *Store) DeleteManifest(ctx context.Context, repoID string, d blob.Digest) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_manifests WHERE repo_id = ? AND digest = ?`, repoID, string(d))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { //nolint:errcheck // SQLite always reports it
		return notFound("manifest " + string(d))
	}
	return nil
}

func (s *Store) Referrers(ctx context.Context, repoID string, subject blob.Digest) ([]registry.Manifest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+manifestCols+` FROM registry_manifests WHERE repo_id = ? AND subject = ?
		ORDER BY created_at, digest`, repoID, string(subject))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.Manifest
	for rows.Next() {
		m, err := scanManifest(repoID, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) ManifestRefs(ctx context.Context, repoID string, d blob.Digest) ([]registry.Ref, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT digest, size, kind FROM registry_manifest_refs WHERE repo_id = ? AND manifest = ?`, repoID, string(d))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.Ref
	for rows.Next() {
		var r registry.Ref
		var kind string
		if err := rows.Scan(&r.Digest, &r.Size, &kind); err != nil {
			return nil, err
		}
		r.Kind = registry.RefKind(kind)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- tags -------------------------------------------------------------------------

func (s *Store) GetTag(ctx context.Context, repoID, name string) (registry.Tag, error) {
	t := registry.Tag{Name: name}
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT digest, updated_at FROM registry_tags WHERE repo_id = ? AND tag = ?`, repoID, name).Scan(&t.Digest, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.Tag{}, notFound("tag " + name)
	}
	t.UpdatedAt = parseTime(at)
	return t, err
}

func (s *Store) ListTags(ctx context.Context, repoID, last string, n int) ([]registry.Tag, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tag, digest, updated_at FROM registry_tags WHERE repo_id = ? AND tag > ? ORDER BY tag LIMIT ?`,
		repoID, last, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.Tag
	for rows.Next() {
		var t registry.Tag
		var at string
		if err := rows.Scan(&t.Name, &t.Digest, &at); err != nil {
			return nil, err
		}
		t.UpdatedAt = parseTime(at)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) DeleteTag(ctx context.Context, repoID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_tags WHERE repo_id = ? AND tag = ?`, repoID, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { //nolint:errcheck // SQLite always reports it
		return notFound("tag " + name)
	}
	return nil
}

// --- uploads ----------------------------------------------------------------------

func (s *Store) CreateUpload(ctx context.Context, u registry.Upload) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO registry_uploads (id, repo_id, started_at, updated_at) VALUES (?, ?, ?, ?)`,
		u.ID, u.RepoID, formatTime(u.StartedAt), formatTime(u.UpdatedAt)); err != nil {
		return err
	}
	if err := touchRepo(ctx, tx, u.RepoID, u.StartedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func scanUpload(row interface{ Scan(...any) error }) (registry.Upload, error) {
	var u registry.Upload
	var started, updated string
	if err := row.Scan(&u.ID, &u.RepoID, &started, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return registry.Upload{}, notFound("upload")
		}
		return registry.Upload{}, err
	}
	u.StartedAt, u.UpdatedAt = parseTime(started), parseTime(updated)
	return u, nil
}

func (s *Store) GetUpload(ctx context.Context, id string) (registry.Upload, error) {
	return scanUpload(s.db.QueryRowContext(ctx, `SELECT id, repo_id, started_at, updated_at FROM registry_uploads WHERE id = ?`, id))
}

func (s *Store) TouchUpload(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE registry_uploads SET updated_at = ? WHERE id = ?`, formatTime(at), id)
	return err
}

func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM registry_uploads WHERE id = ?`, id)
	return err
}

func (s *Store) ExpiredUploads(ctx context.Context, before time.Time) ([]registry.Upload, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, repo_id, started_at, updated_at FROM registry_uploads WHERE updated_at < ?`, formatTime(before))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- retention --------------------------------------------------------------------

func (s *Store) Nodes(ctx context.Context, repoID string) ([]registry.Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.digest, m.subject, m.created_at,
			EXISTS (SELECT 1 FROM registry_tags t WHERE t.repo_id = m.repo_id AND t.digest = m.digest)
		FROM registry_manifests m WHERE m.repo_id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	var out []registry.Node
	index := map[blob.Digest]int{}
	for rows.Next() {
		var n registry.Node
		var created string
		if err := rows.Scan(&n.Digest, &n.Subject, &created, &n.Tagged); err != nil {
			_ = rows.Close() // the scan's error is the one to report
			return nil, err
		}
		n.CreatedAt = parseTime(created)
		index[n.Digest] = len(out)
		out = append(out, n)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	refs, err := s.db.QueryContext(ctx, `SELECT manifest, digest FROM registry_manifest_refs WHERE repo_id = ? AND kind = 'manifest'`, repoID)
	if err != nil {
		return nil, err
	}
	defer refs.Close()
	for refs.Next() {
		var m, c blob.Digest
		if err := refs.Scan(&m, &c); err != nil {
			return nil, err
		}
		if i, ok := index[m]; ok {
			out[i].Children = append(out[i].Children, c)
		}
	}
	return out, refs.Err()
}

func (s *Store) DeleteManifests(ctx context.Context, repoID string, ds []blob.Digest) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	var n int64
	for _, d := range ds {
		res, err := tx.ExecContext(ctx, `DELETE FROM registry_manifests WHERE repo_id = ? AND digest = ?`, repoID, string(d))
		if err != nil {
			return 0, err
		}
		k, _ := res.RowsAffected() //nolint:errcheck // SQLite always reports it
		n += k
	}
	return n, tx.Commit()
}

func (s *Store) PruneLinks(ctx context.Context, repoID string, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_blobs WHERE repo_id = ? AND linked_at < ?
		AND digest NOT IN (SELECT digest FROM registry_manifest_refs WHERE repo_id = ? AND kind = 'blob')`, repoID, formatTime(before), repoID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) DeleteEmptyRepos(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_repos WHERE updated_at < ?
		AND NOT EXISTS (SELECT 1 FROM registry_manifests m WHERE m.repo_id = registry_repos.id)
		AND NOT EXISTS (SELECT 1 FROM registry_blobs b WHERE b.repo_id = registry_repos.id)
		AND NOT EXISTS (SELECT 1 FROM registry_uploads u WHERE u.repo_id = registry_repos.id)`, formatTime(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// named is every digest the registry names with its size, one row per mention.
const named = `SELECT digest, size FROM registry_manifests
	UNION ALL SELECT digest, size FROM registry_manifest_refs
	UNION ALL SELECT digest, size FROM registry_blobs`

func (s *Store) Digests(ctx context.Context) ([]blob.Digest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT digest FROM (`+named+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blob.Digest
	for rows.Next() {
		var d blob.Digest
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Counts(ctx context.Context) (registry.Counts, error) {
	var c registry.Counts
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM registry_repos),
		(SELECT COUNT(*) FROM registry_tags),
		(SELECT COUNT(*) FROM registry_manifests),
		(SELECT COUNT(*) FROM (SELECT digest FROM (`+named+`) GROUP BY digest)),
		(SELECT COALESCE(SUM(size), 0) FROM (SELECT MAX(size) AS size FROM (`+named+`) GROUP BY digest))`).
		Scan(&c.Repositories, &c.Tags, &c.Manifests, &c.Blobs, &c.Bytes)
	return c, err
}
