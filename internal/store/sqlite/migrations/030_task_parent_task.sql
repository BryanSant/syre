-- Owning parent task ID when an observed/external session was spawned inside
-- another session's process tree (SYR-G7MTJ).

ALTER TABLE tasks ADD COLUMN parent_task_id TEXT NOT NULL DEFAULT '';
