-- Projects Backbone Phase 1A (tk-ewsjq / epic tk-yce7g):
--   1. Rename built-in Default project (p-00000) to 'Ad-hoc' where still named 'Default'.
--   2. Deduplicate any pre-existing case-insensitive project name collisions, then enforce
--      case-insensitive uniqueness on projects(name COLLATE NOCASE).
--   3. Add project_id to chat_sessions, index it, and backfill from linked ticket or task.

UPDATE projects
SET name = 'Ad-hoc'
WHERE is_default = 1 AND name = 'Default';

-- Deduplicate any pre-existing case-insensitive name collisions before creating the unique index.
-- Built-in default project and older projects keep their original name; later duplicates get " (<sid>)".
UPDATE projects
SET name = name || ' (' || sid || ')'
WHERE id IN (
    SELECT id FROM (
        SELECT id,
               ROW_NUMBER() OVER (PARTITION BY LOWER(name) ORDER BY is_default DESC, created_at ASC, id ASC) AS rn
        FROM projects
    )
    WHERE rn > 1
);

CREATE UNIQUE INDEX idx_projects_name_nocase ON projects(name COLLATE NOCASE);

ALTER TABLE chat_sessions ADD COLUMN project_id TEXT NOT NULL DEFAULT '00000000-0000-7000-8000-000000000001';
CREATE INDEX idx_chat_sessions_project ON chat_sessions(project_id, updated_at DESC);

UPDATE chat_sessions
SET project_id = COALESCE(
    (SELECT t.project_id FROM tickets t WHERE t.id = chat_sessions.ticket_id AND chat_sessions.ticket_id != ''),
    (SELECT tk.project_id FROM tasks tk JOIN projects p ON p.id = tk.project_id WHERE tk.id = chat_sessions.task_id AND chat_sessions.task_id != ''),
    '00000000-0000-7000-8000-000000000001'
)
WHERE ticket_id != '' OR task_id != '';
