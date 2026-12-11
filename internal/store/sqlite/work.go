package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// isExternalIDConflict reports a violation of idx_issues_project_external_id (an issue's
// external_id is unique per project, case-insensitively).
func isExternalIDConflict(err error) bool {
	return IsUnique(err) && strings.Contains(err.Error(), "idx_issues_project_external_id")
}

// EnsureDefaultProject guarantees that the built-in Ad-hoc (default) project always exists.
func (s *SQLiteStore) EnsureDefaultProject(ctx context.Context) error {
	now := FormatTime(time.Now().UTC())
	_, err := s.exec(ctx, `
		INSERT OR IGNORE INTO projects (id, sid, name, is_default, created_at)
		VALUES (?, ?, 'Ad-hoc', 1, ?)
	`, store.DefaultProjectID, ids.DefaultProjectSID, now)
	return err
}

// --- Projects ---

func marshalAutonomy(a store.AutonomyPolicy) (string, error) {
	b, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalAutonomy(raw string) store.AutonomyPolicy {
	var a store.AutonomyPolicy
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &a)
	}
	return a
}

func marshalRoutingPolicy(p *store.RoutingPolicy) (string, error) {
	p = store.NormalizeRoutingPolicy(p)
	if p == nil {
		return "", nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalRoutingPolicy(raw string) *store.RoutingPolicy {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var p store.RoutingPolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	return store.NormalizeRoutingPolicy(&p)
}

func marshalRecoveryPolicy(p *store.RecoveryPolicy) (string, error) {
	norm := store.NormalizeRecoveryPolicy(p)
	if norm == nil {
		return "", nil
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalRecoveryPolicy(raw string) *store.RecoveryPolicy {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var p store.RecoveryPolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	return store.NormalizeRecoveryPolicy(&p)
}

const projectColumns = `id, sid, name, is_default, headline, headline_at, autonomy_json, autopilot, autopilot_paused, delivery_mode, merge_style, max_concurrent, container_image, containerfile, branch_template, dispatch_unit, epic_affinity, routing_policy_json, recovery_policy_json, created_at`

func nullableBoolToSQL(b *bool) any {
	if b == nil {
		return nil
	}
	return BoolInt(*b)
}

func scanProject(scanner interface{ Scan(...any) error }) (store.Project, error) {
	var (
		p                  store.Project
		isDef              int
		headlineAt         sql.NullString
		autonomyJSON       string
		autopilot          int
		autopilotPaused    int
		epicAffinity       sql.NullInt64
		routingPolicyJSON  string
		recoveryPolicyJSON string
		createdAt          string
	)
	if err := scanner.Scan(
		&p.ID, &p.SID, &p.Name, &isDef, &p.Headline, &headlineAt,
		&autonomyJSON, &autopilot, &autopilotPaused, &p.DeliveryMode, &p.MergeStyle, &p.MaxConcurrent, &p.ContainerImage, &p.Containerfile, &p.BranchTemplate, &p.DispatchUnit, &epicAffinity, &routingPolicyJSON, &recoveryPolicyJSON, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Project{}, store.ErrNotFound
		}
		return store.Project{}, err
	}
	p.IsDefault = isDef != 0
	p.HeadlineAt = ParseNullTime(headlineAt)
	p.Autonomy = unmarshalAutonomy(autonomyJSON)
	p.Autopilot = autopilot != 0
	p.AutopilotPaused = autopilotPaused != 0
	if epicAffinity.Valid {
		v := epicAffinity.Int64 != 0
		p.EpicAffinity = &v
	}
	p.RoutingPolicy = unmarshalRoutingPolicy(routingPolicyJSON)
	p.RecoveryPolicy = unmarshalRecoveryPolicy(recoveryPolicyJSON)
	p.CreatedAt = ParseTime(createdAt)
	return p, nil
}

func (s *SQLiteStore) CreateProject(ctx context.Context, p store.Project) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return fmt.Errorf("%w: project name is required", store.ErrInvalidWork)
	}
	p.DispatchUnit = store.NormalizeDispatchUnit(p.DispatchUnit)
	if p.DispatchUnit != "" && !store.ValidDispatchUnit(p.DispatchUnit) {
		return fmt.Errorf("%w: invalid dispatch_unit %q", store.ErrInvalidWork, p.DispatchUnit)
	}
	if err := store.ValidateRoutingPolicy(p.RoutingPolicy); err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidWork, err)
	}
	if err := store.ValidateRecoveryPolicy(p.RecoveryPolicy); err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidWork, err)
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	if err := s.assignIDs(ctx, ids.Project, &p.ID, &p.SID); err != nil {
		return err
	}
	autonomyJSON, err := marshalAutonomy(p.Autonomy)
	if err != nil {
		return err
	}
	routingPolicyJSON, err := marshalRoutingPolicy(p.RoutingPolicy)
	if err != nil {
		return err
	}
	recoveryPolicyJSON, err := marshalRecoveryPolicy(p.RecoveryPolicy)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `
		INSERT INTO projects (id, sid, name, is_default, autonomy_json, autopilot, autopilot_paused, delivery_mode, merge_style, max_concurrent, container_image, containerfile, branch_template, dispatch_unit, epic_affinity, routing_policy_json, recovery_policy_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.SID, p.Name, BoolInt(p.IsDefault), autonomyJSON, BoolInt(p.Autopilot), BoolInt(p.AutopilotPaused), p.DeliveryMode, p.MergeStyle, p.MaxConcurrent, p.ContainerImage, p.Containerfile, p.BranchTemplate, p.DispatchUnit, nullableBoolToSQL(p.EpicAffinity), routingPolicyJSON, recoveryPolicyJSON, FormatTime(p.CreatedAt))
	if IsUnique(err) {
		return fmt.Errorf("%w: project %q already exists", store.ErrDuplicate, p.Name)
	}
	return err
}

func (s *SQLiteStore) GetProject(ctx context.Context, id string) (store.Project, error) {
	row := s.queryRow(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = ?`, id)
	return scanProject(row)
}

func (s *SQLiteStore) UpdateProject(ctx context.Context, p store.Project) error {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return fmt.Errorf("%w: project name is required", store.ErrInvalidWork)
	}
	p.DispatchUnit = store.NormalizeDispatchUnit(p.DispatchUnit)
	if p.DispatchUnit != "" && !store.ValidDispatchUnit(p.DispatchUnit) {
		return fmt.Errorf("%w: invalid dispatch_unit %q", store.ErrInvalidWork, p.DispatchUnit)
	}
	if err := store.ValidateRoutingPolicy(p.RoutingPolicy); err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidWork, err)
	}
	if err := store.ValidateRecoveryPolicy(p.RecoveryPolicy); err != nil {
		return fmt.Errorf("%w: %w", store.ErrInvalidWork, err)
	}
	autonomyJSON, err := marshalAutonomy(p.Autonomy)
	if err != nil {
		return err
	}
	routingPolicyJSON, err := marshalRoutingPolicy(p.RoutingPolicy)
	if err != nil {
		return err
	}
	recoveryPolicyJSON, err := marshalRecoveryPolicy(p.RecoveryPolicy)
	if err != nil {
		return err
	}
	err = s.execOne(ctx, `
		UPDATE projects
		SET name = ?, autonomy_json = ?, autopilot = ?, autopilot_paused = ?, delivery_mode = ?, merge_style = ?, max_concurrent = ?, container_image = ?, containerfile = ?, branch_template = ?, dispatch_unit = ?, epic_affinity = ?, routing_policy_json = ?, recovery_policy_json = ?
		WHERE id = ?
	`, p.Name, autonomyJSON, BoolInt(p.Autopilot), BoolInt(p.AutopilotPaused), p.DeliveryMode, p.MergeStyle, p.MaxConcurrent, p.ContainerImage, p.Containerfile, p.BranchTemplate, p.DispatchUnit, nullableBoolToSQL(p.EpicAffinity), routingPolicyJSON, recoveryPolicyJSON, p.ID)
	if IsUnique(err) {
		return fmt.Errorf("%w: project %q already exists", store.ErrDuplicate, p.Name)
	}
	return err
}

// SetProjectHeadline sets (or clears) a project's headline.
func (s *SQLiteStore) SetProjectHeadline(ctx context.Context, id, headline string, at time.Time) error {
	var atVal any
	if headline != "" {
		atVal = FormatTime(at.UTC())
	}
	return s.execOne(ctx, `UPDATE projects SET headline = ?, headline_at = ? WHERE id = ?`, headline, atVal, id)
}

// UpdateProjectDelivery updates a project's delivery mode and merge style overrides.
func (s *SQLiteStore) UpdateProjectDelivery(ctx context.Context, id, deliveryMode, mergeStyle string) error {
	return s.execOne(ctx, `UPDATE projects SET delivery_mode = ?, merge_style = ? WHERE id = ?`, deliveryMode, mergeStyle, id)
}

func (s *SQLiteStore) ListProjects(ctx context.Context) ([]store.Project, error) {
	return queryAll(ctx, s, scanProject, `SELECT `+projectColumns+` FROM projects ORDER BY is_default DESC, created_at ASC`)
}

func (s *SQLiteStore) DeleteProject(ctx context.Context, id string) error {
	if id == store.DefaultProjectID {
		return store.ErrProtectedDefault
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Record repos linked to this project before cascade delete so we can remove any
	// that become unlinked from all projects.
	var candidateRepoIDs []string
	rows, err := tx.QueryContext(ctx, `SELECT repo_id FROM project_repos WHERE project_id = ?`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			_ = rows.Close()
			return err
		}
		candidateRepoIDs = append(candidateRepoIDs, rid)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET project_id = ?, repo_id = ''
		WHERE project_id = ?
	`, store.DefaultProjectID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE chat_sessions
		SET project_id = ?
		WHERE project_id = ?
	`, store.DefaultProjectID, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ? AND is_default = 0`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}

	for _, rid := range candidateRepoIDs {
		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM project_repos WHERE repo_id = ?`, rid).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET repo_id = '' WHERE repo_id = ?`, rid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, rid); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// --- Repos (fleet-wide registry keyed by remote_url, linked M:N via project_repos) ---

const repoColumns = `r.id, r.sid, r.name, r.identity, r.remote_url, r.default_branch, r.pipeline, r.delivery_mode, r.merge_style, r.created_at`

func scanRepo(scanner interface{ Scan(...any) error }) (store.Repo, error) {
	var (
		r         store.Repo
		createdAt string
	)
	if err := scanner.Scan(
		&r.ID, &r.SID, &r.Name, &r.Identity, &r.RemoteURL,
		&r.DefaultBranch, &r.Pipeline, &r.DeliveryMode, &r.MergeStyle, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Repo{}, store.ErrNotFound
		}
		return store.Repo{}, err
	}
	r.CreatedAt = ParseTime(createdAt)
	return r, nil
}

func (s *SQLiteStore) loadRepoProjects(ctx context.Context, repoID string) ([]string, error) {
	rows, err := s.query(ctx, `
		SELECT project_id FROM project_repos
		WHERE repo_id = ?
		ORDER BY created_at ASC, project_id ASC
	`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pids []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		pids = append(pids, pid)
	}
	return pids, rows.Err()
}

func (s *SQLiteStore) attachRepoProjects(ctx context.Context, repos []store.Repo) error {
	if len(repos) == 0 {
		return nil
	}
	rows, err := s.query(ctx, `
		SELECT repo_id, project_id FROM project_repos
		ORDER BY created_at ASC, project_id ASC
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	byRepo := make(map[string][]string, len(repos))
	for rows.Next() {
		var rid, pid string
		if err := rows.Scan(&rid, &pid); err != nil {
			return err
		}
		byRepo[rid] = append(byRepo[rid], pid)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range repos {
		repos[i].ProjectIDs = byRepo[repos[i].ID]
	}
	return nil
}

func repoTargetProjectIDs(r store.Repo) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(pid string) {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			return
		}
		if _, ok := seen[pid]; ok {
			return
		}
		seen[pid] = struct{}{}
		out = append(out, pid)
	}
	for _, pid := range r.ProjectIDs {
		add(pid)
	}
	if len(out) == 0 {
		out = []string{store.DefaultProjectID}
	}
	return out
}

// checkRepoIdentity checks r's identity against its remote URL: a remote repo has one, a
// hosted repo none.
func checkRepoIdentity(r *store.Repo) error {
	r.RemoteURL = strings.TrimSpace(r.RemoteURL)
	if r.Identity == "" {
		r.Identity = store.RepoIdentityRemote
	}
	switch r.Identity {
	case store.RepoIdentityRemote:
		if r.RemoteURL == "" {
			return fmt.Errorf("%w: remote_url is required", store.ErrInvalidWork)
		}
	case store.RepoIdentityHosted:
		if r.RemoteURL != "" {
			return fmt.Errorf("%w: a repo the hub hosts has no remote_url", store.ErrInvalidWork)
		}
	default:
		return fmt.Errorf("%w: unknown repo identity %q", store.ErrInvalidWork, r.Identity)
	}
	return nil
}

func (s *SQLiteStore) CreateRepo(ctx context.Context, r store.Repo) error {
	if err := checkRepoIdentity(&r); err != nil {
		return err
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return fmt.Errorf("%w: repo name is required", store.ErrInvalidWork)
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	projectIDs := repoTargetProjectIDs(r)

	// If a repo with the same normalized remote_url already exists, link it to the
	// requested project(s) instead of creating a duplicate row.
	// A hosted repo is new by definition: its identity is the row.
	if !r.Hosted() {
		existing, err := s.GetRepoByRemoteURL(ctx, r.RemoteURL)
		if err == nil {
			return s.linkRepoProjects(ctx, existing, projectIDs, r.CreatedAt, r.RemoteURL)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}

	if err := s.assignIDs(ctx, ids.Repo, &r.ID, &r.SID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := FormatTime(r.CreatedAt)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO repos (id, sid, name, identity, remote_url, remote_key, default_branch, pipeline, delivery_mode, merge_style, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.SID, r.Name, r.Identity, r.RemoteURL, gitutil.NormalizeRemoteURL(r.RemoteURL), r.DefaultBranch, r.Pipeline, r.DeliveryMode, r.MergeStyle, now); err != nil {
		if !IsUnique(err) {
			return err
		}
		// Another caller registered the same remote since the lookup: link to its row.
		_ = tx.Rollback()
		existing, gerr := s.GetRepoByRemoteURL(ctx, r.RemoteURL)
		if gerr != nil {
			return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, r.RemoteURL)
		}
		return s.linkRepoProjects(ctx, existing, projectIDs, r.CreatedAt, r.RemoteURL)
	}
	for _, pid := range projectIDs {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
			VALUES (?, ?, ?)
		`, pid, r.ID, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// linkRepoProjects links an existing repo to projectIDs; it reports ErrDuplicate when
// the repo is already in all of them.
func (s *SQLiteStore) linkRepoProjects(ctx context.Context, existing store.Repo, projectIDs []string, at time.Time, remoteURL string) error {
	now := FormatTime(at)
	added := 0
	for _, pid := range projectIDs {
		if existing.HasProject(pid) {
			continue
		}
		if _, err := s.exec(ctx, `
			INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
			VALUES (?, ?, ?)
		`, pid, existing.ID, now); err != nil {
			return err
		}
		added++
	}
	if added == 0 {
		return fmt.Errorf("%w: repo %q already registered in project", store.ErrDuplicate, remoteURL)
	}
	return nil
}

func (s *SQLiteStore) GetRepo(ctx context.Context, id string) (store.Repo, error) {
	row := s.queryRow(ctx, `SELECT `+repoColumns+` FROM repos r WHERE r.id = ?`, id)
	r, err := scanRepo(row)
	if err != nil {
		return store.Repo{}, err
	}
	pids, err := s.loadRepoProjects(ctx, r.ID)
	if err != nil {
		return store.Repo{}, err
	}
	r.ProjectIDs = pids
	return r, nil
}

func (s *SQLiteStore) GetRepoByRemoteURL(ctx context.Context, remoteURL string) (store.Repo, error) {
	key := gitutil.NormalizeRemoteURL(remoteURL)
	if key == "" {
		return store.Repo{}, store.ErrNotFound
	}
	r, err := scanRepo(s.queryRow(ctx, `SELECT `+repoColumns+` FROM repos r WHERE r.remote_key = ?`, key))
	if err != nil {
		return store.Repo{}, err
	}
	pids, err := s.loadRepoProjects(ctx, r.ID)
	if err != nil {
		return store.Repo{}, err
	}
	r.ProjectIDs = pids
	return r, nil
}

// UpdateRepo updates a repo's fields; its identity never changes.
func (s *SQLiteStore) UpdateRepo(ctx context.Context, r store.Repo) error {
	cur, err := s.GetRepo(ctx, r.ID)
	if err != nil {
		return err
	}
	r.Identity = cur.Identity
	if err := checkRepoIdentity(&r); err != nil {
		return err
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return fmt.Errorf("%w: repo name is required", store.ErrInvalidWork)
	}
	if !r.Hosted() {
		if other, err := s.GetRepoByRemoteURL(ctx, r.RemoteURL); err == nil && other.ID != r.ID {
			return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, r.RemoteURL)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	err = s.execOne(ctx, `
		UPDATE repos
		SET name = ?, remote_url = ?, remote_key = ?, default_branch = ?, pipeline = ?, delivery_mode = ?, merge_style = ?
		WHERE id = ?
	`, r.Name, r.RemoteURL, gitutil.NormalizeRemoteURL(r.RemoteURL), r.DefaultBranch, r.Pipeline, r.DeliveryMode, r.MergeStyle, r.ID)
	if IsUnique(err) {
		return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, r.RemoteURL)
	}
	return err
}

// UpdateRepoDelivery updates a repo's delivery mode, merge style, and remote URL.
func (s *SQLiteStore) UpdateRepoDelivery(ctx context.Context, id, deliveryMode, mergeStyle, remoteURL string) error {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return fmt.Errorf("%w: remote_url is required", store.ErrInvalidWork)
	}
	if other, err := s.GetRepoByRemoteURL(ctx, remoteURL); err == nil && other.ID != id {
		return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, remoteURL)
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	err := s.execOne(ctx, `UPDATE repos SET delivery_mode = ?, merge_style = ?, remote_url = ?, remote_key = ? WHERE id = ?`, deliveryMode, mergeStyle, remoteURL, gitutil.NormalizeRemoteURL(remoteURL), id)
	if IsUnique(err) {
		return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, remoteURL)
	}
	return err
}

func (s *SQLiteStore) ListRepos(ctx context.Context, projectID string) ([]store.Repo, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if projectID != "" {
		rows, err = s.query(ctx, `
			SELECT `+repoColumns+`
			FROM repos r
			JOIN project_repos pr ON pr.repo_id = r.id
			WHERE pr.project_id = ?
			ORDER BY pr.created_at ASC, r.created_at ASC
		`, projectID)
	} else {
		rows, err = s.query(ctx, `SELECT `+repoColumns+` FROM repos r ORDER BY r.created_at ASC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachRepoProjects(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLiteStore) ListProjectRepos(ctx context.Context, projectID string) ([]store.Repo, error) {
	return s.ListRepos(ctx, projectID)
}

func (s *SQLiteStore) LinkRepoToProject(ctx context.Context, projectID, repoID string) error {
	var ok int
	if err := s.queryRow(ctx, `SELECT 1 FROM projects WHERE id = ?`, projectID).Scan(&ok); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	if err := s.queryRow(ctx, `SELECT 1 FROM repos WHERE id = ?`, repoID).Scan(&ok); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	_, err := s.exec(ctx, `
		INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
		VALUES (?, ?, ?)
	`, projectID, repoID, FormatTime(time.Now().UTC()))
	return err
}

func (s *SQLiteStore) UnlinkRepoFromProject(ctx context.Context, projectID, repoID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `DELETE FROM project_repos WHERE project_id = ? AND repo_id = ?`, projectID, repoID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, store.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM issue_repo_bindings
		WHERE repo_id = ? AND issue_id IN (SELECT id FROM issues WHERE project_id = ?)
	`, repoID, projectID); err != nil {
		return false, err
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM project_repos WHERE repo_id = ?`, repoID).Scan(&remaining); err != nil {
		return false, err
	}
	deleted := false
	if remaining == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET repo_id = '' WHERE repo_id = ?`, repoID); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, repoID); err != nil {
			return false, err
		}
		deleted = true
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return deleted, nil
}

func (s *SQLiteStore) DeleteRepo(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET repo_id = '' WHERE repo_id = ?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM repos WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return tx.Commit()
}

// --- Issues ---

// primaryRefColumn selects an issue's primary external ref (SYR-0Q9FS) as
// "tracker<US>external_id<US>url" ("" when it has none): the most recently synced, then by
// tracker and ID. tbl is how the query names the issues table.
func primaryRefColumn(tbl string) string {
	return `COALESCE((SELECT r.tracker || char(31) || r.external_id || char(31) || r.url FROM external_refs r
		WHERE r.issue_id = ` + tbl + `.id ORDER BY r.synced_at DESC, r.tracker ASC, r.external_id ASC LIMIT 1), '')`
}

var issueColumns = `id, sid, slug, external_id, project_id, parent_id, kind, title, body, acceptance_json, labels_json, priority, status, assignee, orphan_policy, hints_json, steering_note, queue_rank, verify_cmd, syre_changed, autonomy_json, attempt, lease_holder_type, lease_actor, lease_session_id, lease_worker_id, lease_task_id, lease_expires_at, lease_heartbeat_at, created_at, updated_at, version, ` + primaryRefColumn("issues")

var issueColumnsAliased = `t.id, t.sid, t.slug, t.external_id, t.project_id, t.parent_id, t.kind, t.title, t.body, t.acceptance_json, t.labels_json, t.priority, t.status, t.assignee, t.orphan_policy, t.hints_json, t.steering_note, t.queue_rank, t.verify_cmd, t.syre_changed, t.autonomy_json, t.attempt, t.lease_holder_type, t.lease_actor, t.lease_session_id, t.lease_worker_id, t.lease_task_id, t.lease_expires_at, t.lease_heartbeat_at, t.created_at, t.updated_at, t.version, ` + primaryRefColumn("t")

func scanIssue(scanner interface{ Scan(...any) error }) (store.Issue, error) {
	var (
		t                store.Issue
		parentID         sql.NullString
		acceptanceJSON   string
		labelsJSON       string
		hintsJSON        string
		autonomyJSON     string
		leaseHolderType  string
		leaseActor       string
		leaseSessionID   string
		leaseWorkerID    string
		leaseTaskID      string
		leaseExpiresAt   sql.NullString
		leaseHeartbeatAt sql.NullString
		syreChanged      int
		createdAt        string
		updatedAt        string
		primaryRef       string
	)
	if err := scanner.Scan(
		&t.ID, &t.SID, &t.Slug, &t.ExternalID, &t.ProjectID, &parentID, &t.Kind, &t.Title, &t.Body,
		&acceptanceJSON, &labelsJSON, &t.Priority, &t.Status, &t.Assignee, &t.OrphanPolicy,
		&hintsJSON, &t.SteeringNote, &t.QueueRank, &t.VerifyCmd, &syreChanged, &autonomyJSON, &t.Attempt,
		&leaseHolderType, &leaseActor, &leaseSessionID, &leaseWorkerID, &leaseTaskID, &leaseExpiresAt, &leaseHeartbeatAt,
		&createdAt, &updatedAt, &t.Version, &primaryRef,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Issue{}, store.ErrNotFound
		}
		return store.Issue{}, err
	}
	t.ParentID = parentID.String
	t.SyreChanged = syreChanged != 0
	if parts := strings.SplitN(primaryRef, "\x1f", 3); len(parts) == 3 && parts[1] != "" {
		t.Ref = &store.ExternalRef{IssueID: t.ID, Tracker: parts[0], ExternalID: parts[1], URL: parts[2]}
	}
	t.DisplayID = store.IssueDisplayID(t)
	if t.OrphanPolicy == "" {
		t.OrphanPolicy = store.IssueOrphanPolicyRequeue
	}
	_ = json.Unmarshal([]byte(acceptanceJSON), &t.Acceptance)
	if t.Acceptance == nil {
		t.Acceptance = []store.AcceptanceItem{}
	}
	_ = json.Unmarshal([]byte(labelsJSON), &t.Labels)
	if t.Labels == nil {
		t.Labels = []string{}
	}
	if strings.TrimSpace(hintsJSON) != "" {
		_ = json.Unmarshal([]byte(hintsJSON), &t.Hints)
	}
	t.Autonomy = unmarshalAutonomy(autonomyJSON)
	if leaseWorkerID != "" || leaseActor != "" || leaseExpiresAt.Valid {
		lease := &store.IssueLease{
			HolderType:  leaseHolderType,
			Actor:       leaseActor,
			SessionID:   leaseSessionID,
			WorkerID:    leaseWorkerID,
			TaskID:      leaseTaskID,
			HeartbeatAt: ParseNullTime(leaseHeartbeatAt),
		}
		if exp := ParseNullTime(leaseExpiresAt); exp != nil {
			lease.ExpiresAt = *exp
		}
		t.Lease = lease
	}
	t.CreatedAt = ParseTime(createdAt)
	t.UpdatedAt = ParseTime(updatedAt)
	return t, nil
}

func (s *SQLiteStore) validateParentInTx(ctx context.Context, tx *sql.Tx, issueID, projectID string, childKind store.IssueKind, parentID string) error {
	if parentID == "" {
		return nil
	}
	if issueID != "" && parentID == issueID {
		return fmt.Errorf("%w: issue cannot be its own parent", store.ErrCycle)
	}
	var parentProject string
	var parentKind store.IssueKind
	err := tx.QueryRowContext(ctx, `SELECT project_id, kind FROM issues WHERE id = ?`, parentID).Scan(&parentProject, &parentKind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: parent issue %s not found", store.ErrInvalidWork, parentID)
	}
	if err != nil {
		return err
	}
	if parentProject != projectID {
		return fmt.Errorf("%w: parent issue belongs to a different project", store.ErrInvalidWork)
	}
	if err := store.ValidateIssueHierarchy(childKind, parentKind); err != nil {
		return err
	}
	if issueID != "" {
		// Ensure parentID is not a descendant of issueID (no parent cycle).
		var hit int
		err := tx.QueryRowContext(ctx, `
			WITH RECURSIVE anc(id) AS (
				SELECT parent_id FROM issues WHERE id = ? AND parent_id IS NOT NULL
				UNION
				SELECT t.parent_id FROM issues t JOIN anc a ON t.id = a.id WHERE t.parent_id IS NOT NULL
			)
			SELECT 1 FROM anc WHERE id = ? LIMIT 1
		`, parentID, issueID).Scan(&hit)
		if err == nil {
			return fmt.Errorf("%w: parent %s is a descendant of %s", store.ErrCycle, parentID, issueID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) CreateIssue(ctx context.Context, t store.Issue) (store.Issue, error) {
	if err := store.NormalizeAndValidateIssue(&t); err != nil {
		return store.Issue{}, err
	}
	if t.ProjectID == "" {
		t.ProjectID = store.DefaultProjectID
	}
	now := time.Now().UTC()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = t.CreatedAt
	}
	t.Version = 0
	if err := s.assignIDs(ctx, ids.Issue, &t.ID, &t.SID); err != nil {
		return store.Issue{}, err
	}
	acceptanceJSON, err := json.Marshal(t.Acceptance)
	if err != nil {
		return store.Issue{}, err
	}
	labelsJSON, err := json.Marshal(t.Labels)
	if err != nil {
		return store.Issue{}, err
	}
	hintsJSON, err := json.Marshal(t.Hints)
	if err != nil {
		return store.Issue{}, err
	}
	autonomyJSON, err := marshalAutonomy(t.Autonomy)
	if err != nil {
		return store.Issue{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var projExists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, t.ProjectID).Scan(&projExists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Issue{}, fmt.Errorf("%w: project %s not found", store.ErrNotFound, t.ProjectID)
		}
		return store.Issue{}, err
	}
	if err := s.validateParentInTx(ctx, tx, t.ID, t.ProjectID, t.Kind, t.ParentID); err != nil {
		return store.Issue{}, err
	}
	var parentVal any
	if t.ParentID != "" {
		parentVal = t.ParentID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO issues (
			id, sid, slug, external_id, project_id, parent_id, kind, title, body,
			acceptance_json, labels_json, priority, status, assignee, orphan_policy,
			hints_json, steering_note, queue_rank, verify_cmd, syre_changed, autonomy_json, attempt, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.SID, t.Slug, t.ExternalID, t.ProjectID, parentVal, t.Kind, t.Title, t.Body,
		string(acceptanceJSON), string(labelsJSON), t.Priority, t.Status, t.Assignee, t.OrphanPolicy,
		string(hintsJSON), t.SteeringNote, t.QueueRank, t.VerifyCmd, BoolInt(t.SyreChanged), autonomyJSON, t.Attempt, FormatTime(t.CreatedAt), FormatTime(t.UpdatedAt)); err != nil {
		if isExternalIDConflict(err) {
			return store.Issue{}, fmt.Errorf("%w: external_id %q already exists in project", store.ErrDuplicate, t.ExternalID)
		}
		return store.Issue{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, err
	}
	t.DisplayID = store.IssueDisplayID(t)
	return t, nil
}

func (s *SQLiteStore) GetIssue(ctx context.Context, id string) (store.Issue, error) {
	row := s.queryRow(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, id)
	return scanIssue(row)
}

func (s *SQLiteStore) UpdateIssue(ctx context.Context, t store.Issue) (store.Issue, error) {
	if err := store.NormalizeAndValidateIssue(&t); err != nil {
		return store.Issue{}, err
	}
	acceptanceJSON, err := json.Marshal(t.Acceptance)
	if err != nil {
		return store.Issue{}, err
	}
	labelsJSON, err := json.Marshal(t.Labels)
	if err != nil {
		return store.Issue{}, err
	}
	hintsJSON, err := json.Marshal(t.Hints)
	if err != nil {
		return store.Issue{}, err
	}
	autonomyJSON, err := marshalAutonomy(t.Autonomy)
	if err != nil {
		return store.Issue{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curProject, curSID, curCreated string
		curKind                        store.IssueKind
		curParentID                    sql.NullString
	)
	err = tx.QueryRowContext(ctx, `SELECT sid, project_id, parent_id, kind, created_at FROM issues WHERE id = ?`, t.ID).Scan(&curSID, &curProject, &curParentID, &curKind, &curCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Issue{}, store.ErrNotFound
	}
	if err != nil {
		return store.Issue{}, err
	}
	moving, err := resolveIssueMoveInTx(ctx, tx, &t, curProject, curParentID)
	if err != nil {
		return store.Issue{}, err
	}
	if err := s.validateParentInTx(ctx, tx, t.ID, t.ProjectID, t.Kind, t.ParentID); err != nil {
		return store.Issue{}, err
	}
	if t.Kind != curKind {
		if err := validateChildKindsInTx(ctx, tx, t.ID, t.Kind); err != nil {
			return store.Issue{}, err
		}
	}

	now := time.Now().UTC()
	nowStr := FormatTime(now)
	t.SID = curSID
	t.CreatedAt = ParseTime(curCreated)
	t.UpdatedAt = now
	var parentVal any
	if t.ParentID != "" {
		parentVal = t.ParentID
	}
	// The row is written only over the version the caller read (store.Store.UpdateIssue).
	res, err := tx.ExecContext(ctx, `
		UPDATE issues
		SET slug = ?, external_id = ?, project_id = ?, parent_id = ?, kind = ?, title = ?, body = ?,
		    acceptance_json = ?, labels_json = ?, priority = ?, status = ?, assignee = ?, orphan_policy = ?,
		    hints_json = ?, steering_note = ?, queue_rank = ?, verify_cmd = ?, syre_changed = ?, autonomy_json = ?, attempt = ?, updated_at = ?,
		    version = version + 1
		WHERE id = ? AND version = ?
	`, t.Slug, t.ExternalID, t.ProjectID, parentVal, t.Kind, t.Title, t.Body,
		string(acceptanceJSON), string(labelsJSON), t.Priority, t.Status, t.Assignee, t.OrphanPolicy,
		string(hintsJSON), t.SteeringNote, t.QueueRank, t.VerifyCmd, BoolInt(t.SyreChanged), autonomyJSON, t.Attempt, nowStr, t.ID, t.Version)
	if err != nil {
		if isExternalIDConflict(err) {
			return store.Issue{}, fmt.Errorf("%w: external_id %q already exists in project", store.ErrDuplicate, t.ExternalID)
		}
		return store.Issue{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return store.Issue{}, err
	} else if n == 0 {
		return store.Issue{}, fmt.Errorf("%w: issue %s", store.ErrStale, t.ID)
	}
	if moving {
		if err := moveIssueSubtreeInTx(ctx, tx, t.ID, t.ProjectID, nowStr); err != nil {
			return store.Issue{}, err
		}
	}
	updated, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, t.ID))
	if err != nil {
		return store.Issue{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, err
	}
	return updated, nil
}

// resolveIssueMoveInTx defaults t's project to its current one and reports
// whether the update moves it to another project; a move checks the
// destination exists and detaches t from its old parent unless the caller
// reparented it.
func resolveIssueMoveInTx(ctx context.Context, tx *sql.Tx, t *store.Issue, curProject string, curParentID sql.NullString) (bool, error) {
	if t.ProjectID == "" {
		t.ProjectID = curProject
	}
	moving := t.ProjectID != curProject
	if moving {
		var projExists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, t.ProjectID).Scan(&projExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("%w: project %s not found", store.ErrNotFound, t.ProjectID)
			}
			return false, err
		}
		// If the caller moved the issue without explicitly reparenting it, detach from the
		// old project's parent so it becomes a root in the destination project.
		if t.ParentID != "" && t.ParentID == curParentID.String {
			t.ParentID = ""
		}
	}
	return moving, nil
}

// validateChildKindsInTx checks that the existing children of issue id remain
// valid under its new kind.
func validateChildKindsInTx(ctx context.Context, tx *sql.Tx, id string, kind store.IssueKind) error {
	rows, err := tx.QueryContext(ctx, `SELECT kind FROM issues WHERE parent_id = ?`, id)
	if err != nil {
		return err
	}
	var childKinds []store.IssueKind
	for rows.Next() {
		var ck store.IssueKind
		if err := rows.Scan(&ck); err != nil {
			_ = rows.Close()
			return err
		}
		childKinds = append(childKinds, ck)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ck := range childKinds {
		if err := store.ValidateIssueHierarchy(ck, kind); err != nil {
			return err
		}
	}
	return nil
}

// moveIssueSubtreeInTx moves the entire descendant subtree of issue id to
// projectID together and drops repo bindings that do not belong to the
// destination project.
func moveIssueSubtreeInTx(ctx context.Context, tx *sql.Tx, id, projectID, nowStr string) error {
	if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE subtree(id) AS (
				SELECT id FROM issues WHERE id = ?
				UNION ALL
				SELECT c.id FROM issues c JOIN subtree s ON c.parent_id = s.id
			)
			UPDATE issues
			SET project_id = ?, updated_at = ?, version = version + 1
			WHERE id IN (SELECT id FROM subtree WHERE id != ?)
		`, id, projectID, nowStr, id); err != nil {
		if isExternalIDConflict(err) {
			return fmt.Errorf("%w: a child issue's external_id already exists in the destination project", store.ErrDuplicate)
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE subtree(id) AS (
				SELECT id FROM issues WHERE id = ?
				UNION ALL
				SELECT c.id FROM issues c JOIN subtree s ON c.parent_id = s.id
			)
			DELETE FROM issue_repo_bindings
			WHERE issue_id IN (SELECT id FROM subtree)
			  AND repo_id NOT IN (SELECT repo_id FROM project_repos WHERE project_id = ?)
		`, id, projectID); err != nil {
		return err
	}
	return nil
}

func (s *SQLiteStore) ListIssues(ctx context.Context, f store.IssueFilter) ([]store.Issue, error) {
	var conds []string
	var args []any
	if f.ProjectID != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.ParentID != "" {
		conds = append(conds, "parent_id = ?")
		args = append(args, f.ParentID)
	} else if f.RootOnly {
		conds = append(conds, "parent_id IS NULL")
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if f.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, f.Kind)
	}
	if p := strings.TrimSpace(f.Priority); p != "" {
		conds = append(conds, "LOWER(priority) = LOWER(?)")
		args = append(args, p)
	}

	q := `SELECT ` + issueColumns + ` FROM issues`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY priority ASC, created_at ASC"
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}

	return queryAll(ctx, s, scanIssue, q, args...)
}

func (s *SQLiteStore) SetIssueQueueRanks(ctx context.Context, ranks map[string]int) ([]store.Issue, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	nowStr := FormatTime(time.Now().UTC())
	out := make([]store.Issue, 0, len(ranks))
	for id, rank := range ranks {
		res, err := tx.ExecContext(ctx, `UPDATE issues SET queue_rank = ?, updated_at = ?, version = version + 1 WHERE id = ?`, rank, nowStr, id)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, fmt.Errorf("%w: issue %s", store.ErrNotFound, id)
		}
		t, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, id))
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLiteStore) ListAdHocTasks(ctx context.Context, projectID string, status protocol.TaskStatus, limit int) ([]store.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	conds := []string{"COALESCE(issue_id, '') = ''"}
	var args []any
	if projectID != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, projectID)
	}
	if status != "" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	args = append(args, limit)
	rows, err := s.query(ctx, `SELECT `+taskSelectColumns+` FROM tasks WHERE `+strings.Join(conds, " AND ")+` ORDER BY created_at DESC LIMIT ?`, args...)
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

func (s *SQLiteStore) CountWorkIssuesByStatus(ctx context.Context) (map[string]map[store.IssueStatus]int, error) {
	rows, err := s.query(ctx, `SELECT project_id, status, COUNT(*) FROM issues
		WHERE kind NOT IN ('initiative', 'epic') GROUP BY project_id, status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[store.IssueStatus]int{}
	for rows.Next() {
		var project string
		var status store.IssueStatus
		var n int
		if err := rows.Scan(&project, &status, &n); err != nil {
			return nil, err
		}
		if out[project] == nil {
			out[project] = map[store.IssueStatus]int{}
		}
		out[project][status] = n
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteIssue(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET issue_id = '' WHERE issue_id = ?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM issues WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return tx.Commit()
}

// --- Issue Edges (blocked_by DAG with cycle rejection) ---

func (s *SQLiteStore) AddIssueEdge(ctx context.Context, issueID, blockedByID string) error {
	if issueID == "" || blockedByID == "" {
		return fmt.Errorf("%w: issue_id and blocked_by_id are required", store.ErrInvalidWork)
	}
	if issueID == blockedByID {
		return fmt.Errorf("%w: issue cannot block itself", store.ErrCycle)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM issues WHERE id IN (?, ?)`, issueID, blockedByID).Scan(&count); err != nil {
		return err
	}
	if count != 2 {
		return store.ErrNotFound
	}

	// Reject cycles: if blockedByID already transitively depends on issueID, adding
	// issueID -> blockedByID would close a cycle.
	var hit int
	err = tx.QueryRowContext(ctx, `
		WITH RECURSIVE reach(id) AS (
			SELECT blocked_by_id FROM issue_edges WHERE issue_id = ?
			UNION
			SELECT e.blocked_by_id FROM issue_edges e JOIN reach r ON e.issue_id = r.id
		)
		SELECT 1 FROM reach WHERE id = ? LIMIT 1
	`, blockedByID, issueID).Scan(&hit)
	if err == nil {
		return fmt.Errorf("%w: adding edge %s blocked_by %s creates a cycle", store.ErrCycle, issueID, blockedByID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO issue_edges (issue_id, blocked_by_id, created_at)
		VALUES (?, ?, ?)
	`, issueID, blockedByID, FormatTime(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) RemoveIssueEdge(ctx context.Context, issueID, blockedByID string) error {
	res, err := s.exec(ctx, `DELETE FROM issue_edges WHERE issue_id = ? AND blocked_by_id = ?`, issueID, blockedByID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func scanIssueEdges(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]store.IssueEdge, error) {
	out := []store.IssueEdge{}
	for rows.Next() {
		var e store.IssueEdge
		var createdAt string
		if err := rows.Scan(&e.IssueID, &e.BlockedByID, &createdAt); err != nil {
			return nil, err
		}
		e.CreatedAt = ParseTime(createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListIssueEdgesByProject(ctx context.Context, projectID string) ([]store.IssueEdge, error) {
	q := `
		SELECT e.issue_id, e.blocked_by_id, e.created_at
		FROM issue_edges e
		JOIN issues t ON t.id = e.issue_id`
	var args []any
	if projectID != "" {
		q += ` WHERE t.project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY e.created_at ASC, e.issue_id ASC`
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssueEdges(rows)
}

func (s *SQLiteStore) ListLatestDigestJSON(ctx context.Context) ([]store.IssueDigestRaw, error) {
	rows, err := s.query(ctx, `
		SELECT t.issue_id, t.digest_json
		FROM tasks t
		WHERE t.issue_id != '' AND t.digest_json != ''
		  AND t.id = (
			SELECT t2.id FROM tasks t2
			WHERE t2.issue_id = t.issue_id AND t2.digest_json != ''
			ORDER BY COALESCE(t2.completed_at, t2.started_at, t2.created_at) DESC, t2.id DESC
			LIMIT 1
		  )
		ORDER BY t.issue_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IssueDigestRaw{}
	for rows.Next() {
		var d store.IssueDigestRaw
		if err := rows.Scan(&d.IssueID, &d.DigestJSON); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) LatestDigestJSON(ctx context.Context, issueID string) (string, error) {
	var raw string
	err := s.queryRow(ctx, `
		SELECT digest_json FROM tasks
		WHERE issue_id = ? AND digest_json != ''
		ORDER BY COALESCE(completed_at, started_at, created_at) DESC, id DESC
		LIMIT 1
	`, issueID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return raw, nil
}

func (s *SQLiteStore) ListIssueEdges(ctx context.Context, issueID string) ([]store.IssueEdge, error) {
	rows, err := s.query(ctx, `
		SELECT issue_id, blocked_by_id, created_at
		FROM issue_edges WHERE issue_id = ? ORDER BY created_at ASC
	`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssueEdges(rows)
}

func (s *SQLiteStore) ListIssueBlocking(ctx context.Context, blockedByID string) ([]store.IssueEdge, error) {
	rows, err := s.query(ctx, `
		SELECT issue_id, blocked_by_id, created_at
		FROM issue_edges WHERE blocked_by_id = ? ORDER BY created_at ASC
	`, blockedByID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIssueEdges(rows)
}

// --- Issue Repo Bindings ---

func (s *SQLiteStore) PutIssueRepoBinding(ctx context.Context, b store.IssueRepoBinding) error {
	if b.IssueID == "" || b.RepoID == "" {
		return fmt.Errorf("%w: issue_id and repo_id are required", store.ErrInvalidWork)
	}
	var issueProj string
	if err := s.queryRow(ctx, `SELECT project_id FROM issues WHERE id = ?`, b.IssueID).Scan(&issueProj); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	var exists int
	if err := s.queryRow(ctx, `SELECT 1 FROM repos WHERE id = ?`, b.RepoID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	var linked int
	if err := s.queryRow(ctx, `SELECT COUNT(1) FROM project_repos WHERE project_id = ? AND repo_id = ?`, issueProj, b.RepoID).Scan(&linked); err != nil {
		return err
	}
	if linked == 0 {
		return fmt.Errorf("%w: repo belongs to a different project than issue", store.ErrInvalidWork)
	}
	_, err := s.exec(ctx, `
		INSERT INTO issue_repo_bindings (issue_id, repo_id, base_branch, target_branch)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(issue_id, repo_id) DO UPDATE SET
			base_branch = excluded.base_branch,
			target_branch = excluded.target_branch
	`, b.IssueID, b.RepoID, strings.TrimSpace(b.BaseBranch), strings.TrimSpace(b.TargetBranch))
	return err
}

func (s *SQLiteStore) RemoveIssueRepoBinding(ctx context.Context, issueID, repoID string) error {
	res, err := s.exec(ctx, `DELETE FROM issue_repo_bindings WHERE issue_id = ? AND repo_id = ?`, issueID, repoID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) ListIssueRepoBindings(ctx context.Context, issueID string) ([]store.IssueRepoBinding, error) {
	rows, err := s.query(ctx, `
		SELECT issue_id, repo_id, base_branch, target_branch
		FROM issue_repo_bindings WHERE issue_id = ? ORDER BY repo_id ASC
	`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IssueRepoBinding{}
	for rows.Next() {
		var b store.IssueRepoBinding
		if err := rows.Scan(&b.IssueID, &b.RepoID, &b.BaseBranch, &b.TargetBranch); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// --- External Refs ---

func (s *SQLiteStore) PutExternalRef(ctx context.Context, ref store.ExternalRef) error {
	ref.Tracker = strings.TrimSpace(ref.Tracker)
	ref.ExternalID = strings.TrimSpace(ref.ExternalID)
	if ref.IssueID == "" || ref.Tracker == "" || ref.ExternalID == "" {
		return fmt.Errorf("%w: issue_id, tracker, and external_id are required", store.ErrInvalidWork)
	}
	var exists int
	if err := s.queryRow(ctx, `SELECT 1 FROM issues WHERE id = ?`, ref.IssueID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	_, err := s.exec(ctx, `
		INSERT INTO external_refs (issue_id, tracker, external_id, url, version, synced_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(issue_id, tracker, external_id) DO UPDATE SET
			url = excluded.url,
			version = excluded.version,
			synced_at = excluded.synced_at
	`, ref.IssueID, ref.Tracker, ref.ExternalID, strings.TrimSpace(ref.URL), strings.TrimSpace(ref.Version), syncedAt(ref.SyncedAt))
	return err
}

func (s *SQLiteStore) RemoveExternalRef(ctx context.Context, issueID, tracker, externalID string) error {
	res, err := s.exec(ctx, `
		DELETE FROM external_refs WHERE issue_id = ? AND tracker = ? AND external_id = ?
	`, issueID, strings.TrimSpace(tracker), strings.TrimSpace(externalID))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) ListExternalRefs(ctx context.Context, issueID string) ([]store.ExternalRef, error) {
	rows, err := s.query(ctx, `
		SELECT issue_id, tracker, external_id, url, version, synced_at
		FROM external_refs WHERE issue_id = ? ORDER BY tracker ASC, external_id ASC
	`, issueID)
	if err != nil {
		return nil, err
	}
	return scanExternalRefs(rows)
}

// --- Computed Rollups (never stored) ---

// GetIssueRollup computes done/total, running, and blocked counts across all non-container
// descendant issues of id (an initiative or epic).
func (s *SQLiteStore) GetIssueRollup(ctx context.Context, id string) (store.IssueRollup, error) {
	var exists int
	if err := s.queryRow(ctx, `SELECT 1 FROM issues WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.IssueRollup{}, store.ErrNotFound
		}
		return store.IssueRollup{}, err
	}
	var r store.IssueRollup
	r.IssueID = id
	err := s.queryRow(ctx, `
		WITH RECURSIVE desc_issues(id, kind, status) AS (
			SELECT id, kind, status FROM issues WHERE parent_id = ?
			UNION ALL
			SELECT t.id, t.kind, t.status FROM issues t JOIN desc_issues d ON t.parent_id = d.id
		)
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE
				WHEN status = 'awaiting_decision' THEN 1
				WHEN status NOT IN ('done', 'failed', 'canceled') AND EXISTS (
					SELECT 1 FROM issue_edges e
					JOIN issues b ON b.id = e.blocked_by_id
					WHERE e.issue_id = desc_issues.id AND b.status != 'done'
				) THEN 1
				ELSE 0
			END), 0)
		FROM desc_issues
		WHERE kind NOT IN ('initiative', 'epic')
	`, id).Scan(&r.Total, &r.Done, &r.Running, &r.Blocked)
	return r, err
}

// --- Issue Comments ---

func (s *SQLiteStore) CreateIssueComment(ctx context.Context, c store.IssueComment) (store.IssueComment, error) {
	c.IssueID = strings.TrimSpace(c.IssueID)
	c.Author = strings.TrimSpace(c.Author)
	c.SessionID = strings.TrimSpace(c.SessionID)
	c.Supersedes = strings.TrimSpace(c.Supersedes)
	c.Body = strings.TrimSpace(c.Body)
	c.Kind = strings.ToLower(strings.TrimSpace(c.Kind))
	if c.Kind == "" {
		c.Kind = store.CommentKindNote
	}
	if !store.ValidCommentKind(c.Kind) {
		return store.IssueComment{}, fmt.Errorf("%w: unknown comment kind %q", store.ErrInvalidWork, c.Kind)
	}
	if c.IssueID == "" {
		return store.IssueComment{}, fmt.Errorf("%w: issue_id is required", store.ErrInvalidWork)
	}
	if c.Body == "" {
		return store.IssueComment{}, fmt.Errorf("%w: comment body is required", store.ErrInvalidWork)
	}
	maxChars := store.MaxTypedCommentChars
	if c.Kind == store.CommentKindProgress {
		maxChars = store.MaxIssueCommentChars
	}
	if len([]rune(c.Body)) > maxChars {
		return store.IssueComment{}, fmt.Errorf("%w: comment body exceeds %d characters", store.ErrInvalidWork, maxChars)
	}
	var exists int
	if err := s.queryRow(ctx, `SELECT 1 FROM issues WHERE id = ?`, c.IssueID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.IssueComment{}, store.ErrNotFound
		}
		return store.IssueComment{}, err
	}
	if c.ID == "" {
		c.ID = ids.UUID()
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	if _, err := s.exec(ctx, `
		INSERT INTO issue_comments (id, issue_id, kind, author, session_id, supersedes, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, c.ID, c.IssueID, c.Kind, c.Author, c.SessionID, c.Supersedes, c.Body, FormatTime(c.CreatedAt)); err != nil {
		return store.IssueComment{}, err
	}
	return c, nil
}

func (s *SQLiteStore) ListIssueComments(ctx context.Context, issueID string) ([]store.IssueComment, error) {
	rows, err := s.query(ctx, `
		SELECT id, issue_id, kind, author, session_id, supersedes, body, created_at
		FROM issue_comments
		WHERE issue_id = ?
		ORDER BY created_at ASC, id ASC
	`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IssueComment{}
	for rows.Next() {
		var c store.IssueComment
		var createdAt string
		if err := rows.Scan(&c.ID, &c.IssueID, &c.Kind, &c.Author, &c.SessionID, &c.Supersedes, &c.Body, &createdAt); err != nil {
			return nil, err
		}
		if c.Kind == "" {
			c.Kind = store.CommentKindNote
		}
		c.CreatedAt = ParseTime(createdAt)
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Issue Events (append-only audit log) ---

func (s *SQLiteStore) AppendIssueEvent(ctx context.Context, ev store.IssueEvent) (store.IssueEvent, error) {
	ev.IssueID = strings.TrimSpace(ev.IssueID)
	ev.Actor = strings.TrimSpace(ev.Actor)
	ev.SessionID = strings.TrimSpace(ev.SessionID)
	ev.Kind = strings.TrimSpace(ev.Kind)
	if ev.IssueID == "" || ev.Kind == "" {
		return store.IssueEvent{}, fmt.Errorf("%w: issue_id and kind are required", store.ErrInvalidWork)
	}
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	res, err := s.exec(ctx, `
		INSERT INTO issue_events (issue_id, actor, session_id, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, ev.IssueID, ev.Actor, ev.SessionID, ev.Kind, ev.PayloadJSON, FormatTime(ev.CreatedAt))
	if err != nil {
		return store.IssueEvent{}, err
	}
	ev.Seq, _ = res.LastInsertId()
	return ev, nil
}

func (s *SQLiteStore) ListIssueEvents(ctx context.Context, issueID string, afterSeq int64, limit int) ([]store.IssueEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(issueID) != "" {
		rows, err = s.query(ctx, `
			SELECT seq, issue_id, actor, session_id, kind, payload_json, created_at
			FROM issue_events
			WHERE issue_id = ? AND seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, issueID, afterSeq, limit)
	} else {
		rows, err = s.query(ctx, `
			SELECT seq, issue_id, actor, session_id, kind, payload_json, created_at
			FROM issue_events
			WHERE seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, afterSeq, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IssueEvent{}
	for rows.Next() {
		var ev store.IssueEvent
		var createdAt string
		if err := rows.Scan(&ev.Seq, &ev.IssueID, &ev.Actor, &ev.SessionID, &ev.Kind, &ev.PayloadJSON, &createdAt); err != nil {
			return nil, err
		}
		ev.CreatedAt = ParseTime(createdAt)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// GetIssueByRef looks up an issue by, in order: UUID or exact SID (any case); exact
// external ID (the issue's own, then a synced external ref's; case-insensitive); SID with
// its current slug; external ID with a trailing "-<slug>" (the longest matching external
// ID wins; the slug may be stale); SID with a stale slug. External IDs are unique per project only, so an
// external ID that names issues in more than one project is ErrAmbiguousRef.
func (s *SQLiteStore) GetIssueByRef(ctx context.Context, ref string) (store.Issue, error) {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return store.Issue{}, store.ErrNotFound
	}
	// External IDs are compared as SQLite's LOWER folds them (ASCII only), on both sides:
	// Go's Unicode-aware ToLower would miss an ID with a non-ASCII letter.
	// 1. UUID or exact SID.
	if tk, err := s.oneIssueByRef(ctx, raw, `SELECT `+issueColumns+` FROM issues WHERE id = ? OR sid = ?`, raw, ids.Normalize(raw)); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	// 2. Exact external ID: the issue's own, then a synced external ref's.
	if tk, err := s.oneIssueByRef(ctx, raw, `SELECT `+issueColumns+` FROM issues WHERE external_id != '' AND LOWER(external_id) = LOWER(?)`, raw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if tk, err := s.oneIssueByRef(ctx, raw, `SELECT DISTINCT `+issueColumnsAliased+` FROM issues t JOIN external_refs r ON r.issue_id = t.id WHERE LOWER(r.external_id) = LOWER(?)`, raw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if !strings.Contains(raw, "-") {
		return store.Issue{}, store.ErrNotFound
	}
	// 3. The canonical SID-slug (the current slug).
	base, slug, _ := strings.Cut(raw, "-")
	base = strings.ToLower(base)
	isSID := ids.Valid(ids.Issue, base)
	if isSID {
		if tk, err := s.oneIssueByRef(ctx, raw, `SELECT `+issueColumns+` FROM issues WHERE sid = ? AND slug = ?`, base, strings.ToLower(slug)); !errors.Is(err, store.ErrNotFound) {
			return tk, err
		}
	}
	// 4. External-ID-slug, longest external ID first: it names more of ref than a Syre ID
	// with a stale slug would (IMPACT-5-jira-issue is the issue IMPACT-5, not IMPACT).
	if tk, err := s.oneIssueByRef(ctx, raw, `
		SELECT `+issueColumns+` FROM issues
		WHERE external_id != '' AND SUBSTR(LOWER(?1), 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-'
		  AND LENGTH(external_id) = (SELECT MAX(LENGTH(external_id)) FROM issues
		      WHERE external_id != '' AND SUBSTR(LOWER(?1), 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-')`, raw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if tk, err := s.oneIssueByRef(ctx, raw, `
		SELECT DISTINCT `+issueColumnsAliased+` FROM issues t JOIN external_refs r ON r.issue_id = t.id
		WHERE r.external_id != '' AND SUBSTR(LOWER(?1), 1, LENGTH(r.external_id) + 1) = LOWER(r.external_id) || '-'
		  AND LENGTH(r.external_id) = (SELECT MAX(LENGTH(external_id)) FROM external_refs
		      WHERE external_id != '' AND SUBSTR(LOWER(?1), 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-')`, raw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	// 5. SID with a stale slug.
	if !isSID {
		return store.Issue{}, store.ErrNotFound
	}
	return s.oneIssueByRef(ctx, raw, `SELECT `+issueColumns+` FROM issues WHERE sid = ?`, base)
}

// oneIssueByRef runs an issue query for GetIssueByRef: the single issue it returns,
// ErrNotFound for none, or ErrAmbiguousRef when ref names more than one issue.
func (s *SQLiteStore) oneIssueByRef(ctx context.Context, ref, query string, args ...any) (store.Issue, error) {
	rows, err := s.query(ctx, query+` LIMIT 2`, args...)
	if err != nil {
		return store.Issue{}, err
	}
	defer rows.Close()
	var found []store.Issue
	for rows.Next() {
		tk, err := scanIssue(rows)
		if err != nil {
			return store.Issue{}, err
		}
		found = append(found, tk)
	}
	if err := rows.Err(); err != nil {
		return store.Issue{}, err
	}
	switch len(found) {
	case 0:
		return store.Issue{}, store.ErrNotFound
	case 1:
		return found[0], nil
	}
	return store.Issue{}, fmt.Errorf("%w: %q names more than one issue (external IDs are unique per project only); use the issue's Syre ID", ids.ErrAmbiguousRef, ref)
}
