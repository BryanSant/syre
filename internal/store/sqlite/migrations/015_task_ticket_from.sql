-- The status a direct session found its ticket in when it moved it to running
-- (SYR-80X5C), so the ticket goes back there if the session ends with nothing to
-- review. '' when the session didn't move its ticket.

ALTER TABLE tasks ADD COLUMN ticket_from TEXT NOT NULL DEFAULT '';
