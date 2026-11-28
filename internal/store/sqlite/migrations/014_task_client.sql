-- The app that started an observed session, as its agent records it (SYR-CT9D4):
-- copilot's client_name ("vscode-agent-host", "github/cli", ...). '' for Syre's own
-- tasks or when unknown.

ALTER TABLE tasks ADD COLUMN client TEXT NOT NULL DEFAULT '';
