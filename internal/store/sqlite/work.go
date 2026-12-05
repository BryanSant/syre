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
	"github.com/BryanSant/syre/internal/store"
)

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func parseOptTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE")
}

// isExternalIDConflict reports a violation of idx_tickets_project_external_id (an issue's
// external_id is unique per project, case-insensitively).
func isExternalIDConflict(err error) bool {
	return isUniqueConstraint(err) && strings.Contains(err.Error(), "idx_tickets_project_external_id")
}

// EnsureDefaultProject guarantees that the built-in Ad-hoc (default) project always exists.
func (s *SQLiteStore) EnsureDefaultProject(ctx context.Context) error {
	now := formatTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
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

const projectColumns = `id, sid, name, is_default, headline, headline_at, verify_cmd, autonomy_json, autopilot, autopilot_paused, delivery_mode, merge_style, max_concurrent, container_image, containerfile, branch_template, dispatch_unit, epic_affinity, routing_policy_json, recovery_policy_json, created_at`

func nullableBoolToSQL(b *bool) any {
	if b == nil {
		return nil
	}
	return boolToInt(*b)
}

func scanProject(scanner interface{ Scan(...any) error }) (store.Project, error) {
	var (
		p                 store.Project
		isDef             int
		headlineAt        sql.NullString
		autonomyJSON      string
		autopilot         int
		autopilotPaused   int
		epicAffinity       sql.NullInt64
		routingPolicyJSON  string
		recoveryPolicyJSON string
		createdAt          string
	)
	if err := scanner.Scan(
		&p.ID, &p.SID, &p.Name, &isDef, &p.Headline, &headlineAt,
		&p.VerifyCmd, &autonomyJSON, &autopilot, &autopilotPaused, &p.DeliveryMode, &p.MergeStyle, &p.MaxConcurrent, &p.ContainerImage, &p.Containerfile, &p.BranchTemplate, &p.DispatchUnit, &epicAffinity, &routingPolicyJSON, &recoveryPolicyJSON, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Project{}, store.ErrNotFound
		}
		return store.Project{}, err
	}
	p.IsDefault = isDef != 0
	p.HeadlineAt = parseOptTime(headlineAt)
	p.Autonomy = unmarshalAutonomy(autonomyJSON)
	p.Autopilot = autopilot != 0
	p.AutopilotPaused = autopilotPaused != 0
	if epicAffinity.Valid {
		v := epicAffinity.Int64 != 0
		p.EpicAffinity = &v
	}
	p.RoutingPolicy = unmarshalRoutingPolicy(routingPolicyJSON)
	p.RecoveryPolicy = unmarshalRecoveryPolicy(recoveryPolicyJSON)
	p.CreatedAt = parseTime(createdAt)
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
		return fmt.Errorf("%w: %v", store.ErrInvalidWork, err)
	}
	if err := store.ValidateRecoveryPolicy(p.RecoveryPolicy); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalidWork, err)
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
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO projects (id, sid, name, is_default, verify_cmd, autonomy_json, autopilot, autopilot_paused, delivery_mode, merge_style, max_concurrent, container_image, containerfile, branch_template, dispatch_unit, epic_affinity, routing_policy_json, recovery_policy_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.SID, p.Name, boolToInt(p.IsDefault), p.VerifyCmd, autonomyJSON, boolToInt(p.Autopilot), boolToInt(p.AutopilotPaused), p.DeliveryMode, p.MergeStyle, p.MaxConcurrent, p.ContainerImage, p.Containerfile, p.BranchTemplate, p.DispatchUnit, nullableBoolToSQL(p.EpicAffinity), routingPolicyJSON, recoveryPolicyJSON, formatTime(p.CreatedAt))
	if isUniqueConstraint(err) {
		return fmt.Errorf("%w: project %q already exists", store.ErrDuplicate, p.Name)
	}
	return err
}

func (s *SQLiteStore) GetProject(ctx context.Context, id string) (store.Project, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = ?`, id)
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
		return fmt.Errorf("%w: %v", store.ErrInvalidWork, err)
	}
	if err := store.ValidateRecoveryPolicy(p.RecoveryPolicy); err != nil {
		return fmt.Errorf("%w: %v", store.ErrInvalidWork, err)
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
		SET name = ?, verify_cmd = ?, autonomy_json = ?, autopilot = ?, autopilot_paused = ?, delivery_mode = ?, merge_style = ?, max_concurrent = ?, container_image = ?, containerfile = ?, branch_template = ?, dispatch_unit = ?, epic_affinity = ?, routing_policy_json = ?, recovery_policy_json = ?
		WHERE id = ?
	`, p.Name, p.VerifyCmd, autonomyJSON, boolToInt(p.Autopilot), boolToInt(p.AutopilotPaused), p.DeliveryMode, p.MergeStyle, p.MaxConcurrent, p.ContainerImage, p.Containerfile, p.BranchTemplate, p.DispatchUnit, nullableBoolToSQL(p.EpicAffinity), routingPolicyJSON, recoveryPolicyJSON, p.ID)
	if isUniqueConstraint(err) {
		return fmt.Errorf("%w: project %q already exists", store.ErrDuplicate, p.Name)
	}
	return err
}

// SetProjectHeadline sets (or clears) a project's headline.
func (s *SQLiteStore) SetProjectHeadline(ctx context.Context, id, headline string, at time.Time) error {
	var atVal any
	if headline != "" {
		atVal = formatTime(at.UTC())
	}
	return s.execOne(ctx, `UPDATE projects SET headline = ?, headline_at = ? WHERE id = ?`, headline, atVal, id)
}

// UpdateProjectDelivery updates a project's delivery mode and merge style overrides.
func (s *SQLiteStore) UpdateProjectDelivery(ctx context.Context, id, deliveryMode, mergeStyle string) error {
	return s.execOne(ctx, `UPDATE projects SET delivery_mode = ?, merge_style = ? WHERE id = ?`, deliveryMode, mergeStyle, id)
}

func (s *SQLiteStore) ListProjects(ctx context.Context) ([]store.Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectColumns+` FROM projects ORDER BY is_default DESC, created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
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
	if rows, err := tx.QueryContext(ctx, `SELECT repo_id FROM project_repos WHERE project_id = ?`, id); err == nil {
		for rows.Next() {
			var rid string
			if err := rows.Scan(&rid); err == nil {
				candidateRepoIDs = append(candidateRepoIDs, rid)
			}
		}
		_ = rows.Close()
	} else {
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

const repoColumns = `r.id, r.sid, r.name, r.remote_url, r.default_branch, r.verify_cmd, r.delivery_mode, r.merge_style, r.created_at`

func scanRepo(scanner interface{ Scan(...any) error }) (store.Repo, error) {
	var (
		r         store.Repo
		createdAt string
	)
	if err := scanner.Scan(
		&r.ID, &r.SID, &r.Name, &r.RemoteURL,
		&r.DefaultBranch, &r.VerifyCmd, &r.DeliveryMode, &r.MergeStyle, &createdAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Repo{}, store.ErrNotFound
		}
		return store.Repo{}, err
	}
	r.CreatedAt = parseTime(createdAt)
	return r, nil
}

func (s *SQLiteStore) loadRepoProjects(ctx context.Context, repoID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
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
	rows, err := s.db.QueryContext(ctx, `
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

func (s *SQLiteStore) CreateRepo(ctx context.Context, r store.Repo) error {
	r.RemoteURL = strings.TrimSpace(r.RemoteURL)
	if r.RemoteURL == "" {
		return fmt.Errorf("%w: remote_url is required", store.ErrInvalidWork)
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
	if existing, err := s.GetRepoByRemoteURL(ctx, r.RemoteURL); err == nil {
		now := formatTime(r.CreatedAt)
		added := 0
		for _, pid := range projectIDs {
			if existing.HasProject(pid) {
				continue
			}
			if _, err := s.db.ExecContext(ctx, `
				INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
				VALUES (?, ?, ?)
			`, pid, existing.ID, now); err != nil {
				return err
			}
			added++
		}
		if added == 0 {
			return fmt.Errorf("%w: repo %q already registered in project", store.ErrDuplicate, r.RemoteURL)
		}
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	if err := s.assignIDs(ctx, ids.Repo, &r.ID, &r.SID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := formatTime(r.CreatedAt)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO repos (id, sid, name, remote_url, default_branch, verify_cmd, delivery_mode, merge_style, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.SID, r.Name, r.RemoteURL, r.DefaultBranch, r.VerifyCmd, r.DeliveryMode, r.MergeStyle, now); err != nil {
		if isUniqueConstraint(err) {
			return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, r.RemoteURL)
		}
		return err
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

func (s *SQLiteStore) GetRepo(ctx context.Context, id string) (store.Repo, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM repos r WHERE r.id = ?`, id)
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
	want := gitutil.NormalizeRemoteURL(remoteURL)
	if want == "" {
		return store.Repo{}, store.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+repoColumns+` FROM repos r ORDER BY r.created_at ASC`)
	if err != nil {
		return store.Repo{}, err
	}
	var matched *store.Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			_ = rows.Close()
			return store.Repo{}, err
		}
		if gitutil.NormalizeRemoteURL(r.RemoteURL) == want {
			matched = &r
			break
		}
	}
	if err := rows.Close(); err != nil {
		return store.Repo{}, err
	}
	if matched == nil {
		return store.Repo{}, store.ErrNotFound
	}
	pids, err := s.loadRepoProjects(ctx, matched.ID)
	if err != nil {
		return store.Repo{}, err
	}
	matched.ProjectIDs = pids
	return *matched, nil
}

func (s *SQLiteStore) UpdateRepo(ctx context.Context, r store.Repo) error {
	r.RemoteURL = strings.TrimSpace(r.RemoteURL)
	if r.RemoteURL == "" {
		return fmt.Errorf("%w: remote_url is required", store.ErrInvalidWork)
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return fmt.Errorf("%w: repo name is required", store.ErrInvalidWork)
	}
	if other, err := s.GetRepoByRemoteURL(ctx, r.RemoteURL); err == nil && other.ID != r.ID {
		return fmt.Errorf("%w: repo %q already registered", store.ErrDuplicate, r.RemoteURL)
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	err := s.execOne(ctx, `
		UPDATE repos
		SET name = ?, remote_url = ?, default_branch = ?, verify_cmd = ?, delivery_mode = ?, merge_style = ?
		WHERE id = ?
	`, r.Name, r.RemoteURL, r.DefaultBranch, r.VerifyCmd, r.DeliveryMode, r.MergeStyle, r.ID)
	if isUniqueConstraint(err) {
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
	err := s.execOne(ctx, `UPDATE repos SET delivery_mode = ?, merge_style = ?, remote_url = ? WHERE id = ?`, deliveryMode, mergeStyle, remoteURL, id)
	if isUniqueConstraint(err) {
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
		rows, err = s.db.QueryContext(ctx, `
			SELECT `+repoColumns+`
			FROM repos r
			JOIN project_repos pr ON pr.repo_id = r.id
			WHERE pr.project_id = ?
			ORDER BY pr.created_at ASC, r.created_at ASC
		`, projectID)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+repoColumns+` FROM repos r ORDER BY r.created_at ASC`)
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
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, projectID).Scan(&ok); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM repos WHERE id = ?`, repoID).Scan(&ok); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
		VALUES (?, ?, ?)
	`, projectID, repoID, formatTime(time.Now().UTC()))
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
		DELETE FROM ticket_repo_bindings
		WHERE repo_id = ? AND ticket_id IN (SELECT id FROM tickets WHERE project_id = ?)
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

// --- Tickets ---

// primaryRefColumn selects a ticket's primary external ref (SYR-0Q9FS) as
// "tracker<US>external_id<US>url" ("" when it has none): the most recently synced, then by
// tracker and ID. tbl is how the query names the tickets table.
func primaryRefColumn(tbl string) string {
	return `COALESCE((SELECT r.tracker || char(31) || r.external_id || char(31) || r.url FROM external_refs r
		WHERE r.ticket_id = ` + tbl + `.id ORDER BY r.synced_at DESC, r.tracker ASC, r.external_id ASC LIMIT 1), '')`
}

var ticketColumns = `id, sid, slug, external_id, project_id, parent_id, kind, title, body, acceptance_json, labels_json, priority, status, assignee, orphan_policy, hints_json, steering_note, queue_rank, verify_cmd, autonomy_json, attempt, lease_holder_type, lease_actor, lease_session_id, lease_worker_id, lease_task_id, lease_expires_at, lease_heartbeat_at, created_at, updated_at, ` + primaryRefColumn("tickets")

var ticketColumnsAliased = `t.id, t.sid, t.slug, t.external_id, t.project_id, t.parent_id, t.kind, t.title, t.body, t.acceptance_json, t.labels_json, t.priority, t.status, t.assignee, t.orphan_policy, t.hints_json, t.steering_note, t.queue_rank, t.verify_cmd, t.autonomy_json, t.attempt, t.lease_holder_type, t.lease_actor, t.lease_session_id, t.lease_worker_id, t.lease_task_id, t.lease_expires_at, t.lease_heartbeat_at, t.created_at, t.updated_at, ` + primaryRefColumn("t")

func scanTicket(scanner interface{ Scan(...any) error }) (store.Ticket, error) {
	var (
		t                store.Ticket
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
		createdAt        string
		updatedAt        string
		primaryRef       string
	)
	if err := scanner.Scan(
		&t.ID, &t.SID, &t.Slug, &t.ExternalID, &t.ProjectID, &parentID, &t.Kind, &t.Title, &t.Body,
		&acceptanceJSON, &labelsJSON, &t.Priority, &t.Status, &t.Assignee, &t.OrphanPolicy,
		&hintsJSON, &t.SteeringNote, &t.QueueRank, &t.VerifyCmd, &autonomyJSON, &t.Attempt,
		&leaseHolderType, &leaseActor, &leaseSessionID, &leaseWorkerID, &leaseTaskID, &leaseExpiresAt, &leaseHeartbeatAt,
		&createdAt, &updatedAt, &primaryRef,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Ticket{}, store.ErrNotFound
		}
		return store.Ticket{}, err
	}
	t.ParentID = parentID.String
	if parts := strings.SplitN(primaryRef, "\x1f", 3); len(parts) == 3 && parts[1] != "" {
		t.Ref = &store.ExternalRef{TicketID: t.ID, Tracker: parts[0], ExternalID: parts[1], URL: parts[2]}
	}
	t.DisplayID = store.TicketDisplayID(t)
	if t.OrphanPolicy == "" {
		t.OrphanPolicy = store.TicketOrphanPolicyRequeue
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
		lease := &store.TicketLease{
			HolderType:  leaseHolderType,
			Actor:       leaseActor,
			SessionID:   leaseSessionID,
			WorkerID:    leaseWorkerID,
			TaskID:      leaseTaskID,
			HeartbeatAt: parseOptTime(leaseHeartbeatAt),
		}
		if exp := parseOptTime(leaseExpiresAt); exp != nil {
			lease.ExpiresAt = *exp
		}
		t.Lease = lease
	}
	t.CreatedAt = parseTime(createdAt)
	t.UpdatedAt = parseTime(updatedAt)
	return t, nil
}

func (s *SQLiteStore) validateParentInTx(ctx context.Context, tx *sql.Tx, ticketID, projectID, childKind, parentID string) error {
	if parentID == "" {
		return nil
	}
	if ticketID != "" && parentID == ticketID {
		return fmt.Errorf("%w: ticket cannot be its own parent", store.ErrCycle)
	}
	var parentProject, parentKind string
	err := tx.QueryRowContext(ctx, `SELECT project_id, kind FROM tickets WHERE id = ?`, parentID).Scan(&parentProject, &parentKind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: parent ticket %s not found", store.ErrInvalidWork, parentID)
	}
	if err != nil {
		return err
	}
	if parentProject != projectID {
		return fmt.Errorf("%w: parent ticket belongs to a different project", store.ErrInvalidWork)
	}
	if err := store.ValidateTicketHierarchy(childKind, parentKind); err != nil {
		return err
	}
	if ticketID != "" {
		// Ensure parentID is not a descendant of ticketID (no parent cycle).
		var hit int
		err := tx.QueryRowContext(ctx, `
			WITH RECURSIVE anc(id) AS (
				SELECT parent_id FROM tickets WHERE id = ? AND parent_id IS NOT NULL
				UNION
				SELECT t.parent_id FROM tickets t JOIN anc a ON t.id = a.id WHERE t.parent_id IS NOT NULL
			)
			SELECT 1 FROM anc WHERE id = ? LIMIT 1
		`, parentID, ticketID).Scan(&hit)
		if err == nil {
			return fmt.Errorf("%w: parent %s is a descendant of %s", store.ErrCycle, parentID, ticketID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) CreateTicket(ctx context.Context, t store.Ticket) (store.Ticket, error) {
	if err := store.NormalizeAndValidateTicket(&t); err != nil {
		return store.Ticket{}, err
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
	if err := s.assignIDs(ctx, ids.Ticket, &t.ID, &t.SID); err != nil {
		return store.Ticket{}, err
	}
	acceptanceJSON, err := json.Marshal(t.Acceptance)
	if err != nil {
		return store.Ticket{}, err
	}
	labelsJSON, err := json.Marshal(t.Labels)
	if err != nil {
		return store.Ticket{}, err
	}
	hintsJSON, err := json.Marshal(t.Hints)
	if err != nil {
		return store.Ticket{}, err
	}
	autonomyJSON, err := marshalAutonomy(t.Autonomy)
	if err != nil {
		return store.Ticket{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Ticket{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var projExists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, t.ProjectID).Scan(&projExists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.Ticket{}, fmt.Errorf("%w: project %s not found", store.ErrNotFound, t.ProjectID)
		}
		return store.Ticket{}, err
	}
	if err := s.validateParentInTx(ctx, tx, t.ID, t.ProjectID, t.Kind, t.ParentID); err != nil {
		return store.Ticket{}, err
	}
	var parentVal any
	if t.ParentID != "" {
		parentVal = t.ParentID
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tickets (
			id, sid, slug, external_id, project_id, parent_id, kind, title, body,
			acceptance_json, labels_json, priority, status, assignee, orphan_policy,
			hints_json, steering_note, queue_rank, verify_cmd, autonomy_json, attempt, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.SID, t.Slug, t.ExternalID, t.ProjectID, parentVal, t.Kind, t.Title, t.Body,
		string(acceptanceJSON), string(labelsJSON), t.Priority, t.Status, t.Assignee, t.OrphanPolicy,
		string(hintsJSON), t.SteeringNote, t.QueueRank, t.VerifyCmd, autonomyJSON, t.Attempt, formatTime(t.CreatedAt), formatTime(t.UpdatedAt)); err != nil {
		if isExternalIDConflict(err) {
			return store.Ticket{}, fmt.Errorf("%w: external_id %q already exists in project", store.ErrDuplicate, t.ExternalID)
		}
		return store.Ticket{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Ticket{}, err
	}
	t.DisplayID = store.TicketDisplayID(t)
	return t, nil
}

func (s *SQLiteStore) GetTicket(ctx context.Context, id string) (store.Ticket, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+ticketColumns+` FROM tickets WHERE id = ?`, id)
	return scanTicket(row)
}

func (s *SQLiteStore) UpdateTicket(ctx context.Context, t store.Ticket) (store.Ticket, error) {
	if err := store.NormalizeAndValidateTicket(&t); err != nil {
		return store.Ticket{}, err
	}
	acceptanceJSON, err := json.Marshal(t.Acceptance)
	if err != nil {
		return store.Ticket{}, err
	}
	labelsJSON, err := json.Marshal(t.Labels)
	if err != nil {
		return store.Ticket{}, err
	}
	hintsJSON, err := json.Marshal(t.Hints)
	if err != nil {
		return store.Ticket{}, err
	}
	autonomyJSON, err := marshalAutonomy(t.Autonomy)
	if err != nil {
		return store.Ticket{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Ticket{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curProject, curKind, curSID, curCreated string
		curParentID                             sql.NullString
	)
	err = tx.QueryRowContext(ctx, `SELECT sid, project_id, parent_id, kind, created_at FROM tickets WHERE id = ?`, t.ID).Scan(&curSID, &curProject, &curParentID, &curKind, &curCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Ticket{}, store.ErrNotFound
	}
	if err != nil {
		return store.Ticket{}, err
	}
	if t.ProjectID == "" {
		t.ProjectID = curProject
	}
	moving := t.ProjectID != curProject
	if moving {
		var projExists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, t.ProjectID).Scan(&projExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.Ticket{}, fmt.Errorf("%w: project %s not found", store.ErrNotFound, t.ProjectID)
			}
			return store.Ticket{}, err
		}
		// If the caller moved the ticket without explicitly reparenting it, detach from the
		// old project's parent so it becomes a root in the destination project.
		if t.ParentID != "" && t.ParentID == curParentID.String {
			t.ParentID = ""
		}
	}
	if err := s.validateParentInTx(ctx, tx, t.ID, t.ProjectID, t.Kind, t.ParentID); err != nil {
		return store.Ticket{}, err
	}
	if t.Kind != curKind {
		// Validate that existing children remain valid under the new kind.
		rows, err := tx.QueryContext(ctx, `SELECT kind FROM tickets WHERE parent_id = ?`, t.ID)
		if err != nil {
			return store.Ticket{}, err
		}
		var childKinds []string
		for rows.Next() {
			var ck string
			if err := rows.Scan(&ck); err != nil {
				_ = rows.Close()
				return store.Ticket{}, err
			}
			childKinds = append(childKinds, ck)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return store.Ticket{}, err
		}
		for _, ck := range childKinds {
			if err := store.ValidateTicketHierarchy(ck, t.Kind); err != nil {
				return store.Ticket{}, err
			}
		}
	}

	now := time.Now().UTC()
	nowStr := formatTime(now)
	t.SID = curSID
	t.CreatedAt = parseTime(curCreated)
	t.UpdatedAt = now
	var parentVal any
	if t.ParentID != "" {
		parentVal = t.ParentID
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tickets
		SET slug = ?, external_id = ?, project_id = ?, parent_id = ?, kind = ?, title = ?, body = ?,
		    acceptance_json = ?, labels_json = ?, priority = ?, status = ?, assignee = ?, orphan_policy = ?,
		    hints_json = ?, steering_note = ?, queue_rank = ?, verify_cmd = ?, autonomy_json = ?, attempt = ?, updated_at = ?
		WHERE id = ?
	`, t.Slug, t.ExternalID, t.ProjectID, parentVal, t.Kind, t.Title, t.Body,
		string(acceptanceJSON), string(labelsJSON), t.Priority, t.Status, t.Assignee, t.OrphanPolicy,
		string(hintsJSON), t.SteeringNote, t.QueueRank, t.VerifyCmd, autonomyJSON, t.Attempt, nowStr, t.ID); err != nil {
		if isExternalIDConflict(err) {
			return store.Ticket{}, fmt.Errorf("%w: external_id %q already exists in project", store.ErrDuplicate, t.ExternalID)
		}
		return store.Ticket{}, err
	}
	if moving {
		// Move the entire descendant subtree together and drop repo bindings that do not
		// belong to the destination project.
		if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE subtree(id) AS (
				SELECT id FROM tickets WHERE id = ?
				UNION ALL
				SELECT c.id FROM tickets c JOIN subtree s ON c.parent_id = s.id
			)
			UPDATE tickets
			SET project_id = ?, updated_at = ?
			WHERE id IN (SELECT id FROM subtree WHERE id != ?)
		`, t.ID, t.ProjectID, nowStr, t.ID); err != nil {
			if isExternalIDConflict(err) {
				return store.Ticket{}, fmt.Errorf("%w: a child issue's external_id already exists in the destination project", store.ErrDuplicate)
			}
			return store.Ticket{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE subtree(id) AS (
				SELECT id FROM tickets WHERE id = ?
				UNION ALL
				SELECT c.id FROM tickets c JOIN subtree s ON c.parent_id = s.id
			)
			DELETE FROM ticket_repo_bindings
			WHERE ticket_id IN (SELECT id FROM subtree)
			  AND repo_id NOT IN (SELECT repo_id FROM project_repos WHERE project_id = ?)
		`, t.ID, t.ProjectID); err != nil {
			return store.Ticket{}, err
		}
	}
	updated, err := scanTicket(tx.QueryRowContext(ctx, `SELECT `+ticketColumns+` FROM tickets WHERE id = ?`, t.ID))
	if err != nil {
		return store.Ticket{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Ticket{}, err
	}
	return updated, nil
}

func (s *SQLiteStore) ListTickets(ctx context.Context, f store.TicketFilter) ([]store.Ticket, error) {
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

	q := `SELECT ` + ticketColumns + ` FROM tickets`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY priority ASC, created_at ASC"
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Ticket{}
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteTicket(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET ticket_id = '' WHERE ticket_id = ?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM tickets WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return tx.Commit()
}

// --- Ticket Edges (blocked_by DAG with cycle rejection) ---

func (s *SQLiteStore) AddTicketEdge(ctx context.Context, ticketID, blockedByID string) error {
	if ticketID == "" || blockedByID == "" {
		return fmt.Errorf("%w: ticket_id and blocked_by_id are required", store.ErrInvalidWork)
	}
	if ticketID == blockedByID {
		return fmt.Errorf("%w: ticket cannot block itself", store.ErrCycle)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM tickets WHERE id IN (?, ?)`, ticketID, blockedByID).Scan(&count); err != nil {
		return err
	}
	if count != 2 {
		return store.ErrNotFound
	}

	// Reject cycles: if blockedByID already transitively depends on ticketID, adding
	// ticketID -> blockedByID would close a cycle.
	var hit int
	err = tx.QueryRowContext(ctx, `
		WITH RECURSIVE reach(id) AS (
			SELECT blocked_by_id FROM ticket_edges WHERE ticket_id = ?
			UNION
			SELECT e.blocked_by_id FROM ticket_edges e JOIN reach r ON e.ticket_id = r.id
		)
		SELECT 1 FROM reach WHERE id = ? LIMIT 1
	`, blockedByID, ticketID).Scan(&hit)
	if err == nil {
		return fmt.Errorf("%w: adding edge %s blocked_by %s creates a cycle", store.ErrCycle, ticketID, blockedByID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO ticket_edges (ticket_id, blocked_by_id, created_at)
		VALUES (?, ?, ?)
	`, ticketID, blockedByID, formatTime(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) RemoveTicketEdge(ctx context.Context, ticketID, blockedByID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ticket_edges WHERE ticket_id = ? AND blocked_by_id = ?`, ticketID, blockedByID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func scanTicketEdges(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]store.TicketEdge, error) {
	out := []store.TicketEdge{}
	for rows.Next() {
		var e store.TicketEdge
		var createdAt string
		if err := rows.Scan(&e.TicketID, &e.BlockedByID, &createdAt); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTime(createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ListTicketEdgesByProject(ctx context.Context, projectID string) ([]store.TicketEdge, error) {
	q := `
		SELECT e.ticket_id, e.blocked_by_id, e.created_at
		FROM ticket_edges e
		JOIN tickets t ON t.id = e.ticket_id`
	var args []any
	if projectID != "" {
		q += ` WHERE t.project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY e.created_at ASC, e.ticket_id ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTicketEdges(rows)
}

func (s *SQLiteStore) ListLatestDigestJSON(ctx context.Context) ([]store.TicketDigestRaw, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.ticket_id, t.digest_json
		FROM tasks t
		WHERE t.ticket_id != '' AND t.digest_json != ''
		  AND t.id = (
			SELECT t2.id FROM tasks t2
			WHERE t2.ticket_id = t.ticket_id AND t2.digest_json != ''
			ORDER BY COALESCE(t2.completed_at, t2.started_at, t2.created_at) DESC, t2.id DESC
			LIMIT 1
		  )
		ORDER BY t.ticket_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.TicketDigestRaw{}
	for rows.Next() {
		var d store.TicketDigestRaw
		if err := rows.Scan(&d.TicketID, &d.DigestJSON); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) LatestDigestJSON(ctx context.Context, ticketID string) (string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT digest_json FROM tasks
		WHERE ticket_id = ? AND digest_json != ''
		ORDER BY COALESCE(completed_at, started_at, created_at) DESC, id DESC
		LIMIT 1
	`, ticketID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return raw, nil
}

func (s *SQLiteStore) ListTicketEdges(ctx context.Context, ticketID string) ([]store.TicketEdge, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ticket_id, blocked_by_id, created_at
		FROM ticket_edges WHERE ticket_id = ? ORDER BY created_at ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTicketEdges(rows)
}

func (s *SQLiteStore) ListTicketBlocking(ctx context.Context, blockedByID string) ([]store.TicketEdge, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ticket_id, blocked_by_id, created_at
		FROM ticket_edges WHERE blocked_by_id = ? ORDER BY created_at ASC
	`, blockedByID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTicketEdges(rows)
}

// --- Ticket Repo Bindings ---

func (s *SQLiteStore) PutTicketRepoBinding(ctx context.Context, b store.TicketRepoBinding) error {
	if b.TicketID == "" || b.RepoID == "" {
		return fmt.Errorf("%w: ticket_id and repo_id are required", store.ErrInvalidWork)
	}
	var ticketProj string
	if err := s.db.QueryRowContext(ctx, `SELECT project_id FROM tickets WHERE id = ?`, b.TicketID).Scan(&ticketProj); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM repos WHERE id = ?`, b.RepoID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	var linked int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM project_repos WHERE project_id = ? AND repo_id = ?`, ticketProj, b.RepoID).Scan(&linked); err != nil {
		return err
	}
	if linked == 0 {
		return fmt.Errorf("%w: repo belongs to a different project than ticket", store.ErrInvalidWork)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ticket_repo_bindings (ticket_id, repo_id, base_branch, target_branch)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ticket_id, repo_id) DO UPDATE SET
			base_branch = excluded.base_branch,
			target_branch = excluded.target_branch
	`, b.TicketID, b.RepoID, strings.TrimSpace(b.BaseBranch), strings.TrimSpace(b.TargetBranch))
	return err
}

func (s *SQLiteStore) RemoveTicketRepoBinding(ctx context.Context, ticketID, repoID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ticket_repo_bindings WHERE ticket_id = ? AND repo_id = ?`, ticketID, repoID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) ListTicketRepoBindings(ctx context.Context, ticketID string) ([]store.TicketRepoBinding, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ticket_id, repo_id, base_branch, target_branch
		FROM ticket_repo_bindings WHERE ticket_id = ? ORDER BY repo_id ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.TicketRepoBinding{}
	for rows.Next() {
		var b store.TicketRepoBinding
		if err := rows.Scan(&b.TicketID, &b.RepoID, &b.BaseBranch, &b.TargetBranch); err != nil {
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
	if ref.TicketID == "" || ref.Tracker == "" || ref.ExternalID == "" {
		return fmt.Errorf("%w: ticket_id, tracker, and external_id are required", store.ErrInvalidWork)
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tickets WHERE id = ?`, ref.TicketID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO external_refs (ticket_id, tracker, external_id, url, version, synced_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(ticket_id, tracker, external_id) DO UPDATE SET
			url = excluded.url,
			version = excluded.version,
			synced_at = excluded.synced_at
	`, ref.TicketID, ref.Tracker, ref.ExternalID, strings.TrimSpace(ref.URL), strings.TrimSpace(ref.Version), syncedAt(ref.SyncedAt))
	return err
}

func (s *SQLiteStore) RemoveExternalRef(ctx context.Context, ticketID, tracker, externalID string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM external_refs WHERE ticket_id = ? AND tracker = ? AND external_id = ?
	`, ticketID, strings.TrimSpace(tracker), strings.TrimSpace(externalID))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) ListExternalRefs(ctx context.Context, ticketID string) ([]store.ExternalRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ticket_id, tracker, external_id, url, version, synced_at
		FROM external_refs WHERE ticket_id = ? ORDER BY tracker ASC, external_id ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	return scanExternalRefs(rows)
}

// --- Computed Rollups (never stored) ---

// GetTicketRollup computes done/total, running, and blocked counts across all non-container
// descendant tickets of id (an initiative or epic).
func (s *SQLiteStore) GetTicketRollup(ctx context.Context, id string) (store.TicketRollup, error) {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tickets WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.TicketRollup{}, store.ErrNotFound
		}
		return store.TicketRollup{}, err
	}
	var r store.TicketRollup
	r.TicketID = id
	err := s.db.QueryRowContext(ctx, `
		WITH RECURSIVE desc_tickets(id, kind, status) AS (
			SELECT id, kind, status FROM tickets WHERE parent_id = ?
			UNION ALL
			SELECT t.id, t.kind, t.status FROM tickets t JOIN desc_tickets d ON t.parent_id = d.id
		)
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'done' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE
				WHEN status = 'awaiting_decision' THEN 1
				WHEN status NOT IN ('done', 'failed', 'canceled') AND EXISTS (
					SELECT 1 FROM ticket_edges e
					JOIN tickets b ON b.id = e.blocked_by_id
					WHERE e.ticket_id = desc_tickets.id AND b.status != 'done'
				) THEN 1
				ELSE 0
			END), 0)
		FROM desc_tickets
		WHERE kind NOT IN ('initiative', 'epic')
	`, id).Scan(&r.Total, &r.Done, &r.Running, &r.Blocked)
	return r, err
}

// --- Ticket Comments ---

func (s *SQLiteStore) CreateTicketComment(ctx context.Context, c store.TicketComment) (store.TicketComment, error) {
	c.TicketID = strings.TrimSpace(c.TicketID)
	c.Author = strings.TrimSpace(c.Author)
	c.SessionID = strings.TrimSpace(c.SessionID)
	c.Supersedes = strings.TrimSpace(c.Supersedes)
	c.Body = strings.TrimSpace(c.Body)
	c.Kind = strings.ToLower(strings.TrimSpace(c.Kind))
	if c.Kind == "" {
		c.Kind = store.CommentKindNote
	}
	if !store.ValidCommentKind(c.Kind) {
		return store.TicketComment{}, fmt.Errorf("%w: unknown comment kind %q", store.ErrInvalidWork, c.Kind)
	}
	if c.TicketID == "" {
		return store.TicketComment{}, fmt.Errorf("%w: ticket_id is required", store.ErrInvalidWork)
	}
	if c.Body == "" {
		return store.TicketComment{}, fmt.Errorf("%w: comment body is required", store.ErrInvalidWork)
	}
	maxChars := store.MaxTypedCommentChars
	if c.Kind == store.CommentKindProgress {
		maxChars = store.MaxTicketCommentChars
	}
	if len([]rune(c.Body)) > maxChars {
		return store.TicketComment{}, fmt.Errorf("%w: comment body exceeds %d characters", store.ErrInvalidWork, maxChars)
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tickets WHERE id = ?`, c.TicketID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.TicketComment{}, store.ErrNotFound
		}
		return store.TicketComment{}, err
	}
	if c.ID == "" {
		c.ID = ids.UUID()
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO ticket_comments (id, ticket_id, kind, author, session_id, supersedes, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, c.ID, c.TicketID, c.Kind, c.Author, c.SessionID, c.Supersedes, c.Body, formatTime(c.CreatedAt)); err != nil {
		return store.TicketComment{}, err
	}
	return c, nil
}

func (s *SQLiteStore) ListTicketComments(ctx context.Context, ticketID string) ([]store.TicketComment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ticket_id, kind, author, session_id, supersedes, body, created_at
		FROM ticket_comments
		WHERE ticket_id = ?
		ORDER BY created_at ASC, id ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.TicketComment{}
	for rows.Next() {
		var c store.TicketComment
		var createdAt string
		if err := rows.Scan(&c.ID, &c.TicketID, &c.Kind, &c.Author, &c.SessionID, &c.Supersedes, &c.Body, &createdAt); err != nil {
			return nil, err
		}
		if c.Kind == "" {
			c.Kind = store.CommentKindNote
		}
		c.CreatedAt = parseTime(createdAt)
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Ticket Events (append-only audit log) ---

func (s *SQLiteStore) AppendTicketEvent(ctx context.Context, ev store.TicketEvent) (store.TicketEvent, error) {
	ev.TicketID = strings.TrimSpace(ev.TicketID)
	ev.Actor = strings.TrimSpace(ev.Actor)
	ev.SessionID = strings.TrimSpace(ev.SessionID)
	ev.Kind = strings.TrimSpace(ev.Kind)
	if ev.TicketID == "" || ev.Kind == "" {
		return store.TicketEvent{}, fmt.Errorf("%w: ticket_id and kind are required", store.ErrInvalidWork)
	}
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO ticket_events (ticket_id, actor, session_id, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, ev.TicketID, ev.Actor, ev.SessionID, ev.Kind, ev.PayloadJSON, formatTime(ev.CreatedAt))
	if err != nil {
		return store.TicketEvent{}, err
	}
	ev.Seq, _ = res.LastInsertId()
	return ev, nil
}

func (s *SQLiteStore) ListTicketEvents(ctx context.Context, ticketID string, afterSeq int64, limit int) ([]store.TicketEvent, error) {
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
	if strings.TrimSpace(ticketID) != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, ticket_id, actor, session_id, kind, payload_json, created_at
			FROM ticket_events
			WHERE ticket_id = ? AND seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, ticketID, afterSeq, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, ticket_id, actor, session_id, kind, payload_json, created_at
			FROM ticket_events
			WHERE seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, afterSeq, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.TicketEvent{}
	for rows.Next() {
		var ev store.TicketEvent
		var createdAt string
		if err := rows.Scan(&ev.Seq, &ev.TicketID, &ev.Actor, &ev.SessionID, &ev.Kind, &ev.PayloadJSON, &createdAt); err != nil {
			return nil, err
		}
		ev.CreatedAt = parseTime(createdAt)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// GetTicketByRef looks up a ticket by, in order: UUID or exact SID (any case); exact
// external ID (the ticket's own, then a synced external ref's; case-insensitive); SID with
// its current slug; external ID with a trailing "-<slug>" (the longest matching external
// ID wins; the slug may be stale); SID with a stale slug. External IDs are unique per project only, so an
// external ID that names tickets in more than one project is ErrInvalidWork (ambiguous).
func (s *SQLiteStore) GetTicketByRef(ctx context.Context, ref string) (store.Ticket, error) {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return store.Ticket{}, store.ErrNotFound
	}
	lowRaw := strings.ToLower(raw)
	// 1. UUID or exact SID.
	if tk, err := s.oneTicketByRef(ctx, raw, `SELECT `+ticketColumns+` FROM tickets WHERE id = ? OR sid = ?`, raw, ids.Normalize(raw)); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	// 2. Exact external ID: the ticket's own, then a synced external ref's.
	if tk, err := s.oneTicketByRef(ctx, raw, `SELECT `+ticketColumns+` FROM tickets WHERE external_id != '' AND LOWER(external_id) = ?`, lowRaw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if tk, err := s.oneTicketByRef(ctx, raw, `SELECT DISTINCT `+ticketColumnsAliased+` FROM tickets t JOIN external_refs r ON r.ticket_id = t.id WHERE LOWER(r.external_id) = ?`, lowRaw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if !strings.Contains(raw, "-") {
		return store.Ticket{}, store.ErrNotFound
	}
	// 3. The canonical SID-slug (the current slug).
	base, slug, _ := strings.Cut(raw, "-")
	base = strings.ToLower(base)
	isSID := ids.Valid(ids.Ticket, base)
	if isSID {
		if tk, err := s.oneTicketByRef(ctx, raw, `SELECT `+ticketColumns+` FROM tickets WHERE sid = ? AND slug = ?`, base, strings.ToLower(slug)); !errors.Is(err, store.ErrNotFound) {
			return tk, err
		}
	}
	// 4. External-ID-slug, longest external ID first: it names more of ref than a Syre ID
	// with a stale slug would (IMPACT-5-jira-issue is the issue IMPACT-5, not IMPACT).
	if tk, err := s.oneTicketByRef(ctx, raw, `
		SELECT `+ticketColumns+` FROM tickets
		WHERE external_id != '' AND SUBSTR(?1, 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-'
		  AND LENGTH(external_id) = (SELECT MAX(LENGTH(external_id)) FROM tickets
		      WHERE external_id != '' AND SUBSTR(?1, 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-')`, lowRaw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	if tk, err := s.oneTicketByRef(ctx, raw, `
		SELECT DISTINCT `+ticketColumnsAliased+` FROM tickets t JOIN external_refs r ON r.ticket_id = t.id
		WHERE r.external_id != '' AND SUBSTR(?1, 1, LENGTH(r.external_id) + 1) = LOWER(r.external_id) || '-'
		  AND LENGTH(r.external_id) = (SELECT MAX(LENGTH(external_id)) FROM external_refs
		      WHERE external_id != '' AND SUBSTR(?1, 1, LENGTH(external_id) + 1) = LOWER(external_id) || '-')`, lowRaw); !errors.Is(err, store.ErrNotFound) {
		return tk, err
	}
	// 5. SID with a stale slug.
	if !isSID {
		return store.Ticket{}, store.ErrNotFound
	}
	return s.oneTicketByRef(ctx, raw, `SELECT `+ticketColumns+` FROM tickets WHERE sid = ?`, base)
}

// oneTicketByRef runs a ticket query for GetTicketByRef: the single ticket it returns,
// ErrNotFound for none, or ErrInvalidWork when ref names more than one ticket.
func (s *SQLiteStore) oneTicketByRef(ctx context.Context, ref, query string, args ...any) (store.Ticket, error) {
	rows, err := s.db.QueryContext(ctx, query+` LIMIT 2`, args...)
	if err != nil {
		return store.Ticket{}, err
	}
	defer rows.Close()
	var found []store.Ticket
	for rows.Next() {
		tk, err := scanTicket(rows)
		if err != nil {
			return store.Ticket{}, err
		}
		found = append(found, tk)
	}
	if err := rows.Err(); err != nil {
		return store.Ticket{}, err
	}
	switch len(found) {
	case 0:
		return store.Ticket{}, store.ErrNotFound
	case 1:
		return found[0], nil
	}
	return store.Ticket{}, fmt.Errorf("%w: %q names more than one issue (external IDs are unique per project only); use the issue's Syre ID", store.ErrInvalidWork, ref)
}
