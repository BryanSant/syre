-- Task migration (SYR-M7HZ5): an attempt says why it started ('' for a normal run,
-- 'migration' when a task moved to another machine), the attempt it continues, and a
-- line of detail (where it moved from, or why the move failed).

ALTER TABLE attempts ADD COLUMN cause TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN prev_attempt_id TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN detail TEXT NOT NULL DEFAULT '';
