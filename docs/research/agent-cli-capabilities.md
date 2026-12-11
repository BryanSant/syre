> Research snapshot (2026-11-23) of what each agent CLI exposes for login status, models,
> usage/quota, multiple accounts, headless mode, approval modes and effort levels.
> Gathered read-only on one macOS host; personal account details removed. Versions drift:
> re-verify flags against `--help` before relying on them.
>
> **2026-11-30: cursor-agent is gone.** Cursor became Grok Build: grok 2.0 (the "unified"
> channel, rolled out by xAI) replaces cursor-agent, runs Cursor's agent host and speaks
> Cursor's formats. Syre dropped cursor-agent support; see "4b. grok 2.0" below. The
> cursor-agent section (6) is kept as history.

# Syre: subscription-first agent CLI research (macOS, 2026-11-22/23)

Machine: the user's Mac (darwin arm64), run locally (not over SSH). Read-only with respect to accounts: no logins, logouts or config changes.
Emails are reduced to their domain. No token values were printed. Account names, org IDs and team IDs are left out.

Probing method: "logged-out" behaviour was observed by pointing each CLI at an empty scratch config dir
(`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`, `CURSOR_CONFIG_DIR` + `AGENT_CLI_CREDENTIAL_STORE=memory`, `COPILOT_HOME`)
under `/var/tmp/syre-research/`. That dir was deleted at the end.

Prompts sent: **one** in total, to `copilot` ("reply OK"). It was meant as a logged-out probe, but copilot found the
user's GitHub login anyway (see the Copilot section). It cost 1 premium request and produced the usage-record schema below.
The claude/codex/grok/cursor logged-out `-p` probes failed authentication before reaching any model.

---

## Summary matrix

| CLI | Auth-status method | Models method | Usage / quota method | Multi-account mechanism | Headless mode | MCP injection |
|---|---|---|---|---|---|---|
| **claude** 2.1.330 | `claude auth status` (JSON default, `--text`). Exit 0 = logged in, **1 = not logged in**. Fields: `loggedIn`, `authMethod`, `loginExpiresAt`, `subscriptionType`, `planTier` | SDK `initialize` control request over `-p --input-format stream-json` returns `models[]` with displayName, description and effort levels (**no prompt needed**). Also `--model` aliases `default/opus/sonnet/haiku/fable` plus full IDs | `GET https://api.anthropic.com/api/oauth/usage` with the OAuth bearer token (what Claude Code itself calls). Shape: `five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet`, … each `{utilization, resets_at}`. In-stream: `rate_limit_event`. Statusline JSON: `rate_limits.five_hour/seven_day.{used_percentage,resets_at}` | `CLAUDE_CONFIG_DIR` (+ `CLAUDE_SECURESTORAGE_CONFIG_DIR`), or `CLAUDE_CODE_OAUTH_TOKEN` from `claude setup-token`. `claude2` uses both | `-p --output-format stream-json --verbose [--include-partial-messages] [--input-format stream-json]` | `--mcp-config <file/json…>` + `--strict-mcp-config` |
| **claude2** (wrapper) | same (`claude2 auth status`). Shows `authMethod:"oauth_token"`, `loginExpiresAt:null` | same | same, but the setup-token is probably inference-scoped, so `/api/oauth/usage` may refuse it (unverified) | config dir `~/.claude2`, token file `~/.claude2-oauth-token` | same | same |
| **codex** 0.171.0 | `codex login status`. Exit 0 = logged in, **1 = "Not logged in"** . `codex app-server` → `account/read` | `codex debug models` (raw JSON catalog, offline) or app-server `model/list` (displayName, description, isDefault, per-model efforts) | app-server `account/rateLimits/read` → `primary`/`secondary` `{usedPercent, windowDurationMins, resetsAt}`, plus credits and planType. Pushed as `account/rateLimits/updated`. Backend: `chatgpt.com/backend-api/wham/usage` | `CODEX_HOME` (auth.json inside; `cli_auth_credentials_store = file/keyring/auto`) | `codex exec --json` (JSONL) or `codex app-server` (JSON-RPC v2, the richer option) | `-c mcp_servers.<n>.command=…` overrides or config.toml / `codex mcp add` |
| **grok** 1.0.92 | No status command. `grok models` prints "You are logged in with grok.com." vs "You are not authenticated." (**exit 0 in both cases**; parse the text). File: `~/.grok/auth.json` `expires_at` | `grok models` (text). `~/.grok/models_cache.json` (rich: name, description, context_window, reasoning_efforts) | **Not headless in this version**: `grok usage` → "can't show your plan's usage here yet. Run /usage inside grok instead." (exit 1). `grok usage <session_id>` gives per-session tokens and cost | `GROK_HOME` | `grok -p "…" --output-format streaming-json` (or `json`, `streaming-messages-json`). `grok agent stdio` = ACP | No flag. `[mcp_servers.*]` in `$GROK_HOME/config.toml`; project `.mcp.json` (Claude-compatible) |
| **agy** 1.5.14 | No status command. Credential in Keychain service `gemini`, account `antigravity`. Log line `keyringAuth: loaded token, expiry=… expired=false` in `~/.gemini/antigravity-cli/log/cli-*.log` | `agy models` (id + display name, effort baked into the ID). Calls `v1internal:fetchAvailableModels` | No CLI command. The CLI calls `daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary` (per-model buckets, quota_remaining / resets). 429 text: "Individual quota reached … Resets in 2h27m4s" | None documented for the Google login (global Keychain item). Alternatives: `AGY_ADC_AUTH` (ADC) or `GEMINI_API_KEY`. `AGY_ACCOUNT` is for plugin accounts only | `agy -p … --output-format stream-json [--input-format stream-json]`. `agy acp` | `~/.gemini/config/mcp_config.json` `{mcpServers}`, `agy mcp add`. Maybe `--settings` JSON |
| **cursor-agent** 2026.11.19 (cask; `about` reports 2026.11.22) | `cursor-agent status --format json` → `{status:"authenticated"/"unauthenticated", isAuthenticated, hasAccessToken, hasRefreshToken, userInfo}`. **Exit 0 in both cases** | `cursor-agent models` / `--list-models` (text `id - Display Name`, 168 entries, current default marked) | No CLI command. CLI's RPC: `aiserver.v1.DashboardService/GetCurrentPeriodUsage` on `api2.cursor.sh` → `plan_usage{total_spend, included_spend, remaining, limit, auto/api/total_percent_used}`, billing cycle start/end | `CURSOR_CONFIG_DIR` (config only). On macOS tokens live in global Keychain items `cursor-access-token`/`cursor-refresh-token`. For isolation: `AGENT_CLI_CREDENTIAL_STORE=file` (file is `$HOME/.cursor/auth.json`, so HOME override too) or `CURSOR_API_KEY` | `-p --output-format stream-json [--stream-partial-output]` | No flag. `.cursor/mcp.json` (workspace) or `$CURSOR_CONFIG_DIR/mcp.json` + `--approve-mcps` |
| **copilot** 1.0.114 | No status command. Cache `~/Library/Caches/copilot/copilot-user-cache.json` (plan + quota snapshot). Log: "Signed in to https://github.com as …" | No headless list. `/model` is interactive. ACP (`--acp`) is likely. Auto-mode event lists `availableModels` | Cache file `quota_snapshots.{chat,completions,premium_interactions}.{entitlement,remaining,percent_remaining,unlimited,overage_*}` + `quota_reset_date`. Per run: `--usage-output-file`, JSONL `session.usage_record`. Session/weekly limits: `/usage` (interactive) | `COPILOT_HOME`. Per-process `COPILOT_GITHUB_TOKEN` > `GH_TOKEN` > `GITHUB_TOKEN`. `/user` manages several accounts in one home | `-p "…" --output-format json` (JSONL) `[-s] [--stream on]`. `--acp` | `--additional-mcp-config <json or @file>` (repeatable); `--disable-builtin-mcps` |

### Matrix part 2 (addendum): permissions, effort, model metadata

| CLI | Approval / permission modes | Mid-session change | Effort / reasoning | Model metadata available |
|---|---|---|---|---|
| claude | `--permission-mode acceptEdits/auto/bypassPermissions/manual/dontAsk/plan`; `--dangerously-skip-permissions`; `--allow-dangerously-skip-permissions` (makes bypass selectable but not on); `--allowedTools`/`--disallowedTools` rules; `--permission-prompts host/none` (with -p: `none` auto-denies anything that would prompt); `--permission-prompt-tool` (an MCP tool answers prompts) | Yes. stream-json control requests `set_permission_mode`, `set_model`, `set_max_thinking_tokens`, `interrupt`, `mcp_set_servers`, `apply_flag_settings`. Shift+Tab in the TUI | `--effort low/medium/high/xhigh/max` (env `CLAUDE_EFFORT` seen in env). Levels depend on the model (`supportedEffortLevels`; e.g. Opus/Sonnet 4.6 lack `xhigh`, Haiku 4.5 has none) | **Best of all**: `initialize` → `value, resolvedModel, displayName, description, supportsEffort, supportedEffortLevels, supportsAdaptiveThinking, supportsFastMode, supportsAutoMode, supportsThinkingOff`. `value:"default"` marks the default |
| codex | `-a/--ask-for-approval untrusted/on-request/never` (schema also has a `granular` object); `-s/--sandbox read-only/workspace-write/danger-full-access`; `--approve-for-me` (auto-review in workspace-write); `--dangerously-bypass-approvals-and-sandbox` (yolo). Config keys `approval_policy`, `approvals_reviewer` | Yes, through app-server: `turn/start` takes `approvalPolicy`, `sandboxPolicy`, `model`, `effort` per turn | `-c model_reasoning_effort=<level>` (also `plan_mode_reasoning_effort`, `model_reasoning_summary`). Levels per model: e.g. gpt-6.x `low/medium/high/xhigh/max/ultra`, gpt-6-luna without ultra, gpt-5.5 `low…xhigh` | `model/list`: `id, displayName, description, isDefault, defaultReasoningEffort, supportedReasoningEfforts[], hidden, inputModalities, serviceTiers`. `debug models` adds `context_window` |
| grok | `--permission-mode default/acceptEdits/auto/dontAsk/bypassPermissions/plan`; `--always-approve`; `--allow`/`--deny` rules (`Bash(…)`, `Edit(…)`, `MCPTool(…)`, …); `--sandbox off/workspace/read-only/strict` or a custom profile from `sandbox.toml` (env `GROK_SANDBOX`) | TUI: yes (modes). Headless: per invocation. ACP probably exposes modes (not verified) | `--reasoning-effort`/`--effort`. Per-model list in models_cache (`grok-4.7`: xhigh/high/medium/low, default high; `grok-4.5`: high/medium/low) | models_cache.json: `name` ("Grok 4.7"), `description`, `context_window`, `reasoning_efforts[{id,label,description,default}]`, `hidden`. `grok models` marks the default |
| agy | `--mode accept-edits/auto/plan` (TUI cycles default → accept-edits → plan with Shift+Tab); `--dangerously-skip-permissions`; `--sandbox` (terminal restrictions) | TUI yes. Headless per invocation | `--effort low/medium/high/xhigh/max`. In practice effort is also **encoded in the model ID** (`gemini-4-neon-high`, `claude-opus-5-5-low`) | `agy models`: id + display name only ("Gemini 4 Neon (High)"). No description or context window |
| cursor-agent | `-f/--force` = `--yolo` (run everything not explicitly denied); `--auto-review` (server classifier auto-runs safe calls); `--sandbox enabled/disabled`; `--mode plan/ask` (read-only), `--plan`; `--approve-mcps`; `--trust` (workspace trust, needed headless). Allow/deny lists in `cli-config.json` `permissions` | TUI only | Through model variants (`claude-opus-5-5-high`, `gpt-5.6-sol-xhigh`, `-fast` suffix) or bracket params `--model 'claude-opus-4-8[context=1m,effort=high,fast=false]'` | `models`: id + display name ("Claude Opus 5.5 1M High"), current/default marked. No description. Context is in the name ("1M") |
| copilot | `--mode interactive/plan/autopilot`; `--allow-all`/`--yolo` (= tools+paths+urls); `--allow-all-tools`, `--allow-tool 'shell(git:*)'`, `--deny-tool` (deny always wins), `--available-tools`/`--excluded-tools`, `--allow-url`/`--deny-url`, `--assisted-approval` (LLM judge). In `-p`/autopilot anything that would prompt is **denied** | Yes in TUI (`/permissions`, `/allow-all`, `/model`, effort applies from the next request) | `--reasoning-effort none/minimal/low/medium/high/xhigh/max` ("supported levels depend on the model") | Interactive `/model` only. Usage records carry `modelDisplayName` and `maxPromptTokens`. No headless catalog found |

### Key caveats

1. **Exit codes are unreliable** for `cursor-agent status` and `grok models`: both exit 0 when logged out, so parse the output. `claude auth status` and `codex login status` do exit 1 when logged out.
2. **Logged-out `codex exec` does not fail fast.** It retries the websocket 5× with `401 Unauthorized` `error` events. Check `codex login status` first.
3. **Keychain-global credentials** (cursor `cursor-access-token`, agy `gemini/antigravity`, copilot falling back to the `gh` login) mean a config-dir override alone does **not** isolate accounts on macOS. Claude (per-config-dir storage plus token env), Codex (`CODEX_HOME`) and Grok (`GROK_HOME`, file-based) isolate cleanly.
4. **Copilot picked up a login even with an empty `COPILOT_HOME` and `GH_CONFIG_DIR`** and with token env vars unset. It ran a model call on the GitHub account. The most likely source is the `gh:github.com` Keychain item. For a per-account Copilot backend, pass `COPILOT_GITHUB_TOKEN` explicitly.
5. **Plan usage headless**: available for Claude (OAuth usage endpoint, undocumented/internal), Codex (app-server `account/rateLimits/read`, a supported protocol) and Copilot (cached `copilot_internal/user`-style response on disk; the endpoint name is inferred, not confirmed in the binary). Grok shows plan usage only in the TUI. Cursor and agy have internal RPCs only (Connect/gRPC-ish, undocumented).
7. claude2's setup-token: `loginExpiresAt:null`. `claude auth status` cannot show expiry for it; a revoked token only surfaces at call time.

### MCP tool-call timeout per session

`ask_user` blocks until the user answers, so each agent's MCP client must wait longer than the hub (30 min by default; Syre hands agents 40 min as `tool_timeout_seconds`). Where an agent's limit can't be raised from the session, the hub returns "still open" just before that limit and delivers the answer later in a `[Syre] note` (`agentMCPCallLimits` in `internal/controller/questions.go`).

| Agent | Per-session setting | Default limit | What Syre does |
|---|---|---|---|
| claude | `MCP_TOOL_TIMEOUT` env (ms) and the per-server `timeout` (ms) in `--mcp-config` | 60 s with no response bytes. Even with both set to 40 min, an Orchestrator chat on 2026-12-04 had two `ask_user` calls fail with "transport dropped mid-call" after 120 s and 360 s; cause in the CLI not found | Sets both, and falls back to the note at 100 s |
| codex | `mcp_servers.<name>.tool_timeout_sec` in the thread config | 60 s | Sets it |
| copilot 1.0.117 | `timeout` (ms) on a server passed with `--additional-mcp-config <json or @file>`. Servers from ACP `session/new` ignore extra fields (`timeout`, `_meta`) | about 180 s for ACP `session/new` servers | Passes its servers in a private `@file` with `timeout`, and none in `session/new` |
| grok 1.0.92 | None. `tool_timeout_sec` works only in config files (`$GROK_HOME/config.toml`, or a project's `.grok/config.toml` once the folder is trusted). `GROK_CONFIG`/`GROK_CONFIG_PATH` can't set `mcp_servers`, ACP `session/new` entries ignore `toolTimeoutMs` (top level or `_meta`), and a timeout-only config entry doesn't merge into an ACP-supplied server of the same name | 6000 s (documented), so no limit is needed | Nothing |
| cursor-agent | None | 60 s (fixed in its MCP SDK) | Note fallback at 55 s |
| agy | None from the session (user config only) | 180 s | Note fallback at 170 s |

How copilot and grok were checked (2026-11-28) with a tiny Streamable-HTTP MCP server whose `wait` tool sleeps N seconds, driven over ACP:
- **copilot.** In `session/new`, a 75 s call completed but a 1900 s call was cancelled at 180 s (`notifications/cancelled` "request timeout", and the agent saw `MCP error -32001: Request timed out`). Adding `"timeout":20000` to the ACP entry changed nothing (a 40 s call completed). With `--additional-mcp-config`, `"timeout":20000` cut a 40 s call at 20 s, `300000` let a 240 s call complete, and `2400000` let a 1900 s call complete. Headers were passed as given.
- **grok.** It ran out of balance (HTTP 402), so the model was replaced by a fake OpenAI Chat Completions endpoint, set up as a custom model in a scratch `GROK_HOME`, that answers with a `use_tool` call to `slow__wait`. With `tool_timeout_sec = 3` in that `config.toml`, a 10 s call failed with "MCP tool 'wait' timed out after 3 seconds". None of the per-session routes above changed a 10 s call. An ACP-supplied server's 2460 s call (41 min) completed.

---

## 1. claude (primary)

**Binary/version.** `~/.local/bin/claude` → `~/.local/share/claude/versions/2.1.330` (Mach-O arm64). `claude --version` → `2.1.330 (Claude Code)`.

**Auth status (no side effects).**
```
$ claude auth status          # --json is the default; --text available
{ "loggedIn": true, "authMethod": "claude.ai", "apiProvider": "firstParty",
  "configDirectory": "~/.claude", "loginExpiresAt": "2026-12-02T16:36:22.418Z",
  "storedClaudeAiLogin": true, "planTier": "max_20x", ... }      exit 0
$ claude auth status --text
Login method: Claude Ultra account ... Sign-in ends: between 2026-11-29 and 2026-12-02
```
Logged out (empty `CLAUDE_CONFIG_DIR`): `{"loggedIn": false, "authMethod": "none", ...}` **exit 1**. Text form: `Not logged in. Run claude auth login to authenticate.`
`claude -p` logged out: result `{"is_error": true, "result": "Not logged in · Please run /login", "terminal_reason": "api_error"}`, exit 1.

**Credential storage.**
- macOS Keychain generic password, service **`Claude Code-credentials`** (login keychain; created 2026-09-24, modified 2026-11-03). Only metadata was read (no `-w`/`-g`).
- Also `~/.claude/.credentials.json` exists (mode 600). Structure: `claudeAiOauth{accessToken, refreshToken, expiresAt(ms epoch), refreshTokenExpiresAt(ms), scopes[7], subscriptionType, subscriptionTypeSource, rateLimitTier}` and `mcpOAuth{<server>|<hash>: {serverName, serverUrl, accessToken, discoveryState, clientId, redirectUri}}`.
- `~/.claude.json`: `oauthAccount{accountUuid, emailAddress, organizationUuid, billingType, seatTier, planDisplayName, organizationRateLimitTier, userRateLimitTier, hasExtraUsageEnabled, …}`, `additionalModelOptionsCache`, `additionalModelCostsCache` (keys = model IDs).

Re-login: `claude auth login [--claudeai|--console|--sso]` (browser OAuth). Long-lived subscription token: `claude setup-token`.

**Models.** `--model` takes aliases `default`, `opus`, `sonnet`, `haiku`, `fable` or full IDs. The full list with metadata comes **without a prompt** from the SDK `initialize` control request:
```
(echo '{"type":"control_request","request_id":"r1","request":{"subtype":"initialize"}}'; sleep 8) \
 | claude -p --input-format stream-json --output-format stream-json --verbose
```
The response has `models[]`, `account{email, organization, subscriptionType, apiProvider}`, `current_permission_mode`, `commands`, `agents`, and more. Models seen:

| value | resolvedModel | displayName | description | effort levels |
|---|---|---|---|---|
| default | claude-opus-5-5 | Default (recommended) | Opus 5.5 · Best for everyday, complex tasks | low…max |
| opus | claude-opus-5-5 | Opus 5.5 | For complex work and everyday tasks | low,medium,high,xhigh,max |
| fable | claude-fable-5-2 | Fable 5.2 | For your toughest challenges | low…max |
| sonnet | claude-sonnet-5-5 | Sonnet 5.5 | Most efficient for simpler tasks | low…max |
| haiku | claude-haiku-5-5 | Haiku 5.5 | Fastest for quick answers | low…max |
| claude-fable-5-1, claude-fable-5, claude-opus-5, claude-sonnet-5, claude-opus-4-8, claude-opus-4-7 | | | | low…max |
| claude-opus-4-6, claude-sonnet-4-6 | | | | low,medium,high,max |
| claude-haiku-4-5-20251001 | | Haiku 4.5 | | (no effort) |

Per-model flags: `supportsAdaptiveThinking`, `supportsFastMode`, `supportsAutoMode`, `supportsThinkingOff`.

**Usage/quota.**
- Endpoint in the binary: `/api/oauth/usage` on `https://api.anthropic.com`, with variants `?skip_spend=1` and `?at_wall=1…`. It is called with `Authorization: Bearer <oauth access token>`. The OAuth beta header string in the binary is `oauth-2025-04-20`.
- Response buckets (binary strings): `five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet`, `seven_day_oauth_apps`, `seven_day_cowork`, `seven_day_overage_included`, plus `model_scoped[{display_name,…}]`. Each has `utilization` (percent) and `resets_at`.
- Claude Code maps this into the **statusline stdin JSON** as `rate_limits.five_hour.{used_percentage,resets_at}` and `rate_limits.seven_day.{…}` (`resets_at` is epoch seconds), plus `spend_limit` for gateway users.
- **stream-json** emits `{"type":"rate_limit_event","rate_limit_info":{status, resetsAt, rateLimitType, utilization, overageStatus, isUsingOverage, unifiedRateLimitFallbackAvailable}, uuid, session_id}` whenever the info changes. This is headless and free if you are already running a session.
- `/usage` in the TUI is interactive. A third-party tool can call the endpoint with the stored OAuth access token (refreshing it as needed). The endpoint is undocumented and internal.

**Multi-account.** `CLAUDE_CONFIG_DIR=<dir>` (separate `.claude.json`, projects and credentials; `claude auth status` reports `configDirectory`). Alternatively `CLAUDE_CODE_OAUTH_TOKEN=<setup-token>`.

**Headless.** `claude -p "<prompt>" --output-format stream-json --verbose [--include-partial-messages] [--input-format stream-json --replay-user-messages] [--session-id <uuid>] [-r <id>] [--model X] [--effort Y] [--permission-mode Z] [--mcp-config a.json …] [--strict-mcp-config] [--json-schema] [--max-budget-usd] [--no-session-persistence] [--bare]`.
- Message types: `system` (subtypes `init`, `hook_started`, `hook_response`, `commands_changed`), `assistant`, `user`, `stream_event` (partials), `rate_limit_event`, `result` (`is_error`, `result`, `usage`, `total_cost_usd`, `terminal_reason`), `control_request`/`control_response`.
- Note: `--bare` ignores OAuth and Keychain (API key only), so **do not use `--bare`** in subscription mode.

**Session store (2.1.33x, used by observed sessions).**
- `<config dir>/projects/<cwd with every non-alphanumeric as '-'>/<session id>.jsonl` is the transcript, one record per line. `user` records hold prompts (a string or text blocks) and tool results. `assistant` records hold one content block each (`thinking`, `text`, `tool_use`), and every block of a message repeats its `message.id`, `model`, `usage` and `stop_reason` (`tool_use`, `end_turn`, …). `system` has `turn_duration`, `stop_hook_summary`, `compact_boundary` and `local_command`. `ai-title` carries the session title. Noise types include `attachment`, `api-request*`, `data-flow-records` and `file-history-snapshot`. Slash commands are `user` records starting `<command-name>` or `<local-command-…>`, with an `isMeta` caveat before them. An interruption is a user text `[Request interrupted by user…`. Sub-agents write under `<session id>/subagents/`.
- `<config dir>/sessions/<pid>.json` is written by every running claude, interactive or `-p`: `pid`, `sessionId`, `cwd`, `startedAt` (ms), `kind`, `entrypoint` (`cli`, `sdk-cli`), `status` (`busy`, `shell`, `idle`, `waiting`) and `waitingFor` (`input needed`, `dialog open`, `approve <tool>`, …). A permission prompt writes no transcript record of its own, so this file is the only place that state shows; the call it asks about is the assistant `tool_use` already in the transcript with no `tool_result` yet, which is how Syre finds an observed prompt's pending call (the record order is from recorded transcripts; it has not been checked against a prompt held open live). A crashed process can leave its file behind: check that the PID is alive and started before `startedAt`.
- Present on macOS, Linux and Windows. The Windows `claude2.cmd` wrapper sets `CLAUDE_CONFIG_DIR=%USERPROFILE%\.claude2` like the bash one.

## 2. claude2 (second Claude subscription)

`~/.local/bin/claude2` is a bash script (3300 bytes):
- Config dir `${CLAUDE_CONFIG_DIR_OVERRIDE:-~/.claude2}`. It symlinks shared items from `~/.claude`: `settings.json`, `settings.local.json`, `CLAUDE.md`, `keybindings.json`, `orca-agent-view.json`, `hooks`, `skills`, `plugins`. It creates private runtime dirs (projects, sessions, …).
- Token source order: `CLAUDE2_CODE_OAUTH_TOKEN` env, then file `${CLAUDE2_OAUTH_TOKEN_FILE:-~/.claude2-oauth-token}` (mode 600, 109 bytes; it enforces 600), then `CLAUDE2_ANTHROPIC_API_KEY`. With none of these it prints `claude2: no token — set CLAUDE2_CODE_OAUTH_TOKEN or put one in …` and exits 1.
- It execs `env -u CLAUDE_CODE_OAUTH_TOKEN -u ANTHROPIC_API_KEY CLAUDE_CONFIG_DIR=~/.claude2 CLAUDE_SECURESTORAGE_CONFIG_DIR=~/.claude2 CLAUDE_CODE_TMPDIR=/var/tmp/claude2-$UID TMPDIR=… CLAUDE_CODE_OAUTH_TOKEN=<token> ~/.local/bin/claude "$@"`.
- Status: `claude2 auth status` → `{"loggedIn": true, "authMethod": "oauth_token", "configDirectory": "~/.claude2", "loginExpiresAt": null}`. There is no email, plan or tier, because a setup-token carries no profile.
- `~/.claude2/` has its own `.claude.json`, no `.credentials.json`, and no separate Keychain item. Only `Claude Code-credentials` exists, because auth comes from the env token.
- Syre pattern: one "Claude account" = `{CLAUDE_CONFIG_DIR, CLAUDE_CODE_OAUTH_TOKEN?}`. Usage polling for setup-token accounts may not work (scope); `rate_limit_event` from sessions still works.

## 3. codex

**Binary/version.** `~/.local/bin/codex` → `~/.codex/packages/standalone/current/bin/codex` (release `0.171.0-aarch64-apple-darwin`, with `codex-exec-server` and `codex-code-mode-host`). `codex-cli 0.171.0`.

**Auth status.**
```
$ codex login status       → "Not logged in"   exit 1   
```
- There is no `~/.codex/auth.json` and no Keychain item `Codex Auth` (lookup returned "could not be found").
- Storage: `$CODEX_HOME/auth.json` (keys `OPENAI_API_KEY`, `tokens{id_token, access_token, refresh_token, account_id}`, `last_refresh`, from binary strings). Or the OS keyring, depending on `cli_auth_credentials_store` (`file`/`keyring`/`auto`).
- app-server `account/read` while logged out → `{"account": null, "requiresOpenaiAuth": true}`. When logged in: `{type:"chatgpt", email, planType, workspaceName}`. `planType` enum: free, go, plus, pro, prolite, promax, team, business, enterprise, edu, ….
- Logged-out `codex exec --json`: `thread.started`, `turn.started`, then `{"type":"error","message":"Reconnecting... 2/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header, url: wss://api.openai.com/v1/responses …)"}` ×5, then failure.
- Re-login: `codex login` (browser), `codex login --device-auth`, `--with-api-key`, `--with-access-token` (stdin). `codex logout`.

**Models.**
- `codex debug models` prints the raw catalog JSON offline (`{"models":[{slug, display_name, description, default_reasoning_level, supported_reasoning_levels[{effort,description}], visibility, context_window, max_context_window, …}]}`). The cache file when logged in is `$CODEX_HOME/models_cache.json` (string in binary).
- app-server `model/list` (works logged out) → `data[]{id, model, displayName, description, isDefault, defaultReasoningEffort, supportedReasoningEfforts[], hidden, inputModalities, serviceTiers, …}`.
- Listed models: gpt-6.2-sol (default; "Fast, go-to model for coding and everyday work."), gpt-6.2-astra ("Our most capable model…"), gpt-6-astra, gpt-6.1-sol, gpt-6.1-terra, gpt-6-sol, gpt-6-luna, gpt-5.6-sol, gpt-5.6-terra, gpt-5.6-luna, gpt-5.5. Hidden: gpt-daybreak-blue/red-latest, codex-auto-review.

**Usage/quota.**
- app-server request `account/rateLimits/read` → `GetAccountRateLimitsResponse` with `RateLimitSnapshot{limitId, limitName, planType, primary, secondary, credits{hasCredits, unlimited, balance}, rateLimitReachedType, individualLimit}`. Each window is `RateLimitWindow{usedPercent:int, windowDurationMins, resetsAt:epoch}` (primary is about 5 h, secondary weekly). Push notification: `account/rateLimits/updated`. Also `account/tokenUsage`.
- Backend endpoints in the binary: `chatgpt.com/backend-api/wham/usage` (plus `wham/rate-limit-reset-credits`).
- Older rollouts JSONL carried `token_count` events with `rate_limits.primary/secondary{used_percent, window_minutes, resets_at}`. Sessions now live in `~/.codex/state_5.sqlite` (`threads` table, 0 rows here).
- Headless and supported: run `codex app-server` (stdio JSON-RPC) per account. The schema is self-describing: `codex app-server generate-json-schema --out DIR` / `generate-ts`.

**Multi-account.** `CODEX_HOME=<dir>` (config.toml, auth.json, sqlite state). The Keychain store may be shared, so use `cli_auth_credentials_store="file"` per home for isolation.

**Headless.**
- `codex exec --json [--model M] [-c model_reasoning_effort=high] [-s workspace-write] [--skip-git-repo-check] [--ephemeral] [-o last.txt] [--output-schema f] "<prompt>"` emits JSONL `thread.started`, `turn.started`, `item.started/updated/completed`, `turn.completed` (usage), `turn.failed`, `error`. `codex exec resume`.
- Richer: `codex app-server` with `thread/start` and `turn/start` (per-turn model, effort, approvalPolicy, sandboxPolicy), approval requests as server→client JSON-RPC (`CommandExecutionRequestApproval`, `FileChangeRequestApproval`), and `DynamicToolCall` (client-provided tools).
- MCP: `-c 'mcp_servers.syre.command="…"' -c 'mcp_servers.syre.args=[…]'` or `codex mcp add`.

**Session store (0.166–0.172, used by observed sessions).**
- `$CODEX_HOME/sessions/YYYY/MM/DD/rollout-<local time>-<session id>.jsonl` (local-date day dirs), one record per line: `{timestamp, ordinal, type, payload}`.
- `session_meta` carries `id`, `cwd`, `originator` (`codex-tui`, `codex_exec`, …), `cli_version` and `source`; `turn_context` carries `model`.
- `event_msg` payloads: `task_started`, `task_complete`, `turn_aborted`, `token_count`, `thread_settings_applied`, and `item_completed` with an `item` of type `UserMessage`, `AgentMessage` (`phase` `commentary` or `final_answer`), `CommandExecution` (`command` argv, `aggregated_output`, `exit_code`, `status`), `Reasoning`, `ImageView` or `Extension`.
- `response_item` payloads: `message`, `reasoning`, and the model's tool calls: `custom_tool_call` (`name` `exec`, a JavaScript cell such as `tools.exec_command({cmd:"…"})`; or `apply_patch` with the patch text) and `function_call` (`name`, JSON `arguments`; `wait` polls a long cell), each answered by a `*_output` with the same `call_id`. `token_usage_record` carries `response_id` and `usage` (`input_tokens` includes `cached_input_tokens`).
- No item is written when a command *starts*: a running command shows as a tool call without its output yet. Approval requests are not written.
- A running codex keeps its rollout open (seen in `/proc/<pid>/fd` on Linux). There is no pid or status file.

## 4. grok

**Binary/version.** `~/.grok/bin/grok` → `../downloads/grok-macos-aarch64`. `grok 1.0.92 (b06756fd6256) [stable]`. Docs: `~/.grok/README.md` (113 KB).

**Auth status.**
```
$ grok models
You are logged in with grok.com.
Default model: grok-4.5
Available models: grok-4.7, grok-4.7-build-fast, grok-4.6, * grok-4.5 (default)     exit 0
GROK_HOME=<empty> grok models → "You are not authenticated." + fallback list (grok-4.6, grok-4.5)   exit 0 (!)
GROK_HOME=<empty> grok -p "…" --output-format json →
 {"type":"error","message":"Not signed in. To authenticate without a browser, run:\n  grok login --device-code\n\nAlternatively, set the XAI_API_KEY environment variable or run `grok login` on a machine with a browser."}   exit 1
```
- File `~/.grok/auth.json` (600): `{"<issuer>::<uuid>": {key, auth_mode:"oidc", create_time, user_id, email, first_name, profile_image_asset_id, principal_type:"User", principal_id, team_id, team_zero_data_retention, coding_data_retention_opt_out, coding_data_team, refresh_token, expires_at:"2026-11-23T11:55:18Z", oidc_issuer:"https://auth.x.ai", oidc_client_id}}`. `expires_at` is short-lived (hours); a refresh token is present.
- `grok models` also refreshes `models_cache.json` over the network (a minor side effect).
- Re-login: `grok login` (browser) or `grok login --device-auth`/`--device-code`; `grok logout`; `grok agent --reauth`. For enterprise: `GROK_AUTH_PROVIDER_COMMAND`, OIDC env.

**Models.** `grok models` (text). `~/.grok/models_cache.json`: `{fetched_at, grok_version, auth_method:"session", origin:"https://cli-chat-proxy.grok.com/v1/models", identity, etag, models{<id>: {info{id, model, model_family, base_url, name, description, context_window, context_windows[], reasoning_effort, supports_reasoning_effort, reasoning_efforts[{id,value,label,description,default}], hidden, supported_in_api, agent_type, …}, api_key, env_key, api_base_url}}}`.
- grok-4.7 "Grok 4.7", ctx 256000, efforts xhigh/high*/medium/low.
- grok-4.7-build-fast "Grok 4.7 Fast", same efforts.
- grok-4.6, same efforts.
- grok-4.5, high*/medium/low.

**Usage.** `grok usage` / `grok usage --json` → `Error: grok usage can't show your plan's usage here yet. Run /usage inside grok instead.` exit 1 (help says it "needs Grok's background service"; no leader was running). `grok usage <SESSION_ID> [TURN]` reads the persisted per-session token and cost usage. Plan usage is TUI `/usage` only. The binary has a `billing` extension (`billing/usage`), but no documented headless route. → **No headless plan quota for grok today.**

**Multi-account.** `GROK_HOME` (documented: "Override config directory (default: ~/.grok)"). The `auth.json` key format `issuer::uuid` suggests it can hold several identities.

**Headless.** `grok -p "<prompt>" --output-format streaming-json [--include-partial-messages] [-m model] [--effort high] [--permission-mode …|--always-approve] [-s <session-uuid>] [-r id] [--max-turns N] [--json-schema]`.
- streaming-json events: `{"type":"text","data":…}`, `{"type":"thought","data":…}`, `{"type":"end","stopReason":"EndTurn","sessionId":…,"requestId":…}`, `{"type":"error","message":…}`. `json` gives a single `{text, stopReason, sessionId, requestId}`. There is also `streaming-messages-json`.
- ACP: `grok agent stdio` (JSON-RPC, ACP; extension methods `x.ai/auth/info`, `x.ai/auth/check_subscription`, …). Also `agent serve`/`headless` (WebSocket).
- MCP: there is no per-run flag. Use `[mcp_servers.<name>]` in `$GROK_HOME/config.toml`, `grok mcp add`, or a project `.mcp.json` (Claude-compatible). It also reads `~/.claude.json` MCP servers. Per run: a temporary `GROK_HOME`, or `.mcp.json` in the cwd.
- MCP tool-call timeout: `tool_timeout_sec` (default 6000 s) and `tool_timeouts` per tool, in config files only. No per-session route was found (verified 2026-11-28); see [the per-session timeout table](#mcp-tool-call-timeout-per-session).

**Session store (1.0.92, used by observed sessions).** Documented in `~/.grok/docs/user-guide/17-sessions.md`.
- `$GROK_HOME/sessions/<url-encoded cwd>/<session id>/` (a `.cwd` file names the cwd when the encoded name is too long).
- `updates.jsonl` is the ACP update stream: `{timestamp, timestamp_us, method, params: {sessionId, update}}`. `session/update` carries `user_message_chunk`, `agent_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update`, `plan` and `current_mode_update`.
- `_x.ai/session/update` carries `turn_completed` (`prompt_id`, `stop_reason` `end_turn`/`cancelled`/`error`, `usage` with `inputTokens` including `cachedReadTokens`), `hook_execution` (`event_name` `session_start`, `user_prompt_submit`, `pre_tool_use`, `post_tool_use`, `stop`, `session_end`, …), `retry_state`, `task_backgrounded`/`task_completed`, `subagent_spawned`/`subagent_finished`, `session_recap`, compaction and memory records.
- `summary.json` holds `info.cwd`, `session_summary` (the generated title), `current_model_id` and timestamps. `active_sessions.json` stayed `[]` during a headless run.
- Every build whose store was seen writes `turn_completed` right after the turn's last record, a Ctrl-C included (`stop_reason: cancelled`): 272 sessions on two machines from 2026-08-16 (builds up to 1.0.30, Windows' installer build) to 1.0.106, checked 2026-12-08. The 0.2.112 build (July 2026) names the same `turn_completed` update. Builds before 0.2.112 were not seen. Older builds wrote no `timestamp_us` and no `hook_execution` records. Permission prompts are not written.

## 4b. grok 2.0 (Grok Build, the unified channel; checked 2026-11-30)

Same binary as grok 1.0.96 stable (`grok --version`: `2.0.5 (…, public 1.0.96) [unified]`);
`~/.grok/channel-switch.json` (`"channel": "unified"`, `"rollout": true`) records the switch,
and `grok` links to `~/.grok/downloads/agent-host-2.0.5-<os>-<arch>`, so macOS names the
process `agent-host-2.0.5` (argv[0] stays `grok`).

- **Login.** `grok login` opens a picker: "Sign in with Cursor" / "Sign in with Grok". Both go
  through cursor.com (`https://cursor.com/api/auth/login?…surface=grok-build&unified_login=1…`,
  no device code); success prints "Signed in as" / "Logged in as". It honours `BROWSER`.
  `~/.grok/auth.json` gains a `cursor::session` entry; the `https://auth.x.ai` one is no
  longer refreshed. No Keychain: grok's own login is that file, and its embedded Cursor
  worker runs with `AGENT_CLI_CREDENTIAL_STORE=memory` + `CURSOR_AUTH_TOKEN`.
- **Usage.** The plan is a merged Cursor plan (`GetPlanInfo` `isMerged`): Cursor's
  `DashboardService/GetCurrentPeriodUsage` with the `cursor::session` key gives it (weekly
  on Premium). cli-chat-proxy.grok.com answers that key 401.
- **ACP** (`grok agent stdio`). Plain model ids (grok-4.7, claude-opus-5-5, gpt-5.5, …) and
  a `reasoning_effort` config option. grok's own notifications moved from
  `_x.ai/session/update` to `_x.ai/session_notification` (same updates: subagent_spawned /
  subagent_finished, task_backgrounded / task_completed, turn_completed). A sub-agent's
  thoughts and tool calls stream as `session/update` under its own sessionId.
- **Sessions.** No `sessions/<cwd>/<id>/updates.jsonl` any more. Under `~/.grok/agent-host/`:
  `sessions/<id>/` (`meta.json`: sessionId, workspacePaths, title, latestRootBlobIdHex;
  `session.sqlite`: content-addressed blobs in `cursorDiskKV` under `agentKv:blob:<id>`,
  the cursor-agent message format; `usage.json`; `grok-session-model`),
  `session-leases/<id>.lock` (held by the grok process running it; first line its pid),
  `projects/<cwd slug>/agent-transcripts/<id>/<id>.jsonl` (appended live; sub-agents under
  `subagents/<child>/`, ending `{"type":"turn_ended"}`), and `projects/<slug>/terminals/<n>.txt`
  for background shells. A sub-agent's Task call reaches the store only when it ends.
  `--session-id` is still honoured by `--single` and the TUI.
- **Processes.** The TUI starts its agent host under a `/bin/sh -c` supervisor (`$0`
  `grok-agent-host-supervisor`) with a watcher subshell, then a node daemon that runs the
  tool shells.
- **2.0.15 (checked 2026-12-08, macOS).** `grok --version`: `2.0.15 (…, public 1.0.106)
  [unified]`; the lease's pid is a process named `grok`. The session dir gains
  `grok-session-effort` (model, effort), `grok-sandbox-profile`, `grok-system-prompt`,
  `grok-title-refresh`, `grok-last-active-at`, `grok-session-tally`, `memory-notice` and
  `grok-last-turn-summary` (a one-line summary written a few seconds after a turn ends);
  `grok-started-run` and the store are as before. A Shell call still running after its
  wait (`block_until_ms`, 30 s) moves to the background on its own: its result says
  `<task-id>N</task-id>`, `<output-file>…/terminals/N.txt</output-file>`,
  `<status>running</status>`, and its `providerOptions` carry
  `highLevelToolCallResult.outputDigest` (`isBackground: false`, `success.backgroundReason:
  SHELL_BACKGROUND_REASON_TIMEOUT`, `shellId`, `pid`). Its end reaches the model as a user
  message `<system-reminder>Background task "N" completed (exit code: 0).…`, with no
  `<user_query>`; the model takes a turn on it all the same.
- **MCP tool-call deadline:** not cursor-agent's fixed 60 s. Measured over ACP with an HTTP
  MCP tool that sleeps: 90 s and 200 s calls both completed (grok 1.x: 6000 s default), so
  Syre sets no ask_user limit for grok.

## 5. agy (Google Antigravity CLI)

**Binary/version.** `/opt/homebrew/bin/agy` (Mach-O, about 229 MB). `agy --version` → `1.5.14`. Data in `~/.gemini/antigravity-cli/` (settings.json, history.jsonl, conversations/, `log/cli-*.log`). Shared config in `~/.gemini/config/` (hooks.json, mcp_config.json, skills).

**Auth status.** No status subcommand (subcommands: acp, agent(s), changelog, install, mcp, mic-serve, models, plugin, remote-control, update).
- Evidence of login: Keychain generic password service **`gemini`**, account **`antigravity`** (modified 2026-11-23T06:17Z).
- Before the keyring loads, the log shows transient "You are not logged into Antigravity." lines. That is the logged-out message.
- Legacy `~/.gemini/oauth_creds.json` (Gemini CLI era) has `access_token, refresh_token, scope, token_type, id_token, expiry_date` (expired March 2026). It is not used by agy.
- Re-login: interactive first-run flow or the `/login` slash command (`/logout`). With `AGY_ADC_AUTH` set it uses Application Default Credentials ("To log out, please run `unset AGY_ADC_AUTH`"). `GEMINI_API_KEY` is supported, but some features say "not available with a Gemini API key".
- A cheap headless check: run `agy models` and look for a non-empty list. Its log calls `v1internal:fetchAvailableModels` only when authenticated.

**Models.** `agy models` (network; "Fetching available models..." then `id<TAB>Display Name`): gemini-4-neon-{low,medium,high,xhigh}, gemini-4-argon-{low,medium,high}, gemini-4-hydrogen-{low,medium,high,xhigh}, gemini-pro-orchestrator-neon ("Orchestrator (Neon)"), gemini-pro-orchestrator-g1-pro ("Orchestrator (Argon)"), gemini-3.8-flash-{low,medium,high}, claude-opus-5-5-{low,medium,high}, claude-sonnet-5-5-{low,medium,high}, gpt-oss-120b-medium. (The exit code was not captured reliably.)

**Usage.**
- The CLI polls `https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary` (854 calls in logs), with protos `QuotaSummary{Group,Bucket,ModelAvailability}`, `quota_buckets`.
- The built-in swarm skill describes `quota_remaining` and `quota_resets` per model, and "AI credits" (`useG1Credits` setting).
- Exhaustion in logs: `RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h27m4s.`
- `/quota` and `/usage` strings exist in the binary (interactive). There is no headless command. A third party could call the internal Code Assist endpoint with the user's Google OAuth token: undocumented and fragile.

**Multi-account.** Nothing documented for the main Google login: the Keychain item is per macOS user. `AGY_ACCOUNT=<name>` exists but selects among **plugin-connected provider accounts** (e.g. gh) for sandboxed commands, not the Antigravity login. Options are `AGY_ADC_AUTH` (point at different ADC/service-account creds) or `GEMINI_API_KEY`. HOME-override isolation was not tested.

**Headless.** `agy -p "<prompt>" --output-format stream-json [--input-format stream-json] [--model id] [--effort level] [--mode accept-edits|auto|plan] [--dangerously-skip-permissions] [--print-timeout 0] [--conversation id|-c] [--json-schema] [--settings '{…}']`. stream-json uses NDJSON with `type`, `session_id`, `result`, `usage`, `is_error`, `stop_reason`, `delta` fields (from Go struct tags; exact event list not captured). `agy acp` = ACP stdio server. MCP: `~/.gemini/config/mcp_config.json` `{"mcpServers":{…}}`, `agy mcp add/remove/list`.

**Session store (gap).** `~/.gemini/antigravity-cli/conversations/<id>.db` is SQLite: `trajectory_meta`, `steps` (`step_type`, `status`, protobuf `step_payload`, `metadata`, …), `gen_metadata` and `trajectory_metadata_blob` (protobuf, with the workspace URI). The step protobufs are undocumented, so observed sessions don't read agy's store yet (SYR-JHBB5-agy-store). agy sessions started outside Syre show through the process scan: present, with a CPU-based working or idle status.

**Step map (SYR-JHBB5, 2026-11-28, agy 1.5.x, 77 conversations plus a live run).** The blobs decode without a schema (plain protobuf wire format). In `step_payload`, field 1 repeats the step type and field 4 the status; field 5 holds the step: 5.1 created (seconds, nanos), 5.6 started, 5.7/5.8 finished, 5.3 a small kind number, 5.35 a step id.

| `step_type` | What it is | Where the text is |
|---|---|---|
| 14 | user input (first step of a turn) | field 2: the prompt as typed; nested: the system prompt (e.g. the Orchestrator's) |
| 15 | model turn ("planner response") | field 3: a thinking summary; field 4 (repeated): tool calls it asked for (4.1 call id, 4.2 tool name, 4.3 JSON args); 5.9: token counts |
| 132 | tool call and its result | 5.4.1 call id, 5.4.2 tool name (`mcp_syre_backlog`, `run_command`, …), 5.4.3 JSON args; result nested |
| 101 | a system reminder injected into the turn | field 1: text, field 3: its name (`work_efficiently_reminder`) |
| 17 | an engine error, retried | 2: "API error (attempt 1): …" |
| 23 | rare, not identified (4 of 7,100 steps) | |

`status`: 3 done (98%), 6 cancelled (no details), 7 failed (`error_details` holds the message, e.g. an edit whose target text was not found). A turn ends with a type-15 step that asks for no tool calls.

**Writes as it goes (agy 1.5.19).** An earlier check (1.5.14) saw a turn's steps written together at its end. On 1.5.19, polling every 2 s during `agy -p` running `sleep 20`: the prompt (14) at 6 s, the model's request (15, done) and the tool step (132, status **2 running**) at 10 s, the next model step at **8 generating** at 22 s, then everything 3. Rows are updated in place, so a reader takes the finished prefix once and re-reads the first unfinished step. Exact paths: 14 prompt 19.2; 15 text 20.1, thinking summary 20.3, tool calls 20.7 (1 id, 2 name, 3 JSON args), tokens 5.9 (2 in, 3 out); 132 call 5.4 (1, 2, 3), `toolSummary` among 140.1's key/values, result 140.2.1; failed steps' message in `error_details` field 2; every step's creation time 5.1; the workspace URI at `trajectory_metadata_blob` field 7; the model in `gen_metadata`. `parent_references` was empty in all 80 local conversations (sub-agents aren't separate files). Syre's own `agy acp` chats are stored here under their ACP session id.

**Opening it.** While agy has a conversation open, its `-wal` and `-shm` exist and a read-only connection works. Once agy closes it they're deleted, and a read-only open fails ("unable to open database file") because SQLite can't create the `-shm`. With nothing writing, the observed source then opens it `immutable=1`. Some readers leave a 0-byte `-wal` behind, so only a WAL with data counts as a change.

**Verdict (built, SYR-EE2KX).** The observed agy source reads all of the above through syred's SQLite driver. Over the 80 local conversations it reads in 1.2 s: 95 prompts, 197 replies, about 4,900 tool calls, 198 turn ends, usage and models. Live it shows running, idle at the turn's end, and done when agy exits. Field numbers are not a public contract: the decoder takes what parses and skips the rest.

**Run status and titles (agy 1.5.25, 2026-12-07).** `<dir>/conversation_summaries.db` (SQLite, WAL, GORM-declared) holds one row per conversation: `title` (generated some time after the first prompt), `step_count`, `status`, `not_fully_idle`, `last_modified_time`, `parent_conversation_id`, `agent_name` and more; those are all `NOT NULL` except the text primary key `conversation_id`. `status` is the name of agy's `CascadeRunStatus`: `CASCADE_RUN_STATUS_UNSPECIFIED`, `IDLE`, `RUNNING`, `CANCELING` or `BUSY` (the strings in the binary); rows older agy wrote have `""`. `not_fully_idle` (a boolean stored as an integer) sits beside agy's background-task and running-sub-agent counts. The row is written lazily: of 155 local conversations, 136 had `step_count` equal to their `steps` rows and 19 lagged by 10 to 322 steps (two never past step 0), all `IDLE`; none was ahead. agy's own log shows the same race on its update stream ("Ignoring IDLE update at 0 steps; it predates the sent message"). The observed source reads the status only when the row's `step_count` covers the conversation's steps (a Ctrl-C ends a run without writing a step, so that is how it is seen), and the title always.

## 6. cursor-agent (history: replaced by grok 2.0 on 2026-11-30, no longer supported)

**Binary/version.** `/opt/homebrew/bin/cursor-agent` → `/opt/homebrew/Caskroom/cursor-cli/2026.11.19-f005e9d/dist-package/cursor-agent` (bash launcher plus bundled node and JS). `--version` → `2026.11.19-f005e9d`. `cursor-agent about` reports CLI Version `2026.11.22-e9042b2`, Subscription Tier <tier>, Model Auto.

**Auth status.**
```
$ cursor-agent status --format json
{ "status":"authenticated","isAuthenticated":true,"hasAccessToken":true,"hasRefreshToken":true,
  "userInfo":{"email":…,"userId":…,"firstName":…,"lastName":…,"teamId":…,"teamName":…,"createdAt":…} }
logged out: {"status":"unauthenticated","isAuthenticated":false,"hasAccessToken":false,"hasRefreshToken":false,"message":"Not logged in"}   exit 0 (!)
logged-out -p: "Error: Authentication required. Please run 'agent login' first, or set CURSOR_API_KEY environment variable."  exit 1
```
- Storage: macOS Keychain services **`cursor-access-token`** and **`cursor-refresh-token`**. `AGENT_CLI_CREDENTIAL_STORE=file` switches to `$HOME/.cursor/auth.json`; `memory` is also allowed.
- Config: `$CURSOR_CONFIG_DIR` → `$XDG_CONFIG_HOME/cursor` → `~/.cursor` (`cli-config.json`: permissions{allow,deny}, model{modelId, displayName, …}, selectedModel, privacyCache, …).
- Re-login: `cursor-agent login` (`NO_OPEN_BROWSER=1` to suppress the browser), `logout`. `--api-key`/`CURSOR_API_KEY` is a Cursor user/service API key, billed against the Cursor plan.

**Models.** `cursor-agent models` or `--list-models` gives 168 lines like `claude-opus-5-5-high - Claude Opus 5.5 1M High`, `auto - Auto (current, default)`. They cover Claude (opus-5-5, opus-5, opus-4-8, sonnet-5, fable-5-2 with low…max, `-fast`, `-thinking` variants), GPT (5.3-codex, 5.5, 5.6-sol/luna), Gemini 4 (neon/carbon/hydrogen/argon), cursor-grok-4.5/4.6, and composer-2.5. There is no JSON format and no descriptions.

**Usage.** No CLI command found. The bundled client defines `aiserver.v1.DashboardService/GetCurrentPeriodUsage` (request: `team_id?`, `include_pooled_usage?`, `personal_scope?`):
- Response: `billing_cycle_start`, `billing_cycle_end`, `plan_usage{total_spend, included_spend, bonus_spend, remaining, limit, auto_spend, api_spend, auto_limit, api_limit, auto_percent_used, api_percent_used, total_percent_used}`, `spend_limit_usage{individual_used/remaining/limit, pooled_*}`, `display_message`.
- Also `GetPlanInfo` and `GetAggregatedUsageEvents`.
- Endpoint base is `https://api2.cursor.sh` (Connect RPC) with the access token. This is internal and undocumented.
- Checked 2026-11-28 (enterprise team account): `POST /aiserver.v1.DashboardService/GetCurrentPeriodUsage` with `Authorization: Bearer <access token>`, `Connect-Protocol-Version: 1`, JSON body. Body `{}` answers only `displayThreshold`; `{"includePooledUsage":true}` answers `planUsage{autoPercentUsed, apiPercentUsed, totalPercentUsed}` and `spendLimitUsage{limitType:"team", overallUsed, overallLimit, pooledUsed}`. Times are Unix ms strings, int64 fields may be quoted. A bad token gets 401 `{"code":"unauthenticated"}` with `ERROR_NOT_LOGGED_IN`. `GetPlanInfo` (`{}`) gives `planInfo{planName, price, billingCycleEnd}`. Syre reads usage this way first (`internal/worker/chat/cursor_usage.go`, SYR-3SR3E) and falls back to cursor.com's dashboard API.

**Multi-account.** `CURSOR_CONFIG_DIR` alone is not enough on macOS (global Keychain items). Use `AGENT_CLI_CREDENTIAL_STORE=file` + `HOME=<per-account>` (auth file path is `$HOME/.cursor/auth.json`), or per-account `CURSOR_API_KEY`. `CURSOR_DATA_DIR` moves projects/chats data.

**Headless.** `cursor-agent -p "<prompt>" --output-format stream-json [--stream-partial-output] [--model id] [--force|--yolo] [--trust] [--approve-mcps] [--workspace dir] [--resume chatId]`. `create-chat` returns a chat ID. stream-json message `type`s: `system` (subtype `init`), `user`, `assistant`, `thinking`, `tool_call`, `result` (subtype `success`). MCP: `.cursor/mcp.json` in the workspace or `$CURSOR_CONFIG_DIR/mcp.json`; `cursor-agent mcp list/list-tools/enable/disable/login`. There is no per-run `--mcp-config` (a worker-only env `CURSOR_WORKER_MCP_CONFIG_JSON` exists).

**Session store (CLI).** `~/.cursor/chats/<workspace hash>/<chat id>/` holds `meta.json` (`cwd`, `createdAtMs`, `updatedAtMs`, `hasConversation`) and `store.db`, a SQLite file with `blobs(id, data)` (content-addressed messages as JSON `{role, content}`) and `meta(key, value)` (hex-encoded JSON). meta `0` holds `name` (the chat's title, "New Agent" until named), `latestRootBlobId` and, for a sub-agent's chat, `subagentInfo` (`parentAgentId`, `toolCallId`, `typeName`; such chats have no `meta.json`). The root blob is protobuf whose field 1 lists the message blob ids (sha256, hex in `blobs.id`) in order. Messages follow the AI SDK: `text`, `reasoning`, `redacted-reasoning` and `tool-call` (`toolName` Read, Grep, Glob, Shell, …, `args`) parts on assistant messages, `tool-result` parts on `tool` messages. A prompt is the `<user_query>` of a user message, next to a `<timestamp>` ("Friday, Nov 13, 2026, 7:54 PM (UTC-5)"); user messages without one are context the CLI injects (`<user_info>`, rules, reminders). Messages have no times of their own. The observed cursor source (SYR-JYEQC) reads it read-only through syred's pure-Go SQLite driver. cursor-agent runs as `node` (`node-MainThread` on Linux) with argv[0] set to its launcher, which is how the process scan and the source find it. A chat leaves a `… index.js worker-server` process running in its cwd after it exits, and that process holds no chat store. Chats Syre runs over ACP are kept in `acp-sessions/` instead.

## 7. copilot (GitHub Copilot CLI)

**Binary/version.** `~/.local/bin/copilot` (Mach-O). `GitHub Copilot CLI 1.0.114.` Home `~/.copilot`; cache `~/Library/Caches/copilot`.

**Auth status.** No status subcommand (only `login`; `/login`, `/logout`, `/user` in the TUI).
- Process log `~/.copilot/logs/process-*.log`: "gh CLI availability check completed", then "Signed in to https://github.com as <user>".
- `~/.copilot/config.json` (JSONC with `//` header) holds signed-in accounts when they are added with `copilot login`. Here it has only `firstLaunchAt`, so auth comes from the **GitHub CLI login** (Keychain `gh:github.com`). The CLI has no Keychain item of its own.
- Token precedence: `COPILOT_GITHUB_TOKEN` > `GH_TOKEN` > `GITHUB_TOKEN` > stored login (Keychain, or plaintext in config.json). Classic `ghp_` PATs are not supported; fine-grained PATs with "Copilot Requests" or gh/Copilot OAuth tokens are.
- `~/Library/Caches/copilot/copilot-user-cache.json` (JSONC): `copilotUserCache{"v1:<hash>": {schemaVersion, generation, retrievedAt, response{login, access_type_sku:"free_limited_copilot", copilot_plan:"individual", chat_enabled, endpoints{api, proxy, telemetry, …}, quota_reset_date:"2026-12-01", quota_reset_date_utc, quota_snapshots{chat|completions|premium_interactions: {entitlement, remaining, quota_remaining, percent_remaining, unlimited, overage_count, overage_permitted, has_quota, quota_reset_at, token_based_billing, timestamp_utc}}, token_based_billing, can_upgrade_plan, …}}}`. This is a cache of the Copilot user/entitlement response (shape matches GitHub's `copilot_internal/user`; the endpoint name is inferred).
- Logged-out probe: with `COPILOT_HOME` and `GH_CONFIG_DIR` empty and token env unset, it **still authenticated** and answered (my one prompt; 1 premium request, model gpt-6-luna via Auto). So true logged-out output was not observed. Docs: model calls fail with the service's message; re-login is `copilot login` (`--device-code`/`--web-flow`/`--with-token`).

**Models.** No headless list command. `/model` is interactive. The `--model` help gives no enum (`auto` allowed). In the probe the `session.auto_mode_resolved` event reported `availableModels:["gpt-6-luna"]` (Free tier). `COPILOT_MODEL` env. `--acp` (ACP) may expose models (not verified).

**Usage.**
- `copilot help billing` / `help limits`: `/usage` (TUI) shows Plan % used, used/limit AIC, reset, plus Session and Weekly rate-limit bars.
- Headless sources: the cache file above. `--usage-output-file f.json` (`totalNanoAiu`, `totalPremiumRequestCost`, `modelMetrics`, `agentMetrics`). JSONL `session.usage_record` events (`model, modelDisplayName, inputTokens, outputTokens, cacheRead/WriteTokens, reasoningTokens, cost, maxPromptTokens, copilotUsage{totalNanoAiu, tokenDetails[]}, reasoningEffort, isAuto, …`). `session.shutdown{totalPremiumRequests, modelMetrics}`.

**Multi-account.** `COPILOT_HOME` (config/state); several accounts per home via `/user`; per process `COPILOT_GITHUB_TOKEN`. `COPILOT_GH_HOST`/`GH_HOST` for GHE.

**Headless.** `copilot -p "<prompt>" --output-format json [-s] [--stream on|off] [--model m] [--reasoning-effort l] [--allow-all-tools|--allow-tool …] [--additional-mcp-config @file.json] [--session-id uuid|--resume id] [--usage-output-file f] [--no-custom-instructions] [--disable-builtin-mcps]`. JSONL events have the shape `{type, data, id, timestamp, parentId, ephemeral?}`: `session.start`, `session.mcp_server_status_changed`, `session.model_change`, `session.auto_mode_resolved`, `user.message`, `assistant.turn_start`, `assistant.message`, `assistant.turn_end`, `session.usage_record`, `session.usage_checkpoint`, `session.shutdown`. `--acp` = ACP server.

**MCP tool-call timeout (1.0.117, verified 2026-11-28).** See [the per-session timeout table](#mcp-tool-call-timeout-per-session). In short: servers passed in ACP `session/new` get a fixed timeout of about 180 s; servers passed with `--additional-mcp-config` honour their `timeout` field (milliseconds), so Syre passes its servers that way.

**Session store (1.0.114, used by observed sessions).** `$COPILOT_HOME/session-state/<session id>/`:
- `events.jsonl` has one event per line: `{type, data, id, timestamp, parentId}`.
  - Event types: `session.start` (`context.cwd`, `copilotVersion`), `session.model_change`, `session.auto_mode_resolved` (`chosenModel`), `user.message` (`content`), `assistant.turn_start`/`assistant.turn_end` (one per model call), `assistant.message` (`content`, `toolRequests`, `phase`), `tool.execution_start` (`toolName`, `arguments`, `toolTitle`) and `tool.execution_complete` (`success`, `result.content`, `shellExecution.exitCode`), `session.usage_record` (`inputTokens` including `cacheReadTokens`), `session.shutdown`, plus `hook.start`/`hook.end`.
  - Hooks are written after `session.shutdown` too.
- `inuse.<pid>.hold` is held by the running copilot (a pid file); `workspace.yaml` holds `cwd` and `name`.
- The process is a single-executable app: comm `MainThread`, argv[0] `copilot`.

## 8. gemini

Not installed (`which gemini` → not found). `~/.gemini` is now used by agy; the legacy `oauth_creds.json` there is stale (expired 2026-03).

## 9. opencode, kiro and pi (added 2026-12-07)

Checked from their releases on Windows (opencode, pi) and in WSL (kiro-cli, a Linux
binary), each run in a scratch home with no sign-in. None of the three was installed on
any of the user's machines, and no account was used: no prompt reached a model.

| | opencode 1.19.6 | kiro-cli 3.9.0 | pi 1.8.0 |
|---|---|---|---|
| Release | npm `opencode-ai` (its bin is the platform binary from `opencode-<os>-<arch>`, copied to `bin/opencode.exe` on Windows); also curl, brew, scoop | prod.download.cli.kiro.dev manifest (zip with `kirocli/bin/kiro-cli`); deb, rpm and the desktop app. Not on npm: the npm `kiro-cli` package is someone else's (its bin is `kirox`) | npm `@earendil-works/pi-coding-agent`. Before 1.0 it was `@mariozechner/pi-coding-agent`, deprecated and frozen at 0.73.1 |
| Updater | `opencode upgrade [target] [--method]`; it finds its install method, and asks interactively when it can't | `kiro-cli update [--check] [--force]`; no confirmation prompt; when deb, rpm or the desktop app owns the install it says what to run instead. `KIRO_NO_AUTO_UPDATE` | `pi update [--self]` (pi only, the default); `--all` adds extensions |
| Chat protocol | ACP v1, `opencode acp`. `initialize`: `loadSession`, `mcpCapabilities.http/sse`, `sessionCapabilities.close/fork/list/resume`. `session/new` lists no modes; `configOptions` are `model` (`provider/model`) and `mode` (`build`, `plan`) | ACP v1, `kiro-cli acp --agent-engine v3 --workspace-trust trusted`. `initialize` (signed out): `loadSession:false`, `mcpCapabilities.http:false` (Syre's tools go through `syred mcp-bridge`), one auth method `kiro-login`. `session/new` signed out: `-32000 "Authentication required. Not logged in. Set the KIRO_API_KEY environment variable or run kiro-cli login first…"`. V3 modes are agent configs (Kiro's ACP docs); the built-in agents are `kiro_default` and `kiro_planner` (read-only tools). A signed-in session's mode list was not seen | JSONL RPC, `pi --mode rpc`. MCP servers through a generated extension calling `pi.registerMcpServer` (pi reads `mcp.json` only from its agent dir or a trusted project). `notify` arrives as an `extension_ui_request` |
| Approval | Permissions in config; `OPENCODE_CONFIG_CONTENT` is merged after every config file and rules are last-match-wins (`permission.evaluate`: `findLast`), so Syre's Ask (`{"edit":"ask","bash":"ask"}`) and Full access (`"allow"`) beat a repo's `opencode.json`. Plan is the `plan` mode | Plan = `kiro_planner`, the rest `kiro_default`; Full access is Syre answering every permission request | Plan and Full access only, so placement keeps Ask and Auto work off pi accounts |
| Skills | `skills.paths` in `OPENCODE_CONFIG_CONTENT` (seen in `opencode debug skill`) | No per-session option in `acp`; none given | `--skill <dir>` |
| MCP tool wait | The server's `timeout`, else `experimental.mcp_timeout`, else the MCP SDK's 60 s; ACP servers carry none, so Syre sets `experimental.mcp_timeout` | Unknown | Per server, in the extension |
| Sign-in storage | `<XDG_DATA_HOME>/opencode/auth.json`: per provider, `oauth` (`expires` in ms), `api` or `wellknown` | `data.sqlite3` (`auth_kv`, keys `kirocli:odic:token`, `social:token`) under `KIRO_DATA_DIR`. `KIRO_API_KEY` (Pro and up) is official, but a browser sign-in on the machine takes precedence over it | `<PI_CODING_AGENT_DIR>/auth.json` (pi writes it with `writeFileSync`, which follows a symlink) |
| Sessions | `<XDG_DATA_HOME>/opencode/opencode.db` (SQLite). `session/new` writes a row before any prompt; `opencode session delete <id>` removes it | v3 (the default engine): `KIRO_HOME/sessions/<workspace hash>/sess_<uuid>/` (`session.json` with `status`, `messages.jsonl`), `session-leases/sess_<uuid>.lease` while it runs, `session-index/<hash>.jsonl`; `sessions/cli/` holds only the TUI's prompt history | Not checked |
| Signed-out error | Not seen: no prompt was sent | the `session/new` error above | "No API key found for the selected model." |

**What Syre does with them.**
- **Subscriptions.** opencode and pi slots hold their files (`auth.json`, plus `opencode.json`, or `models.json` and `settings.json`), and the hub doesn't refresh them: each CLI refreshes its providers' OAuth itself, so there is no login expiry Syre can know or push about. A token a CLI rotates inside its slot is not written back to the hub (as for grok and muse). Kiro takes an API key only: its browser sign-in lives in its SQLite database, so Syre refuses a Kiro sign-in (`providers.SignInUnsupported`) and the web offers Kiro only as an API key. `KIRO_DATA_DIR` is not set in the slot (its effect wasn't checked), so a machine's own Kiro browser sign-in still wins over the subscription's key there.
- **Updates.** opencode: npm `opencode-ai`, else `opencode upgrade`. kiro: `kiro-cli update`. pi: npm `@earendil-works/pi-coding-agent`, else `pi update --self`; an install of the old `@mariozechner` package is reported, with what to install instead, and not updated.
- **Observed sessions.** None of the three has an observer yet, so they are not in the interrupt manifest, and Adopt is not offered for them.

## Interrupts (Ctrl-C / Esc), recorded 2026-12-07

Each CLI was driven in a pseudo-terminal (ConPTY on Windows, a pty on macOS) in a scratch
folder: one turn writing a long reply and one running a 45-second command, each
interrupted the way a user would, while the store syred reads was snapshotted. The trimmed
recordings are `internal/worker/observe/testdata/interrupt` (`manifest.json` lists them);
`TestRecordedInterruptsEndTheTurn` reads each one through its source.
opencode and pi were driven in tmux on Fedora with BYOK keys (claude-haiku-4-5), kiro
(signed in with Google, model auto, about 0.07 credits) the same way on 2026-12-08.
grok 2.0.15 was re-recorded in tmux on macOS on 2026-12-08 (a 0.2 s poll of the session
dir; Ctrl-C while thinking, two mid-reply, one mid-tool, and Esc mid-turn, which did nothing).

| CLI (version, where) | Key | Mid-reply | Mid-tool |
|---|---|---|---|
| claude 2.1.339, Windows | Esc or Ctrl-C | the partial text, then a user text `[Request interrupted by user]`. Esc while still thinking (no block finished) writes **nothing**: the prompt stays the transcript's last record and the TUI puts it back in the input | a `tool_result` (`is_error`, "The user doesn't want to proceed…"), then `[Request interrupted by user for tool use]` |
| codex-cli 0.171.0, Windows | Esc or Ctrl-C | a developer message `<turn_aborted>…`, then `event_msg` `turn_aborted` (`reason: interrupted`); the streamed text is not written | the call's `custom_tool_call_output` ("aborted by user after 2.7s"), then the same `turn_aborted`; the command runs on as a background terminal |
| grok 1.0.104 stable, Windows | Ctrl-C | `turn_completed` with `stop_reason: cancelled` | a `tool_call_update` with no status, then the same `turn_completed` |
| grok 2.0.15 unified, macOS | Ctrl-C (Esc does nothing mid-turn) | **no message** in the conversation (the root `meta.json` names still ends at the prompt; the transcript gets only the prompt line); the next prompt adds the step it was in, marked `pendingToolCallStartedAtMs`: empty while the model still thought, the streamed text mid-reply | **no message** either: the next prompt writes the marked step with its tool call (`pendingToolExecutionContracts`) and the call's result ("Shell command was interrupted by the user after 25785ms…", `isError` only in its `providerOptions`; the command is killed). In every case `sessions/<id>/grok-started-run` (the run's request id, there while a run is in progress, normal ends included) is deleted within a 0.2 s poll |
| copilot 1.0.114, WSL | Ctrl-C (Esc does nothing mid-turn) | `assistant.turn_end`, then `abort` (`reason: user_initiated`) | the same, and **no** `tool.execution_complete` for the running call |
| agy 1.5.25, Windows | Esc (Ctrl-C only arms "press again to exit") | the model step ends `status` 6 (cancelled); the summary row goes `IDLE` over every step | **no step**: the command step stays `status` 2 for good, flagged async (field 148) like one sent to the background; the summary row goes `IDLE` with `step_count` covering every step. agy sends a command still running after about 15 s to the background on its own and ends the turn |
| muse 1.4.25, WSL | Esc or Ctrl-C | task `cancelled` ("model task cancelled"), then run `terminal` `cancelled` ("cancelled during model step") | task output with `terminal_status: cancelled`, `tool_result_batch_committed`, then `terminal` `cancelled` ("cancelled after tool result reconciliation") |
| pi 1.8.0, Fedora | Esc (Ctrl-C only clears the editor, or exits when pressed twice) | an empty assistant message, `stopReason: aborted` ("Operation aborted"), thinking or replying alike; Ctrl-C mid-reply changes nothing | the call's `toolResult` (`isError`, "Command aborted"; the command is killed), then the same aborted assistant message |
| opencode 1.19.6, Fedora | Esc twice (one only arms "esc again to interrupt"); Ctrl-C quits opencode | the assistant message completes with `error: MessageAbortedError`; the text part keeps what was streamed. Ctrl-C writes the same before opencode exits | the bash part completes (`status: completed`) with "User aborted the command" in its output (the command is killed), then the same `MessageAbortedError` |
| kiro-cli 3.9.0 (v3), Fedora | Esc or Ctrl-C | `usage_summary` `status: aborted`, `session_event` `session_pause` aborted, `turn_end` `stopReason: cancelled`; the same while still thinking, with nothing else written; a reply's streamed text is written as its `assistant` Say record | the `tool_result` (`success: false`, `status: failed`, "This tool was interrupted before it reported a result…"; the command is killed), then the same three records. In every case `session.json` `status` went `in_progress` → `idle` within 0.1 s |

claude's `sessions/<pid>.json` `status` went `busy` → `idle` within 250–350 ms of each
interrupt (sampled every 200 ms), including the Esc-while-thinking case that writes no
record, so the published status never lagged the transcript by more than a poll.

How syred reads them: claude, codex, grok 1.0, copilot, muse, pi, opencode and kiro end the
turn cancelled from their records; copilot's abort also fails the calls still running. pi and
opencode publish no status and hold nothing of the session open: the session a process runs
is the one last written in its cwd since it started. grok 2.0 publishes its
status by its run file (working while it exists, idle once deleted), and agy by its summary
row, kiro by `session.json` while its lease names a running process under kiro-cli. An agy
command interrupted mid-tool stays a running call in the transcript (the steps can't tell it
from a backgrounded one), though the row goes idle.

So codex, grok 1.0, copilot, muse, pi, opencode and kiro record every interrupt
(`observe.InterruptsRecorded`): their open turn is never ended by the inferred-idle net, so a
long model request stays working. claude (Esc while thinking), grok 2.0 and agy (Esc
mid-tool) don't (`observe.InterruptsUnrecorded`) and publish their status instead.

---

## Desktop and IDE agents (observed sessions)

| Agent surface | Where its sessions go | Observed |
|---|---|---|
| Claude Desktop "Code" sessions | They run the claude CLI, so `~/.claude/projects` | yes (claude source) |
| Codex in VS Code / the Codex app | `~/.codex/sessions` rollouts (`session_meta.source` `vscode`) | yes (codex source) |
| Copilot CLI started from VS Code | `~/.copilot/session-state` | yes (copilot source) |
| Copilot Chat agent mode in VS Code | It runs the Copilot CLI agent host (checked 2026-11-28), so `~/.copilot/session-state`, `client_name: vscode-agent-host` in `workspace.yaml`. VS Code's own `globalStorage/agent-host.db` only indexes them (`copilotcli:/<id>`); older builds wrote `workspaceStorage/<hash>/chatSessions/<id>.jsonl` patch logs | yes (copilot source, shown as "started in VS Code", SYR-CT9D4) |
| cursor-agent CLI | `~/.cursor/chats/<hash>/<chat id>/store.db` (SQLite) | yes (cursor source, SYR-JYEQC) |
| Cursor app | `workspaceStorage/*/state.vscdb` (SQLite) | not yet |
| grok in an IDE (ACP) | `~/.grok/sessions` | yes (grok source) |
| agy / Antigravity | `~/.gemini/antigravity-cli/conversations/*.db` (SQLite + protobuf) | yes (agy source, SYR-EE2KX) |

Chats in the Claude and ChatGPT desktop apps are cloud conversations, not agent sessions on the machine, so there is nothing to observe locally.

## Windows shell tool / Git Bash configuration

Research snapshot (2026-11-25) for SYR-GM3S7: how each supported agent CLI can be configured on Windows to run its shell tool under Git Bash instead of PowerShell/cmd. Inspected via locally installed CLIs (`--help`, subcommand help, on-disk docs, JS bundles, and binary strings) on macOS; runtime execution on Windows was not exercised here.

| Agent | Version inspected | Mechanism | Verified how |
|---|---|---|---|
| **claude** | 2.1.332 | `CLAUDE_CODE_GIT_BASH_PATH=<path-to-bash.exe>` | Binary strings: reads `process.env.CLAUDE_CODE_GIT_BASH_PATH`, validates the basename is `bash.exe`/`sh.exe`/`bash`/`sh`, and prints *"Or set CLAUDE_CODE_GIT_BASH_PATH to your bash.exe location."* when Git Bash is missing on Windows. (`CLAUDE_CODE_USE_POWERSHELL_TOOL=1` opts into PowerShell; unset/default uses Bash.) |
| **grok** | 1.0.92 | `GROK_SHELL=bash` | Binary strings (`crates/codegen/xai-grok-config/src/shell.rs`) and embedded Windows docs: *"In settings shared with other platforms or with Claude Code, set `GROK_SHELL=bash` instead, so the command runs under Git Bash."* Verified live on Windows 11 (2026-11-25): `uname -s` returned `MINGW64_NT`. |
| **copilot** | 1.0.114 | **Not supported** | Not supported: `COPILOT_BASH_PATH` only sets which bash runs when bash is invoked; on Windows the shell tool stays PowerShell (verified live on Windows 11, 2026-11-25: `'uname'` not recognized). |
| **codex** | 0.171.0 | **Not supported** | Checked `codex --help`, `codex features list`, `codex app-server generate-json-schema`, and binary strings. Only `shell_environment_policy` (env filtering/injection) and internal `default_user_shell` / PowerShell helpers exist; no CLI flag, `config.toml` key, feature flag, or `CODEX_*` env var selects Git Bash. |
| **cursor** (`cursor-agent`) | 2026.11.22 | **Not supported** | Checked `cursor-agent --help` and bundled JS (`~/.local/share/cursor-agent/versions/2026.11.22-e9042b2/*.js`). No CLI flag, config key, or `CURSOR_*`/`AGENT_CLI_*` env var selects Git Bash for the shell tool (only `CURSOR_LOGIN_SHELL` and `CURSOR_FORCED_SHELL_EGRESS` exist; `COMSPEC` is read only for shell-name detection). |
| **agy** | 1.5.14 | **Not supported** | Checked `agy --help`, `agy install --help`, bundled docs, and binary strings. No CLI flag, `AGY_*` env var, or `--settings`/`settings.json` key configures the agent's shell executable (`shell_path`/`shellPath` exists only in internal protobuf/language-server messages). |

---

## Cleanup

- Scratch dir `/var/tmp/syre-research/` (empty config dirs, generated Codex schema, strings dumps, one Copilot probe session) was deleted.
- Side effects outside scratch:
  - agy appended its normal log files under `~/.gemini/antigravity-cli/log/`.
  - `grok models` refreshed `~/.grok/models_cache.json`.
  - cursor-agent may have refreshed `~/.cursor/cli-config.json` / statsig cache.
  - Two claude `initialize`-only stream-json sessions ran against `~/.claude`. No prompt was sent, so no transcript content.
  - The single Copilot prompt counts against the GitHub account's Copilot usage.
