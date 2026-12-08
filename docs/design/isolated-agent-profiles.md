# Isolated Agent Profiles & Canonical Agent Setup Compiler

Status: implemented (2026-12-04, `SYR-8WRQY-isolated-agent-profiles`).  
Prerequisite (implemented): [Credential Vault, Relayed Auth & Ephemeral Fleet Injection](./credential-vault.md) (`SYR-N1YZ4-credential-vault`).

## Problem

The Centralized Credential Vault (`SYR-N1YZ4`) eliminates per-machine CLI logins by materializing vaulted credentials into isolated per-task and per-chat config directories (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`, `COPILOT_HOME`, `GH_CONFIG_DIR`, `MUSE_AUTH_PATH`, `XDG_CONFIG_HOME`).

However, agent behavior across a multi-machine fleet still drifts when each host carries different local `CLAUDE.md` / `AGENTS.md` directives, skills, plugins, and MCP server configs—or conversely, when a hermetic container/slot hides a legitimate machine-local capability (such as an Xcode MCP on macOS).

## Core Design

### 1. Three Agent Setup Modes (`Issue > Project > Machine > Global` Precedence)

Every Syre-managed run resolves an `AgentSetupMode` with precedence **Issue > Project > Machine > Global**:

1. **`managed` (Default):**
   - Starts from an empty isolated slot directory (`<slotDir>/<provider>/`).
   - Materializes **only** active vaulted auth + compiled Syre `AgentProfile` (directives, tag-filtered skills, managed MCP servers, provider-keyed plugins) + workspace pre-trust metadata.
   - Host dotfiles (`~/.claude`, `~/.codex`, etc.) are never read. Every worker across Linux, macOS, and Windows behaves identically with minimal baseline token overhead.
2. **`layered`:**
   - Seeds `<slotDir>/<provider>/` from an **explicit host config allowlist** (`CLAUDE.md`, `settings.json`, `settings.local.json`, `.claude.json`, `skills/`, `agents/`, `commands/`, `plugins/`, `config.toml`, `AGENTS.md`, `mcp.json`).
   - **Never copies** session/transcript/cache/DB directories (`projects/`, `sessions/`, `session-state/`, `conversations/`, `file-history/`, `debug/`, `cache/`, `*.db`) so slot setup stays fast (~10ms) even on hosts with multi-GB CLI histories.
   - Overlays Syre's compiled `AgentProfile` on top (deep-merging `mcpServers` so machine-local MCPs like Xcode remain available alongside Syre MCPs, appending Syre directives, and writing active vaulted auth).
3. **`host_specific`:**
   - Does not override `CLAUDE_CONFIG_DIR` / `CODEX_HOME` / `XDG_CONFIG_HOME`.
   - Uses the host user's native CLI configuration directly, injecting vaulted env-based auth only when explicitly overridden.
   - Aligns cleanly with host-native observation and resuming external (non-Syre) sessions.

### 2. Hub Database Schema (`internal/store/sqlite/migrations/001_schema.sql`)

Add `agent_profiles` directly to the base SQLite schema (pre-1.0.0 policy: no migrations):

```sql
CREATE TABLE agent_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,        -- e.g., "Default Fleet Setup"
    content_hash TEXT NOT NULL,       -- SHA-256 of canonical bundle for syred local caching
    directives_md TEXT NOT NULL,      -- Canonical global instructions (compiled to CLAUDE.md / AGENTS.md / CLI flags)
    skills_json TEXT NOT NULL,        -- JSON array of {name, tags[], skill_md, supporting_files[]}
    mcp_servers_json TEXT NOT NULL,   -- JSON map of managed MCP servers + secrets.Box-sealed secret refs
    plugins_json TEXT NOT NULL,       -- Provider-keyed JSON map: { "<provider>": [PluginSpec...] }
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
```

Projects, machines, and issues store:
- `agent_setup_mode TEXT NOT NULL DEFAULT 'managed'` (`"managed" | "layered" | "host_specific"`)
- `agent_profile_id TEXT` (empty inherits the next scope; the fleet-wide default is the global binding, and there is no implicit default profile)

### 3. Canonical Agent Setup Compiler (`internal/agentprofile`)

Write directives, skills, and MCP definitions **once** on the hub; `syred` caches the canonical bundle locally by `content_hash` and compiles it into the target CLI's native layout at slot creation time:

| Provider | Isolated Slot Env | Native Projection Layout |
| :--- | :--- | :--- |
| **`claude`** | `CLAUDE_CONFIG_DIR=<slotDir>/claude` | `CLAUDE.md`, `skills/<name>/SKILL.md`, `.claude.json` (`mcpServers` + `projects.<checkoutPath>.hasTrustDialogAccepted = true`), Claude plugins |
| **`codex`** | `CODEX_HOME=<slotDir>/codex` | `AGENTS.md`, `skills/<name>/SKILL.md`, `config.toml` (`[mcp_servers.*]` + trusted checkout path) |
| **`copilot`** | `COPILOT_HOME=<slotDir>/copilot`, `GH_CONFIG_DIR=<slotDir>/gh` | `copilot/AGENTS.md` + MCP config under `<slotDir>/copilot/` |
| **`agy`** | `XDG_CONFIG_HOME=<slotDir>/xdg` | `AGENTS.md` / `GEMINI.md`, skills, and MCP settings under `<slotDir>/xdg/agy/` |
| **`grok`** | `GROK_HOME=<slotDir>/grok` | Native config under `<slotDir>/grok/` + directives via `cliExtraArgs` when global markdown isn't supported |
| **`muse`** | `MUSE_AUTH_PATH=<slotDir>/muse/auth.json` | Native config under `<slotDir>/muse/` + directives/MCP config |
| **`opencode`** | `XDG_DATA_HOME=<slotDir>/data`, `XDG_CONFIG_HOME=<slotDir>/config` | Per chat, `OPENCODE_CONFIG_CONTENT` carries the approval mode's permission rules, Syre's skill folder (`skills.paths`) and its MCP tool wait |
| **`kiro`** | `KIRO_HOME=<slotDir>/kiro`, `KIRO_API_KEY` | None: no per-session skill option; Syre's MCP servers go in ACP `session/new` through `syred mcp-bridge` |
| **`pi`** | `PI_CODING_AGENT_DIR=<slotDir>/pi` | Per chat, a generated extension registers Syre's MCP servers and `--skill` loads Syre's skill folder |

#### Key Design Rules
- **Tag-filtered skills (`IssueTags`):** Only materialize `SKILL.md` packages whose `tags` match the issue or project (e.g., `golang`, `angular`, `terraform`) so worker context stays lean.
- **Provider-keyed plugins:** Because CLI plugin/extension systems are vendor-specific, `plugins_json` is keyed by provider (`map[string][]PluginSpec`) so each driver only acts on its own format.
- **MCP relay & secret hygiene:**
  - HTTP/SSE MCP servers keep auth tokens on the hub and route through Syre's existing `internal/mcprelay` / `internal/worker/drivers/mcp.go`.
  - Local `stdio` MCP server secrets are sealed at rest with `internal/secrets.Box` in `mcp_secrets_encrypted`, bound to the profile's id (`secrets.AgentProfileMCPSecrets(id)`; the id is assigned before sealing), and injected ephemerally into the slot only. Secrets copied from another profile's row do not open: editing that profile fails instead of dropping them, and resolving it applies the profile without them and logs why.
- **Container mounts stay read-write:** `<slotDir>` is bind-mounted **read-write** into containers (`internal/worker/container/container.go`) because CLIs write lockfiles, caches, and runtime state into their config dir.
- **Slot builder evolution:** Extends the existing `SlotOptions.Overlay` seam in `internal/auth/providers/provider.go` into `SlotBuildRequest` (`SetupMode`, `CheckoutPath`, `Profile`, `IssueTags`, `MCPSecrets`) and returns `(envOverrides []string, cliExtraArgs []string, cleanup func(), err error)`.

### 4. Orchestrator `set_policy` & Angular PWA UI

- **Orchestrator MCP (`internal/controller/policy_mcp.go`):** Extend `set_policy` (keeping tool count flat) to accept `agent_setup: "managed" | "layered" | "host_specific"` and `agent_profile` on machine/project/issue scopes—e.g. *"Run this issue in layered mode so it has access to my Mac's Xcode MCP"*.
- **Angular PWA:** Add an **Agent Profiles** section in Settings to author canonical directives, tag-scoped skills, MCP servers, and provider-keyed plugins, plus setup-mode selectors on machines, projects, and issues.

---

## Planned Implementation Phases

1. **Hub Schema & CRUD API:** `agent_profiles` SQLite table, `secrets.Box` sealing for stdio MCP secrets, `content_hash` calculation, metadata/CRUD REST & WS endpoints.
2. **Compiler & `SlotBuildRequest`:** `internal/agentprofile` compiler, allowlist-based `layered` cloning, workspace pre-trust seeding, `syred` `content_hash` local cache, and `PrepareSlot` evolution returning `cliExtraArgs`.
3. **Dispatch, Precedence & `set_policy`:** `Issue > Project > Machine > Global` resolution in task & chat dispatch plus `set_policy` integration.
4. **Angular PWA UI:** Agent Profile editor and setup-mode controls across Settings, Machines, Projects, and Issues.
