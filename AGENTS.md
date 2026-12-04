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

## Standing Product Rule: Deterministic Over Prompted

Everything Syre does to coordinate distributed work, files, builds, and machines must be **deterministic, token-efficient, and wall-time-efficient** — implemented and enforced directly in `syre` / `syred` code, **not** delegated to reasoning models via prompts, skills, or MCP advice.

- **Never rely on an LLM to "do the right thing" for plumbing.** If a reasoning model has to spend tokens remembering to avoid `/mnt/c`, sync a repo, ship a patch/bundle, pick the right model after a provider swap, or consolidate branches across machines, Syre adds no value over a standalone CLI agent with a skill.
- **Automate the mechanics in Go before the agent runs (and after it finishes).** Worktree provisioning, native-filesystem enforcement, delta bundle fan-out/fan-in, provider substitution, and epic consolidation belong in deterministic hub/daemon code so dispatched agents spend their tokens exclusively on the actual engineering task.
- **Optimize for wall time and zero wasted retries.** Fail fast on invariant violations, avoid redundant network/remote hops (e.g. direct/relay transfers over git remote pushes, local fast paths for same-host guests), and never leave an agent burning tokens on a misconfigured environment.
