# Subscriptions, Relayed Auth & Ephemeral Fleet Injection

Status: implemented (2026-12-04, `SYR-N1YZ4`).  
Follow-on (implemented): [Isolated Agent Profiles & Canonical Agent Setup Compiler](./isolated-agent-profiles.md) (`SYR-8WRQY-isolated-agent-profiles`).

## Problem

Running coding agent CLIs (`claude`, `codex`, `copilot`, `grok`, `agy`, `muse`, `opencode`, `kiro`, `pi`) across a multi-machine Syre fleet today requires per-machine local logins and host-local account configuration. That creates four operational problems:

1. **Per-machine login toil:** Adding a worker node or a new subscription account requires SSHing in or running interactive logins on every machine.
2. **No fleet-wide credential pooling or failover:** When one subscription hits a 5-hour/weekly usage cap or `429` rate limit, the hub cannot automatically lease a healthy sibling subscription onto any worker.
3. **Refresh-token races:** If multiple workers share a copied OAuth file, concurrent CLI runs race to consume single-use refresh tokens and invalidate each other.
4. **Host dotfile coupling:** Sharing `~/.claude` or `~/.codex` across Syre-managed runs and ad-hoc local runs couples Syre automation to whatever credentials and settings happen to exist on a host.

## Core Principles

1. **Authenticate once, inject anywhere:** Users sign in once per subscription (via relayed PTY onboarding on any online worker, an explicit API key, or one-click harvest from an existing host login). The hub stores the encrypted credential bundle as a **subscription**.
2. **Zero persistent credentials on worker nodes:** Workers receive a scoped `CredentialLease` at task or chat launch, materialize it into an isolated `0700` directory, and wipe credential files on exit (`defer cleanup()` + startup orphan sweep).
3. **Single-writer hub OAuth refresh:** The hub owns background token refreshes with per-subscription locking. When the hub can refresh a provider directly via HTTP, it strips `refresh_token` from worker leases so workers never race on single-use refresh tokens.
4. **100% ToS-compliant:** Never automate consumer web login portals via headless browsers. All onboarding uses official CLI OAuth flows, RFC 8628 Device Authorization flows, paste-code flows, or API keys.
5. **Deterministic over prompted:** Subscription selection, lease delivery, cooldown state transitions, and sibling-subscription failover run deterministically in Go with zero Orchestrator tokens spent.
6. **Two explicit modes — Syre-managed execution vs. host observation:**
   - **Syre-managed runs** (issues and Syre Agent Chats) always run in isolated Syre-owned directories powered by `Subscription`s.
   - **Host observation** (`internal/worker/observe`) continues watching default host CLI directories (`~/.claude`, `~/.codex`, etc.) independently of the subscriptions, and resuming an observed non-Syre session runs in **host-native mode** against its original host directory.

---

## Architecture

### 1. Hub subscriptions store (`internal/store`, `internal/store/sqlite`, `internal/secrets`)

Add a `subscriptions` table directly to the base SQLite schema (`internal/store/sqlite/schema/base.sql`, per pre-1.0.0 policy):

```sql
CREATE TABLE IF NOT EXISTS subscriptions (
    id TEXT PRIMARY KEY,                  -- "sub_<uuid>", assigned before the bundle is sealed; never changes
    name TEXT NOT NULL UNIQUE,            -- Human-readable label, e.g., "claude-personal"
    provider TEXT NOT NULL,               -- "claude" | "codex" | "copilot" | "grok" | "agy" | "muse" | "opencode" | "kiro" | "pi"
    auth_type TEXT NOT NULL,              -- "oauth_bundle" | "long_lived_token" | "api_key"
    encrypted_payload TEXT NOT NULL,      -- secrets.Box value sealed for this row's id (see below) of JSON CredentialBundle
    expires_at TEXT,                      -- RFC3339 access token expiration (NULL for static API keys)
    refresh_supported INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active',-- "active" | "cooling_down" | "expired" | "disabled"
    cooldown_until TEXT,                  -- RFC3339 timestamp set on 429 / usage-cap detection
    cooldown_reason TEXT NOT NULL DEFAULT '',
    max_concurrent_slots INTEGER NOT NULL DEFAULT 2,
    active_slots INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 0    -- whole-row write counter (optimistic concurrency)
);

CREATE INDEX IF NOT EXISTS idx_subscriptions_provider_status ON subscriptions(provider, status);
```

- **Encryption at rest:** Reuses existing `internal/secrets.Box` (AES-256-GCM, 32-byte master key from `$SYRE_SECRET_KEY` or `0600` `syre-secret.key`; a key that cannot be loaded stops the hub).
- **Bound to the row:** every sealed value names the record it belongs to. The AEAD's additional data is the record's binding (`secrets.Subscription(id)` here: the kind of record and the profile's id, never its renamable name), and the stored value repeats it in the clear: `enc:v2:<kind>:<base64url(id)>:<base64(nonce || ciphertext)>`. A payload copied into another profile's row (or into a setting, or an agent profile) does not open there: leasing, keeping or refreshing that profile fails with `secrets.ErrWrongRecord` ("stored secret does not belong to this record") and hands out nothing. Rewriting the clear-text label does not help, since the AEAD authenticates the binding itself. This is the only format; values from older builds do not open (set the hub up again).
- **Ids before sealing:** the subscription's id is assigned (`store.NewSubscriptionID`) before its bundle is sealed, and the store refuses a subscription without one. Nothing re-keys a row: a rename changes only `name`, and a harvested login that replaces an existing subscription's bundle (upsert by name) is sealed for that subscription's id. No code copies a sealed payload between rows; anything that moves a bundle opens it under the source binding and seals it again for the destination.
- **Concurrent writers:** the PATCH handler, onboarding, the refresher, run-failure handling and `provider.disable` policies each apply their change through `store.MutateSubscription`: `UpdateSubscription` writes only over the `version` it read (else `store.ErrStale`) and the change is re-applied to the current row. A rename during a refresh keeps the rotated token, a cooldown set during a refresh is not reverted, and a refresh whose bundle was replaced meanwhile (a new login) is dropped in favour of the new bundle. Slot counts are owned by `AcquireSubscriptionSlot`/`ReleaseSubscriptionSlot` and never written back whole.
- **Zero secret leakage:** Decrypted `CredentialBundle` payloads are never logged, spooled, or returned over REST/WebSocket UI endpoints. Browser APIs only expose `SubscriptionMeta` (`id`, `name`, `provider`, `auth_type`, `status`, `expires_at`, `refresh_supported`, `cooldown_until`, `cooldown_reason`, `max_concurrent_slots`, `active_slots`, `created_at`, `updated_at`).

### 2. Per-CLI `CredentialProvider` Interface (`internal/auth/providers`)

```go
type CredentialBundle struct {
    Files   map[string][]byte `json:"files,omitempty"`    // relative path inside slot dir -> file bytes
    EnvVars map[string]string `json:"env_vars,omitempty"` // scoped env vars to inject
}

type SlotOptions struct {
    // PersistentDir, when true (interactive chats), keeps non-credential session state
    // on disk and removes only the materialized credential files on cleanup.
    PersistentDir bool
    // Overlay, reserved for future Isolated Agent Profiles (SYR-8WRQY), renders
    // non-auth config/plugins/skills/MCP files into the slot dir.
    Overlay map[string][]byte
}

type CredentialProvider interface {
    ProviderID() string
    Harvest(userHome string) (*CredentialBundle, *time.Time, error)
    PrepareSlot(slotDir string, bundle *CredentialBundle, opts SlotOptions) (envOverrides []string, cleanup func(), err error)
    Refresh(ctx context.Context, bundle *CredentialBundle) (*CredentialBundle, *time.Time, error)
    // StripForLease returns a copy of bundle safe to send to a worker (e.g. without refresh_token
    // when the hub owns OAuth refresh).
    StripForLease(bundle *CredentialBundle) *CredentialBundle
}
```

#### Supported CLI Drivers

| Provider | Host Harvest Sources | Isolated Slot Injection (`PrepareSlot`) | Clear Inherited Env |
| :--- | :--- | :--- | :--- |
| **`claude`** | `~/.claude/.credentials.json` (+ macOS Keychain `Claude Code-credentials` export via `security find-generic-password`), `~/.claude.json` | Write `.credentials.json` (`0600`) & `.claude.json` (`0600`) under `<slotDir>/claude/`; set `CLAUDE_CONFIG_DIR=<slotDir>/claude` (and `CLAUDE_CODE_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` if env-based). | `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`, `CLAUDE_CONFIG_DIR` |
| **`codex`** | `~/.codex/auth.json`, `~/.codex/config.toml` | Write `auth.json` (`0600`) under `<slotDir>/codex/`; set `CODEX_HOME=<slotDir>/codex` (or `OPENAI_API_KEY` for API-key subscriptions). | `OPENAI_API_KEY`, `CODEX_HOME` |
| **`copilot`** | `~/.config/gh/hosts.yml`, `~/.copilot/` auth files | Write `hosts.yml` (`0600`) under `<slotDir>/gh/`; set `GH_CONFIG_DIR=<slotDir>/gh`, `COPILOT_HOME=<slotDir>/copilot`, and `COPILOT_GITHUB_TOKEN` / `GH_TOKEN` when present. | `COPILOT_GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`, `COPILOT_HOME`, `GH_CONFIG_DIR` |
| **`grok`** | `~/.grok/` auth/config files | Write files under `<slotDir>/grok/`; set `GROK_HOME=<slotDir>/grok` (or `XAI_API_KEY`). | `XAI_API_KEY`, `GROK_HOME` |
| **`agy`** | `~/.gemini/antigravity-cli/antigravity-oauth-token` (its Google sign-in: a token it refreshes itself with its own client, so the hub does not), `~/.config/agy/`, `~/.config/gcloud/application_default_credentials.json` | Write files under `<slotDir>/xdg/`; set `XDG_CONFIG_HOME=<slotDir>/xdg` and `GEMINI_API_KEY` / `GOOGLE_APPLICATION_CREDENTIALS` when present. Antigravity reads its sign-in only from the OS home (`USERPROFILE` on Windows, `HOME` elsewhere; no variable of its own moves it), so `HOME`/`USERPROFILE` become `<slotDir>/xdg`, with `GIT_CONFIG_GLOBAL` kept on the user's git config, only when needed: a sign-in for another account than the machine's own Antigravity, an API key while the machine is signed in, a sign-in staging slot. The machine's own account runs in the real home, where its conversations stay. (`AGY_ADC_AUTH` switches it to Cloud ADC accounts, billed to a GCP project: never set by Syre.) | `GEMINI_API_KEY`, `GOOGLE_APPLICATION_CREDENTIALS`, `HOME`, `USERPROFILE`, `GIT_CONFIG_GLOBAL` |
| **`muse`** | `~/.config/muse/auth.json` | Write `auth.json` (`0600`) under `<slotDir>/muse/`; set `MUSE_AUTH_PATH=<slotDir>/muse/auth.json` (or `META_API_KEY`). | `META_API_KEY`, `MUSE_AUTH_PATH` |
| **`opencode`** | `~/.local/share/opencode/auth.json` (per provider: `oauth`, `api` or `wellknown`), `~/.config/opencode/opencode.json` | Write them under `<slotDir>/data/opencode/` and `<slotDir>/config/opencode/`; set `XDG_DATA_HOME=<slotDir>/data`, `XDG_CONFIG_HOME=<slotDir>/config`. | `XDG_DATA_HOME`, `XDG_CONFIG_HOME` |
| **`kiro`** | None: Kiro keeps a browser sign-in in its own SQLite database (`data.sqlite3`), so it can't be harvested and the hub refuses a Kiro sign-in. API key only. | Set `KIRO_API_KEY` and `KIRO_HOME=<slotDir>/kiro`. `KIRO_DATA_DIR` is not set (unchecked), so a machine's own Kiro browser sign-in, which Kiro prefers to `KIRO_API_KEY`, still wins there. | `KIRO_API_KEY`, `KIRO_HOME` |
| **`pi`** | `~/.pi/agent/auth.json`, `models.json`, `settings.json` | Write them under `<slotDir>/pi/`; set `PI_CODING_AGENT_DIR=<slotDir>/pi`. | `PI_CODING_AGENT_DIR` |

### 3. Ephemeral Slot Injection & Durable Chat State (`syred`)

`protocol.TaskStartPayload` and `protocol.AgentChatOpen` always carry a `CredentialLease`. There is no fallback to a machine's own login: a run or chat whose agent has no usable subscription fails at dispatch ("no claude subscription: add one in Subscriptions").


```go
type CredentialLease struct {
    SubscriptionID   string            `json:"subscription_id"`
    SubscriptionName string            `json:"subscription_name,omitempty"`
    Provider         string            `json:"provider"`
    Files            map[string][]byte `json:"files,omitempty"`
    EnvVars          map[string]string `json:"env_vars,omitempty"`
}
```

- **Issue tasks (`internal/worker/runner.go`):** Create `.syre-auth-<task_id>-*/` (`0700`) in syred's run scratch directory (`<state>/tmp/<machine_id>/run-<pid>/`, `internal/scratch`), call `PrepareSlot(..., PersistentDir: false)`, launch the CLI (host or container), and `defer cleanup()` (`os.RemoveAll`).
- **Interactive Syre chats (`internal/worker/chat/manager.go`):** Use `~/.syre/sessions/<chat_id>/` (`0700`) so transcripts survive across turns, call `PrepareSlot(..., PersistentDir: true)` so credentials are materialized JIT on process start and **only credential files are wiped** on process exit.
- **Containers (`internal/worker/container/container.go`):** Bind-mount the slot directory **read-write** (CLIs write lockfiles, caches, and session logs into their config dir at runtime) and pass the exact `envOverrides`.
- **Crash recovery:** a slot or sign-in stage a killed `syred` left is removed with its run's scratch directory at that machine identity's next start (`scratch.Own`); another `syred` sharing the state directory never touches it.
- **Host observation & external resume:** `internal/worker/observe` watches the host's default CLI directories independently of the subscriptions. Resuming an observed external session runs in **host-native mode** against its original host directory so `--resume` finds the existing transcript.

### 4. Relayed Onboarding & Credential Harvest

Extends `internal/worker/login` and `internal/subscription/login.go`:

- **Isolated staging dir:** Subscription sign-in launches the CLI login flow inside a temporary `0700` staging directory (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`, `COPILOT_HOME`, `GH_CONFIG_DIR`, `MUSE_AUTH_PATH`, `XDG_CONFIG_HOME`) so host logins are never mutated.
- **Device-code & paste-code flows:** Existing declarative PTY flows (`internal/worker/login/flows/*.json`) extract verification URLs, device user codes, and paste prompts and stream `AgentLoginEvent` to the requesting browser over WebSocket. Each flow declares its `kind` (`device_code`: type a one-time code on the provider's site; `device_link`: the link carries the code, shown only to check it matches; `paste_back`: paste an authorization code back into Syre; `browser_link`: open a link, no code), and every event after the flow is selected carries it as `flow`, so the browser knows the steps ahead from the first event.
- **Localhost OAuth callback paste relay:** When a CLI binds `127.0.0.1:<ephemeral_port>` and redirects the user's remote browser to `http://localhost:<port>/callback?code=...&state=...`, the user pastes the redirect URL into the PWA modal. The hub forwards `agent.login.callback` over WebSocket to `syred`, which executes a local `GET http://127.0.0.1:<port>/callback?...` against the waiting CLI listener (preserving the exact `redirect_uri` without OAuth mismatch).
- **Harvest & upload:** On `LoginEventDone`, `syred` calls `provider.Harvest(stagingDir)`, sends the resulting `CredentialBundle` back to the hub over WebSocket (`credential.harvest.result` with the login id), wipes the staging directory, and only then forwards the done event.
- **Done means saved:** the hub relays done to the browser only once it has saved that harvest (`HarvestReplace`). The two messages may be handled in either order, so whichever comes first waits on the sign-in's record. A harvest that failed or could not be saved turns done into an error ("Signed in, but Syre couldn't save the new sign-in: …"), and a done whose harvest has not come within 30 seconds (`loginHarvestWait`) ends the same way, rather than waiting forever.
- **One-click import:** `POST /api/subscriptions/import-from-machine` asks an online worker to `Harvest(hostHome)` for a provider and store it as a named subscription.

### 5. Hub OAuth Refresh Loop, Pooling & Zero-Token `429` Failover

- **Central refresh (`internal/auth/refresher.go`):** A hub background ticker (every 2 minutes) checks active subscriptions with `refresh_supported = 1` and `expires_at` within 45 minutes, acquires a per-subscription mutex, runs `provider.Refresh()`, and persists the rotated bundle (sealed for the subscription's id, applied to the row as it is after the network call). It is the only place that refreshes: dispatch never calls a vendor. See "Automatic re-login" below for rejection, backoff and how running sessions get the new tokens.
- **Least-loaded subscription selection:** At dispatch, if an issue/chat names a `subscription`, the hub leases that subscription (if `active` and under `max_concurrent_slots`). Otherwise, it auto-selects the `active` subscription matching `provider` with `active_slots < max_concurrent_slots` and the lowest `active_slots` (tie-broken by `updated_at` / name).
- **Chats take no slot:** the hub re-leases a chat's subscription on every turn, so chat leases don't count against `max_concurrent_slots`; slots count issue runs.
- **Zero-token `429` / usage-cap failover:**
  - When a run fails with `ErrKindUsageLimit` or `ErrKindRateLimit` (already classified in `internal/worker/digest/classify.go` and `internal/worker/chat/`), the hub marks the leased subscription `status = 'cooling_down'` with `cooldown_until` (using parsed `ResetsAt` or a 30-minute default) and `cooldown_reason`.
  - If another `active` sibling subscription exists for the same provider (or a configured fallback provider), the hub immediately requeues the issue onto a healthy subscription—spending **0 Orchestrator tokens**.
  - When `cooldown_until` passes, the hub automatically transitions the subscription back to `active`.
  - On `ErrKindAuth`, the hub marks the subscription `expired` so it is not re-selected until re-authenticated.
- **Orchestrator `set_policy` integration:** Extends `set_policy` (`internal/directive/policy.go`) so `provider.disable` with `scope: "credential"` (or `scope: "account"`) pauses/disables a subscription until `until`, and `directive: "end"` re-enables it.

### 5a. Automatic re-login

A subscription's login is kept alive by the hub and handed to running sessions without a
model's help; only a login that can't be renewed comes back to the user.

- **Renewal.** The refresher renews claude, codex and agy logins (those with a refresh
  token; `RefreshSupported`) inside the 45-minute window above. The window absorbs clock
  skew between the vendor's `expires_at` and the hub's clock, and the per-subscription mutex
  keeps two refreshes of one subscription from racing a single-use refresh token.
- **Rejected vs failed, typed.** A token endpoint answering 400, 401 or 403 returns
  `providers.RefreshRejectedError`; anything else (network, 5xx, 429) a
  `RefreshFailedError`. The refresher tells them apart with `errors.As`. A rejection marks
  the subscription `expired` with the OAuth error code and description as its reason (never the
  response body, which may echo what was sent) and fires `OnSubscriptionExpired`. A failure
  leaves it `active` and waits before the next try: the tick interval, doubling up to 16
  minutes, cleared by a success. So an outage costs a handful of calls, not one per tick.
- **Running sessions get the new tokens (`credential.refresh`).** After a refresh, and
  after a sign-in replaces a subscription's bundle, the hub sends the stripped lease to the
  machines running on that subscription: those with a task that leased it, and those whose last
  heartbeat lists an open chat on it. No other machine receives it. On the machine,
  `providers.RefreshSlotFiles` rewrites, through a renamed temporary file, only the
  credential files the slot still holds: it never creates one (a persistent chat slot's
  cleanup removes only what `PrepareSlot` wrote, so a created file would outlive it) and
  refuses a path that isn't a regular file. `AuthBaseDir` names the slot layout once, for
  `PrepareSlot` and the refresh alike.
- **Detecting a lost login at run time.** A task or chat failing with `ErrKindAuth` (each
  agent's own auth error, classified in `internal/worker/digest` and `internal/worker/chat`)
  marks its subscription `expired` (`subscription.Service.HandleRunFailure`), pushes "needs reauthorization",
  and the task requeues on a healthy sibling if there is one. An expired subscription is never
  leased again, so there is no retry loop on a dead login.
- **Logins the hub doesn't renew.** opencode and pi refresh each provider's OAuth
  themselves inside the slot, so the hub neither refreshes them nor knows an expiry to warn
  about; a token they rotate there is not written back to the hub (nor is grok's or
  muse's). Kiro is an API key.
- **Logins that can't be renewed** (copilot, grok, muse: no refresh token the hub owns)
  are watched instead: within 24 hours of `expires_at` the fleet account shows `expiring`,
  within 2 hours dispatch prefers a sibling that isn't close to expiry, and a push says the sign-in expires soon (once per
  12 hours per subscription; "expired" once the time has passed).
- **Handing it to the user.** The footer alert, the chat's auth error card and the
  Agents view's Sign in button open the sign-in dialog (`ReloginDialog`), which runs
  the agent's own login flow on a machine (device code, paste-back code, or browser link,
  driven by `internal/worker/login/flows/`) and shows success on the login's done event,
  which means the new sign-in is saved; after a handover to the terminal (no done event) it
  closes once the account reports signed in.
  The roster (`GET /api/agents/roster`, `login_flows`) names each agent's candidate flow
  kinds (`login.FlowKinds`; Grok has two, picked by what its CLI shows), so the dialog
  reserves room for every step it may show before the login starts and keeps one height.
  Nothing retries a login on its own: every attempt is the user's.

### 6. Subscriptions as fleet accounts (keepers, `SYR-2Q6YJ`)

Subscriptions are the fleet's only agent accounts. Each subscription is one account (its id
the subscription id, its label the subscription name), listed once however many machines can run it,
and usable on every machine with its CLI installed.

- **Keepers (`internal/subscription/keepers.go`):** for each subscription that isn't disabled, the hub picks one connected machine with the CLI (the current keeper while it stays eligible; else the hub's own machine, then by name) and sends each machine the full set it keeps (`credential.keep`, probe leases that take no slot). Reassigned on worker connect/disconnect and on every subscription change.
- **Probing (`internal/worker/chat/accounts.go`):** the keeper writes each kept lease into a probe slot under `<state dir>/subscription-keep/` (wiped at start and shutdown) and probes login, plan, models and usage on its usage schedule, reporting them in `agent.capabilities`. The hub accepts only accounts that machine keeps and stores one `agent_accounts` row per subscription.
- **Shared usage:** a chat on any other machine that sees usage sends `agent.usage.observed`; the hub forwards it to the keeper as `agent.usage.shared`, which takes it as a rider.
- **Sign-in:** always subscription sign-in, per subscription (provider + subscription name); the harvested login replaces the subscription's bundle, keepers get the new lease, and the account turns healthy everywhere.
- **Detection (`internal/subscription/detect.go`):** every machine that connects is asked for the sign-ins of each agent CLI it has; one the fleet doesn't hold yet becomes a subscription named `<agent> · <account>` (section 7).
- **Web:** the top-level **Agents** view (`/agents`, next to Fleet) lists them with their keeper, status and slots, and holds every action: **Add agent**, sign in, token or API key, import from a machine, edit and remove.
- **The roster (`internal/subscription/roster.go`):** the Agents view is also where a person arranges the agents, and the hub enforces the arrangement.
  - **Order.** A subscription has a `position`; the list is in it and a person drags it (`PUT /api/subscriptions/order {ids}`, every subscription once). A lease takes the first subscription of the agent that can take the work, and the next only when the one before is full, used up, signed out or off. With no agent named, a chat or task uses the first agent in the order.
  - **Where the order starts.** Until a person drags a row (`agents_arranged`), the hub keeps the subscriptions ordered by use (`OrderByUse`, on every new subscription and every machine facts report). Each daemon surveys the agents' own session stores every six hours (`internal/worker/agent_use.go`): per agent, the days in the last 30 on which a session was written and how many sessions, from file times only, leaving out sessions Syre ran. It reports that in its machine facts (`agent_use`). The hub joins the machines (a day counts once), ranks agents by days used, then sessions; an agent used on fewer than two days has no evidence and follows in the popularity order (`providers.PopularityRank`, reviewed each release). `GET /api/agents/roster` publishes the ranking, whether evidence decided it, and whether a person has arranged the list.
  - **Model and effort.** `default_model` and `default_effort` on a subscription (`PATCH /api/subscriptions/{id}`) become its account's defaults, so every chat and run on it starts with them; a model its CLI does not list is ignored.
  - **The Orchestrator's.** One subscription can be crowned (`PUT /api/subscriptions/orchestrator {id}`, setting `orchestrator_subscription_id`): the Orchestrator runs on it with its model and effort, the live Orchestrator chat moves when the crown or those defaults change, and the routing policy's `orchestrate` stage decides only when no subscription is crowned or the crowned one cannot be used.
  - **Moving on.** One rule, `routing.NextAccount`, names the account work moves to when its own cannot take it (used up, cooling down, signed out, off): another account of the same agent first, so a conversation keeps its agent, then the first signed-in account of another agent in the order. Pinned work waits for its agent, and a chat with a session under way does not change agent by itself. `GET /api/agents/accounts` publishes that choice as `substitute`, which is all a page offers. When a chat's turn fails with `usage_limit`, the hub cools the subscription down until the window resets (`MarkUsedUp`) and, if the agent had not yet answered or run a tool, moves the chat and sends the person's message again (`moveChatOffUsedUpAccount`), saying so in the chat.
  - **Active.** Off is status `disabled`: kept, never leased, and out of the footer. An installed agent with no subscription can be turned off too (`PUT /api/agents/{agent}/active`, setting `inactive_agents`): nothing is placed on it and the footer leaves it out.

---

### 7. Finding and adding agents (`internal/subscription/detect.go`, `internal/agentupdate/install.go`)

Nobody imports or unlocks a subscription by hand:

- **Detected.** A machine that connects (or installs an agent, `worker.agents`) is asked
  for each of its agents' sign-ins. One the fleet lacks becomes a subscription named
  "agent · account" for the account the agent's own files record
  (`providers.BundleAccount`), so one account signed in on several machines is one
  subscription. A store with no sign-in in it adds nothing. A machine reports every
  sign-in it holds for an agent (`providers.Discover`): the standard location, sibling
  profiles such as `~/.claude2`, `~/.claude-work` or `~/.config/opencode-work`, and an
  API key in the login shell's environment (`ANTHROPIC_API_KEY`, `XAI_API_KEY`, …,
  named "agent · key …abcd"). A profile whose files name no account is named for its
  machine and directory, "agent · machine (.claude2)".
- **Provisioned.** Every machine gets the CLI of every agent the fleet holds an enabled
  subscription for: on connect, and on every machine when a subscription is added, the
  hub sends `worker.agent_install` for each one missing, once per connection, so an
  installer that fails or can't run there (muse on Windows) isn't retried in a loop.
- **Add Agent wizard** (`web/src/features/agents/AddAgentWizard.tsx`): pick an agent and a
  machine; Syre installs the CLI there with its official installer when it's missing
  (`worker.agent_install`, see agent-cli-updates.md); sign in with a subscription (the
  relayed sign-in above) or paste an API key; then wait until a keeper reports it signed
  in and able to chat. It opens from Subscriptions' Add agent, and by itself on first run
  (after Add Machine) when no agent is signed in on any machine.

## Implementation Plan (KanArtist Issues)

- **Epic:** `SYR-N1YZ4`
  1. `SYR-ZS6XR` — Hub subscriptions store SQLite store, encryption, and metadata API
  2. `SYR-NDCSP-cred-providers-inject` — Per-CLI `CredentialProvider` drivers and ephemeral slot injection in `syred`
  3. `SYR-NB925-auth-relay-harvest` — Hub-driven relayed onboarding, callback paste relay, and credential harvest
  4. `SYR-4T2HE` — Hub OAuth refresh loop, subscription pooling, 429 failover, and `set_policy` integration
  5. `SYR-2Q6YJ` — Angular PWA Subscriptions UI and cutover from worker-local account dispatch
- **Future Placeholder Epic (unclaimed):** `SYR-8WRQY-isolated-agent-profiles` — Isolated Agent Profiles (Plugins, Skills & MCP Overlays)
