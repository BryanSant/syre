-- A project's branch-name template (SYR-3XZER), e.g. "{type}/{ref}-{slug}"; '' = the
-- fleet default (setting branch_template), else Syre's own default.

ALTER TABLE projects ADD COLUMN branch_template TEXT NOT NULL DEFAULT '';
