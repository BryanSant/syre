package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// ClaimIssue atomically transitions a dispatchable issue from ready -> running and
// attaches a lease (expires_at = now + ttl, default 10m) in a single SQLite transaction.
// An issue is dispatchable only if:
//   - status = 'ready', non-container kind, and not currently leased;
//   - it has at least one repo binding;
//   - every blocked_by issue is done (or review when the project's autonomy has optimistic_chaining=true
//     and the blocker's latest run did not change .syre/);
//   - no active hold applies to workerID or to any task linked to the issue (unless lifted by an active approved override).
func (s *SQLiteStore) ClaimIssue(ctx context.Context, issueID, workerID, taskID string, now time.Time, ttl time.Duration) (store.Issue, bool, error) {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(workerID) == "" || strings.TrimSpace(taskID) == "" {
		return store.Issue{}, false, fmt.Errorf("%w: issue_id, worker_id and task_id are required", store.ErrInvalidWork)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if ttl <= 0 {
		ttl = store.DefaultIssueLeaseTTL
	}
	nowStr := formatTime(now)
	expiresStr := formatTime(now.Add(ttl))

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE issues
		SET status = 'running',
		    attempt = CASE
		        WHEN attempt < 1 THEN 1
		        WHEN EXISTS (SELECT 1 FROM attempts a WHERE a.issue_id = issues.id) THEN attempt + 1
		        ELSE attempt
		    END,
		    lease_holder_type = 'fleet',
		    lease_actor = 'agent/syre',
		    lease_session_id = '',
		    lease_worker_id = ?,
		    lease_task_id = ?,
		    lease_expires_at = ?,
		    lease_heartbeat_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND status = 'ready'
		  AND kind NOT IN ('initiative', 'epic')
		  AND lease_worker_id = ''
		  AND lease_actor = ''
		  AND (assignee = '' OR LOWER(assignee) = 'agent/syre')
		  AND EXISTS (
		      SELECT 1 FROM issue_repo_bindings b
		      WHERE b.issue_id = issues.id
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM issue_edges e
		      JOIN issues blk ON blk.id = e.blocked_by_id
		      JOIN projects p ON p.id = issues.project_id
		      WHERE e.issue_id = issues.id
		        AND blk.status != 'done'
		        AND NOT (
		            blk.status = 'review'
		            AND blk.syre_changed = 0
		            AND COALESCE(json_extract(p.autonomy_json, '$.optimistic_chaining'), 0) = 1
		        )
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM holds h
		      WHERE h.released_at IS NULL
		        AND (
		            (h.scope_kind = 'machine' AND h.worker_id = ? AND h.resource_json NOT LIKE '%"kind":"restarts"%')
		            OR (h.scope_kind = 'session' AND h.task_id != '' AND h.task_id IN (SELECT id FROM tasks WHERE issue_id = issues.id))
		            OR (h.scope_kind = 'issue' AND h.issue_id = issues.id)
		        )
		        AND NOT EXISTS (
		            SELECT 1 FROM override_requests o
		            WHERE o.hold_id = h.id
		              AND o.status = 'approved'
		              AND o.ended_at IS NULL
		              AND (o.expires_at IS NULL OR o.expires_at > ?)
		        )
		  )
	`, workerID, taskID, expiresStr, nowStr, nowStr, issueID, workerID, nowStr)
	if err != nil {
		return store.Issue{}, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.Issue{}, false, nil
	}
	tk, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, issueID))
	if err != nil {
		return store.Issue{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, false, err
	}
	return tk, true, nil
}

// ClaimIssueExternal atomically claims a non-container issue for an external agent
// (not launched by Autopilot). External claims contend with fleet leases on the same
// SQLite row: an active fleet lease or another external session's lease cannot be stolen.
func (s *SQLiteStore) ClaimIssueExternal(ctx context.Context, issueID, actor, sessionID string, allowBacklog bool, now time.Time, ttl time.Duration) (store.Issue, bool, error) {
	issueID = strings.TrimSpace(issueID)
	actor = strings.TrimSpace(actor)
	sessionID = strings.TrimSpace(sessionID)
	if issueID == "" || actor == "" {
		return store.Issue{}, false, fmt.Errorf("%w: issue_id and actor are required", store.ErrInvalidWork)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if ttl <= 0 {
		ttl = store.DefaultExternalIssueLeaseTTL
	}
	nowStr := formatTime(now)
	expiresStr := formatTime(now.Add(ttl))

	statusCond := "status = 'ready'"
	if allowBacklog {
		statusCond = "status IN ('ready', 'backlog')"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE issues
		SET status = 'running',
		    lease_holder_type = 'external',
		    lease_actor = ?,
		    lease_session_id = ?,
		    lease_worker_id = '',
		    lease_task_id = '',
		    lease_expires_at = ?,
		    lease_heartbeat_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND `+statusCond+`
		  AND kind NOT IN ('initiative', 'epic')
		  AND lease_worker_id = ''
		  AND (lease_actor = '' OR (lease_holder_type = 'external' AND lease_session_id != '' AND lease_session_id = ?))
		  AND NOT EXISTS (
		      SELECT 1 FROM issue_edges e
		      JOIN issues blk ON blk.id = e.blocked_by_id
		      JOIN projects p ON p.id = issues.project_id
		      WHERE e.issue_id = issues.id
		        AND blk.status != 'done'
		        AND NOT (
		            blk.status = 'review'
		            AND blk.syre_changed = 0
		            AND COALESCE(json_extract(p.autonomy_json, '$.optimistic_chaining'), 0) = 1
		        )
		  )
	`, actor, sessionID, expiresStr, nowStr, nowStr, issueID, sessionID)
	if err != nil {
		return store.Issue{}, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.Issue{}, false, nil
	}
	tk, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, issueID))
	if err != nil {
		return store.Issue{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, false, err
	}
	return tk, true, nil
}

// RenewExternalLease extends lease_expires_at and lease_heartbeat_at for active external
// leases held by sessionID.
func (s *SQLiteStore) RenewExternalLease(ctx context.Context, sessionID string, now time.Time, ttl time.Duration) (int, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if ttl <= 0 {
		ttl = store.DefaultExternalIssueLeaseTTL
	}
	nowStr := formatTime(now)
	expiresStr := formatTime(now.Add(ttl))
	res, err := s.exec(ctx, `
		UPDATE issues
		SET lease_expires_at = ?,
		    lease_heartbeat_at = ?
		WHERE lease_holder_type = 'external'
		  AND lease_session_id = ?
		  AND status IN ('running', 'awaiting_decision')
	`, expiresStr, nowStr, sessionID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ReleaseIssue clears an issue's lease and optionally transitions it to nextStatus.
// Returns the updated issue and whether the issue's lease or status changed.
func (s *SQLiteStore) ReleaseIssue(ctx context.Context, issueID, nextStatus string) (store.Issue, bool, error) {
	return s.ReleaseIssueFromTask(ctx, issueID, "", nextStatus)
}

// ReleaseIssueFromTask releases the issue's lease and sets nextStatus unless a task
// other than taskID holds the lease (see store.Store).
func (s *SQLiteStore) ReleaseIssueFromTask(ctx context.Context, issueID, taskID, nextStatus string) (store.Issue, bool, error) {
	nextStatus = strings.ToLower(strings.TrimSpace(nextStatus))
	if nextStatus != "" && !store.ValidIssueStatus(nextStatus) {
		return store.Issue{}, false, fmt.Errorf("%w: unknown status %q", store.ErrInvalidWork, nextStatus)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, issueID))
	if err != nil {
		return store.Issue{}, false, err
	}
	if taskID != "" && cur.Lease != nil && cur.Lease.TaskID != taskID {
		// The lease moved to another task, or an external agent holds it (an external
		// lease has no task): its holder decides the issue's status now.
		return cur, false, nil
	}
	targetStatus := cur.Status
	if nextStatus != "" {
		targetStatus = nextStatus
	}
	changed := cur.Lease != nil || cur.Status != targetStatus
	if changed {
		nowStr := formatTime(time.Now().UTC())
		if _, err := tx.ExecContext(ctx, `
			UPDATE issues
			SET status = ?,
			    lease_holder_type = '',
			    lease_actor = '',
			    lease_session_id = '',
			    lease_worker_id = '',
			    lease_task_id = '',
			    lease_expires_at = NULL,
			    lease_heartbeat_at = NULL,
			    updated_at = ?
			WHERE id = ?
		`, targetStatus, nowStr, issueID); err != nil {
			return store.Issue{}, false, err
		}
		cur, err = scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, issueID))
		if err != nil {
			return store.Issue{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, false, err
	}
	return cur, changed, nil
}

// MoveIssueLease hands the issue's lease to taskID on workerID and sets status, when
// the lease is free or held by fromTaskID; a done issue is never taken. It reports false
// when the issue is not in that state (another task holds it, or it is done).
func (s *SQLiteStore) MoveIssueLease(ctx context.Context, issueID, fromTaskID, workerID, taskID, status string, now time.Time, ttl time.Duration) (store.Issue, bool, error) {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(workerID) == "" || strings.TrimSpace(taskID) == "" {
		return store.Issue{}, false, fmt.Errorf("%w: issue_id, worker_id and task_id are required", store.ErrInvalidWork)
	}
	if status != store.IssueStatusRunning && status != store.IssueStatusAwaitingDecision {
		return store.Issue{}, false, fmt.Errorf("%w: a leased issue is running or awaiting_decision, not %q", store.ErrInvalidWork, status)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if ttl <= 0 {
		ttl = store.DefaultIssueLeaseTTL
	}
	nowStr := formatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Issue{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE issues
		SET status = ?,
		    lease_holder_type = 'fleet',
		    lease_actor = 'agent/syre',
		    lease_session_id = '',
		    lease_worker_id = ?,
		    lease_task_id = ?,
		    lease_expires_at = ?,
		    lease_heartbeat_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND status != 'done'
		  AND ((lease_worker_id = '' AND lease_actor = '') OR lease_task_id = ?)
	`, status, workerID, taskID, formatTime(now.Add(ttl)), nowStr, nowStr, issueID, strings.TrimSpace(fromTaskID))
	if err != nil {
		return store.Issue{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.Issue{}, false, nil
	}
	tk, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, issueID))
	if err != nil {
		return store.Issue{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return store.Issue{}, false, err
	}
	return tk, true, nil
}

// RenewLeases extends lease_expires_at and lease_heartbeat_at for active leases held by workerID.
func (s *SQLiteStore) RenewLeases(ctx context.Context, workerID string, issueIDs []string, now time.Time, ttl time.Duration) (int, error) {
	if strings.TrimSpace(workerID) == "" || len(issueIDs) == 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if ttl <= 0 {
		ttl = store.DefaultIssueLeaseTTL
	}
	nowStr := formatTime(now)
	expiresStr := formatTime(now.Add(ttl))

	placeholders := make([]string, len(issueIDs))
	args := make([]any, 0, len(issueIDs)+3)
	args = append(args, expiresStr, nowStr, workerID)
	for i, id := range issueIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}

	res, err := s.exec(ctx, `
		UPDATE issues
		SET lease_expires_at = ?,
		    lease_heartbeat_at = ?
		WHERE lease_worker_id = ?
		  AND status IN ('running', 'awaiting_decision')
		  AND id IN (`+strings.Join(placeholders, ",")+`)
	`, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ExpireLeases transitions every active leased issue whose lease_expires_at <= now
// according to its orphan_policy: 'requeue' -> 'ready', 'fail' -> 'failed'.
func (s *SQLiteStore) ExpireLeases(ctx context.Context, now time.Time) ([]store.ExpiredIssueLease, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	nowStr := formatTime(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT `+issueColumns+`
		FROM issues
		WHERE lease_expires_at IS NOT NULL
		  AND lease_expires_at <= ?
		  AND status IN ('running', 'awaiting_decision')
		ORDER BY lease_expires_at ASC
	`, nowStr)
	if err != nil {
		return nil, err
	}
	var candidates []store.Issue
	for rows.Next() {
		tk, err := scanIssue(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, tk)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return []store.ExpiredIssueLease{}, nil
	}

	out := make([]store.ExpiredIssueLease, 0, len(candidates))
	for _, tk := range candidates {
		nextStatus := store.IssueStatusReady
		if tk.OrphanPolicy == store.IssueOrphanPolicyFail {
			nextStatus = store.IssueStatusFailed
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE issues
			SET status = ?,
			    lease_holder_type = '',
			    lease_actor = '',
			    lease_session_id = '',
			    lease_worker_id = '',
			    lease_task_id = '',
			    lease_expires_at = NULL,
			    lease_heartbeat_at = NULL,
			    updated_at = ?
			WHERE id = ?
		`, nextStatus, nowStr, tk.ID); err != nil {
			return nil, err
		}
		var holderType, actor, sessID, wid, tid string
		if tk.Lease != nil {
			holderType = tk.Lease.HolderType
			actor = tk.Lease.Actor
			sessID = tk.Lease.SessionID
			wid = tk.Lease.WorkerID
			tid = tk.Lease.TaskID
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO issue_events (issue_id, actor, session_id, kind, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, tk.ID, actor, sessID, store.IssueEventLeaseExpired, fmt.Sprintf(`{"prior_status":%q,"next_status":%q,"holder_type":%q}`, tk.Status, nextStatus, holderType), nowStr); err != nil {
			return nil, err
		}
		updated, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = ?`, tk.ID))
		if err != nil {
			return nil, err
		}
		out = append(out, store.ExpiredIssueLease{
			Issue:       updated,
			PriorStatus: tk.Status,
			HolderType:  holderType,
			Actor:       actor,
			SessionID:   sessID,
			WorkerID:    wid,
			TaskID:      tid,
		})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDispatchableIssues returns issues that are ready, non-container, unleased,
// bound to at least one repo, unblocked (respecting the project's optimistic_chaining),
// and not covered by an active session hold, ordered by priority (P0 first) then created_at.
func (s *SQLiteStore) ListDispatchableIssues(ctx context.Context, projectID string, limit int) ([]store.Issue, error) {
	nowStr := formatTime(time.Now().UTC())
	conds := []string{
		"t.status = 'ready'",
		"t.kind NOT IN ('initiative', 'epic')",
		"t.lease_worker_id = ''",
		"t.lease_actor = ''",
		"(t.assignee = '' OR LOWER(t.assignee) = 'agent/syre')",
		"EXISTS (SELECT 1 FROM issue_repo_bindings b WHERE b.issue_id = t.id)",
		`NOT EXISTS (
			SELECT 1 FROM issue_edges e
			JOIN issues blk ON blk.id = e.blocked_by_id
			WHERE e.issue_id = t.id
			  AND blk.status != 'done'
			  AND NOT (
			      blk.status = 'review'
			      AND blk.syre_changed = 0
			      AND COALESCE(json_extract(p.autonomy_json, '$.optimistic_chaining'), 0) = 1
			  )
		)`,
		`NOT EXISTS (
			SELECT 1 FROM holds h
			WHERE h.released_at IS NULL
			  AND (
			      (h.scope_kind = 'issue' AND h.issue_id = t.id)
			      OR (h.scope_kind = 'session' AND h.task_id != '' AND h.task_id IN (SELECT id FROM tasks WHERE issue_id = t.id))
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM override_requests o
			      WHERE o.hold_id = h.id
			        AND o.status = 'approved'
			        AND o.ended_at IS NULL
			        AND (o.expires_at IS NULL OR o.expires_at > ?)
			  )
		)`,
	}
	args := []any{nowStr}
	if strings.TrimSpace(projectID) != "" {
		conds = append(conds, "t.project_id = ?")
		args = append(args, projectID)
	}
	q := `SELECT ` + issueColumnsAliased + `
		FROM issues t
		JOIN projects p ON p.id = t.project_id
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY t.priority ASC, t.created_at ASC`
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Issue{}
	for rows.Next() {
		tk, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tk)
	}
	return out, rows.Err()
}

// ListLeasedIssuesByWorker returns active leased issues currently held by workerID.
func (s *SQLiteStore) ListLeasedIssuesByWorker(ctx context.Context, workerID string) ([]store.Issue, error) {
	if strings.TrimSpace(workerID) == "" {
		return []store.Issue{}, nil
	}
	rows, err := s.query(ctx, `
		SELECT `+issueColumns+`
		FROM issues
		WHERE lease_worker_id = ?
		  AND status IN ('running', 'awaiting_decision')
		ORDER BY created_at ASC
	`, workerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Issue{}
	for rows.Next() {
		tk, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tk)
	}
	return out, rows.Err()
}
