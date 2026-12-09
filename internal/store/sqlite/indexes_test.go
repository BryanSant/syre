package sqlite

import (
	"context"
	"strings"
	"testing"
)

const taskCols = `id, external_id, worker_id, project_id, repo_id,
	agent, model, session_kind, workdir, effective_dir, branch, mode, origin, permission_mode,
	orphan_policy, prompt, status, summary, git_summary_json, exit_code,
	created_at, started_at, completed_at`

// TestHotListQueriesUseIndexes asserts the hot list queries (mirroring ListTasks
// and ListChatSessions) walk an index and never need a temp B-tree sort.
func TestHotListQueriesUseIndexes(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	cases := []struct {
		name, query string
		args        []any
	}{
		{"ListTasks unfiltered", `SELECT ` + taskCols + ` FROM tasks ORDER BY created_at DESC LIMIT ?`, []any{50}},
		{"ListTasks by worker", `SELECT ` + taskCols + ` FROM tasks WHERE worker_id = ? ORDER BY created_at DESC LIMIT ?`, []any{"w", 50}},
		{"ListTasks by status", `SELECT ` + taskCols + ` FROM tasks WHERE status = ? ORDER BY created_at DESC LIMIT ?`, []any{"queued", 50}},
		{"ListChatSessions", `SELECT ` + chatSessionCols + ` FROM chat_sessions WHERE question_id = '' ORDER BY updated_at DESC LIMIT ?`, []any{50}},
	}
	for _, c := range cases {
		rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+c.query, c.args...)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plan, " | ")
		if strings.Contains(joined, "TEMP B-TREE") || !strings.Contains(joined, "USING INDEX") {
			t.Errorf("%s: plan does not use an index without sorting: %s", c.name, joined)
		}
	}
}

// queryPlan returns the EXPLAIN QUERY PLAN details of q.
func queryPlan(t *testing.T, st *SQLiteStore, q string, args ...any) []string {
	t.Helper()
	rows, err := st.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", q, err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	return plan
}

// TestLookupQueriesDoNotScanTables asserts that lookups run per heartbeat, per
// scheduler pass or on unbounded tables never read a whole table (mirroring
// GetChatSessionByTaskID, ListChatSessionsByIssue, ListAttemptsEndedSince,
// ListActiveSessionHolders, AgentUse, ListTasksPendingCheckoutCleanup and GetIssueByRef).
func TestLookupQueriesDoNotScanTables(t *testing.T) {
	st := openTestStore(t)
	cases := []struct {
		name, query string
		args        []any
	}{
		{"GetChatSessionByTaskID", `SELECT ` + chatSessionSelectCols + ` FROM chat_sessions WHERE task_id = ? ORDER BY updated_at DESC LIMIT 1`, []any{"t"}},
		{"ListChatSessionsByIssue", `SELECT ` + chatSessionSelectCols + ` FROM chat_sessions WHERE issue_id = ? ORDER BY updated_at DESC`, []any{"i"}},
		{"ListAttemptsEndedSince", `SELECT ` + attemptSelect + ` FROM attempts WHERE ended_at >= ? ORDER BY ended_at ASC, id ASC`, []any{"2026"}},
		{"ListActiveSessionHolders", activeSessionHoldersQuery, nil},
		{"AgentUse", agentUseQuery, []any{"2026", "2026"}},
		{"ListTasksPendingCheckoutCleanup", `SELECT ` + taskSelectColumns + ` FROM tasks WHERE ` + pendingCheckoutCleanup + ` ORDER BY created_at ASC LIMIT ?`, []any{100}},
		{"GetIssueByRef external ref", `SELECT DISTINCT ` + issueColumnsAliased + ` FROM issues t JOIN external_refs r ON r.issue_id = t.id WHERE LOWER(r.external_id) = LOWER(?)`, []any{"X-1"}},
	}
	for _, c := range cases {
		// A SCAN reads a whole table, or a whole index in its order (an ORDER BY walking
		// updated_at instead of a lookup); only a partial index's scan reads just the rows
		// it is for.
		plan := queryPlan(t, st, c.query, c.args...)
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN ") && !partialIndexScan(line) {
				t.Errorf("%s: %q in plan %v", c.name, line, plan)
			}
		}
	}
}

// partialIndexScan reports whether a SCAN plan line walks one of the partial indexes
// built for these lookups.
func partialIndexScan(line string) bool {
	for _, idx := range []string{"idx_tasks_live", "idx_tasks_checkout_cleanup", "idx_chat_sessions_live"} {
		if strings.Contains(line, "INDEX "+idx) {
			return true
		}
	}
	return false
}
