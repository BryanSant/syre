# Syre Agent Guidelines

## Pre-1.0.0 Policy: No Backwards Compatibility

Syre is pre-1.0.0. **Backwards compatibility is an explicit anti-goal.** Breaking changes are encouraged whenever they produce a cleaner design or a cleaner codebase. The optimal design and optimal code win over everything else — never accrue pre-launch cruft.

### Strictly forbidden (no exceptions)

Do **not** write any of the following, even "temporarily" or "out of an abundance of caution":

- **No compatibility shims, adapters, deprecated aliases, or re-exports.** Rename or delete symbols, types, packages, files, and endpoints outright.
- **No database migrations or upgrade paths for schema changes.** Edit the base schema directly in place and let older databases fail fast.
- **No config, file-format, or `localStorage` fallbacks.** Never read legacy keys (`v1` → `v2`), dual-parse old field names, or silently migrate persisted state.
- **No legacy route redirects or old API/MCP wrappers.** Remove old URLs, REST paths, JSON fields, and MCP tool names completely when replaced.
- **No shallow renames.** When domain terminology changes, refactor the full stack — file/folder names, Go packages, structs, SQL tables/columns, API/MCP contracts, Angular components/stores, CSS classes/tokens, tests, and docs.

### When a change breaks local state

Do **not** add code to preserve existing local state (`~/.syre`, `syre.db`, `hub.toml`, browser `localStorage`, installed binaries, etc.). Make the clean break, and tell the user in your final response what needs to be wiped or rebuilt (e.g., "delete `~/.syre` and re-run `syre setup`").

Do not ask whether to keep a fallback, migration, or redirect. There are no legacy users to protect before 1.0.0.
