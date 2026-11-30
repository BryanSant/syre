# Reading Muse, Grok API-key and Copilot credit balances (SYR-EXHEW)

> Research snapshot, 2026-11-30, one macOS host. Read-only: only `--help`, `--version`, `muse schema`, local cache files and public docs. No logins, no prompts, no token values printed. Follow-up to SYR-RA3CW; fits the existing usage design (`acpUsage{Plan, Windows[], ...}` in `internal/worker/chat`, one fetcher per agent, e.g. `grok_usage.go`; Syre never refreshes a vendor token).

## Muse (Meta, Muse Code 1.4.25)

**How.** Two headless routes, both without a model call:
- `muse usage [--json]` ("Show your subscription allowance (no model turn)"). `--json` prints "one JSON object". Not run successfully here: the host's Keychain was locked, so it printed "not logged in" (only the error path was seen).
- MSP (`muse serve` / `muse attach --stdio`, JSON-RPC) method `usage/read`, plus push notification `usage/changed`. `muse schema generate-json-schema --out DIR` exports the schema offline. The result is `{usage?}`; `usage` is omitted when the host has observed nothing yet.

**Auth.** The CLI's own Meta login: `~/.config/muse/auth.json` (`providers.meta` holds mechanism, api_base_url, subs_active and where the token is stored; the token itself is in the Keychain here). `MUSE_AUTH_PATH` relocates the file; `META_API_KEY` overrides the login. Syre needs no token: shell out to `muse usage --json`. The launcher script talks to `api.meta.ai` and `auth.meta.com` (device-code OIDC); no usage endpoint is visible there.

**Shape (MSP schema, exact).** `SubscriptionUsage{observedAtMs, tier (string, verbatim), window{usedPercent:int, resetsAtMs, windowDurationMins}, weekly{usedPercent:int, resetsAtMs}}`. Percent may exceed 100. Values are "last observed" (point-in-time, taken from provider frames), not a live poll. The `muse usage --json` field names are presumed to match; unverified.

**Rate limits.** None documented. Local call.

**Confidence.** Existence of `muse usage` and the MSP shape: high (binary's own help and embedded schema). CLI JSON shape and behaviour before any turn has run: unverified. META_API_KEY accounts: no balance exposed anywhere found; the model is subscription percent windows only.

**Recommendation for Syre.** Add a Muse usage reader that runs `muse usage --json` with the account's env (`MUSE_AUTH_PATH`), mapping `window` to a 5h-class `AgentRateLimit` and `weekly` to `seven_day`, tier as Plan. Needs a Muse driver first (SYR-S9Z25). Verify the JSON on a machine with an unlocked login. Treat "not logged in" and "nothing observed" as notes, not errors. For META_API_KEY accounts show only Syre-counted spend.

## Grok API-key accounts (xAI)

**How.** Two different things:
1. Grok CLI login (SuperGrok): `cli-chat-proxy.grok.com/v1/billing?format=credits` with the `auth.json` session token (shipped in `grok_usage.go`). `grok usage` is still not headless in 1.0.92 (it says "Run /usage inside grok"; `--json` help says it "needs Grok's background service"). That proxy serves session-token logins; nothing suggests it accepts an `XAI_API_KEY`. Not tested with a key (none on this host), so for API-key accounts it is unverified and probably does not work.
2. API-key accounts bill on api.x.ai (free/promotional credits first, then prepaid credits, then an optional invoiced limit). The only documented balance is the Management API at `https://management-api.x.ai`:
   - `GET /v1/billing/teams/{team_id}/prepaid/balance` returns `{changes[], total{val}}`, `total.val` in USD cents as a string. **Signed from xAI's side**: a purchase is negative, spend positive (docs: "PURCHASE: `amount` field will be negative"; example: one $10 purchase, `total.val` `"-1000"`). So credit left is `-total.val` (checked 2026-11-30 against docs.grok.com/developers/rest-api-reference/management/billing; the endpoint answers 401 "use a valid management key" without one).
   - `GET /auth/management-keys/validation` returns the management key's `teamId`, so the team ID need not be typed in.
   - `GET /v1/billing/teams/{team_id}/postpaid/spending-limits` returns `spendingLimits{hardSlOverride, hardSlAuto, effectiveHardSl, softSl, effectiveSl}` (each `{val}` in cents).
   - `POST /v1/billing/teams/{team_id}/usage` returns `timeSeries[]` and `limitReached`.
   - Also `/billing-info`, `/invoices`, `/postpaid/invoice/preview`.

**Auth.** The management endpoints need a separate **management key** (xAI console, Settings, Management Keys; Bearer), not the inference key. An inference key (`XAI_API_KEY`) can call `GET https://api.x.ai/v1/api-key`, which returns key metadata (name, status, permissions, `team_id`, blocked flags) and no balance, but gives the `team_id`. So a balance needs one new user setup step: a management key per account. A third-party page lists `GET /v1/billing/credits` returning `balance`; it is not in the official docs, so treat it as unreliable.

**Shape.** See above; `grokVal{val}` in `grok_usage.go` already decodes the `{val}` wrapper (string or number). The prepaid response carries no granted amount, so a remaining dollar figure is possible but a remaining/total ring only roughly (sum of positive top-up `changes`).

**Rate limits.** Not documented.

**Confidence.** Endpoints and shapes: high (official docs). Management key being required for balance and spending limits: medium (the page states auth only for `/usage`). CLI proxy serving API-key accounts: low, untested.

**Recommendation for Syre.** Keep showing Syre-counted spend for API-key Grok accounts. Add an optional per-account "xAI management key" setting; when present, call `GET /v1/api-key` for `team_id` (cache it), then `prepaid/balance`, and show "$X.XX left" (a balance, not a percent). Do not call the CLI proxy with an API key.

## Copilot credit accounts (GitHub)

Copilot moved to usage-based billing on 2026-06-01 ("AI credits", 10^9 nano-AIU = 1 credit); only legacy annual Pro/Pro+ plans keep premium requests.

**How (three routes).**
1. **User entitlement and quota snapshot** (what the CLI itself uses; GitHub's `copilot_internal/user`-style response, endpoint name inferred, undocumented). Already on disk: `~/Library/Caches/copilot/copilot-user-cache.json` (`copilotUserCache["v1:<hash>"].response`, plus `retrievedAt`). Fields: `copilot_plan`, `token_based_billing`, `quota_reset_date_utc`, `quota_snapshots.{chat, completions, premium_interactions}.{entitlement, remaining, quota_remaining, percent_remaining, unlimited, overage_permitted, overage_count, has_quota, timestamp_utc}`. On this host the cache was refreshed on 2026-11-27, 11-29 and 11-30 and `chat` fell from 140 to 135 remaining of 200, so it tracks real use, but it only updates while a copilot process runs. `copilot help billing` says `/usage` shows "Plan: % used, used / limit AIC, when it resets" plus Session and Weekly rate-limit bars, and `footer.showQuota` shows "Plan: N% used", so the CLI has this data; no headless command prints it.
2. **Per run or session**: `--usage-output-file f.json` (`totalNanoAiu`, `totalPremiumRequestCost`, `modelMetrics`, `agentMetrics`), JSONL `session.usage_record`, OpenTelemetry `github.copilot.nano_aiu`. These are spend, already what `drivers/copilot.go` counts. `--max-ai-credits <n>` (minimum 30) caps a session, softly.
3. **Public REST billing API** (https://docs.github.com/en/rest/billing/usage, header `X-GitHub-Api-Version: 2026-03-10`): `GET /users/{username}/settings/billing/ai_credit/usage` (also `.../premium_request/usage`, `.../usage`, `.../usage/summary`) and the `/organizations/{org}/settings/billing/...` equivalents. Returns `timePeriod` and `usageItems[{product, sku, model, unitType, pricePerUnit, grossQuantity, grossAmount, discountQuantity, discountAmount, netQuantity, netAmount}]`. **No remaining or balance field.** User endpoints apply only to people who bought their own plan; org or enterprise seats need org endpoints (admin only). The page names no token scope.

**Auth.** Route 1 needs the account's GitHub token. Syre already sets `COPILOT_GITHUB_TOKEN` per account; otherwise the CLI uses the `gh` login or its stored login in `$COPILOT_HOME/config.json`. Classic `ghp_` PATs are unsupported. Reading the cache file needs no token.

**Rate limits.** The REST billing API has normal GitHub API limits; the internal endpoint's are unknown.

**Confidence.** Cache file contents: high (observed). Live internal endpoint (path, headers): low, not verified. REST usage API: high that it exists and has no balance. On this Free-tier host `premium_interactions` was empty and `chat` carried the numbers, so how a paid credit plan expresses its AIC budget in the snapshot needs checking on such an account.

**Recommendation for Syre.** Cheapest first: read the CLI's `copilot-user-cache.json` for the account (the cache is keyed by a hash of the login; check the path per OS and whether it is shared across `COPILOT_HOME`s) and show plan percent used with the reset date as a `monthly` window, with a "last updated" note when `retrievedAt` is old. Optionally later call the entitlement endpoint with the account token to refresh it. Do not use the REST billing API for a remaining figure; at most for monthly spend.

## Cross-cutting

- Muse and Copilot expose percent or entitlement with a reset; Grok API-key accounts expose a dollar balance but only with an extra key. A remaining/total ring is possible for Copilot (`entitlement`), as percent for Muse, and only roughly for xAI.
- Sources: https://docs.x.ai/developers/rest-api-reference/management/billing , https://docs.x.ai/developers/management-api-guide , https://docs.x.ai/developers/rest-api-reference/inference/other , https://docs.github.com/en/rest/billing/usage , https://docs.github.com/en/copilot/how-tos/manage-and-track-spending/monitor-premium-requests , local `muse --help`, `muse usage --help`, `muse schema`, `grok usage --help`, `copilot help billing`, `copilot help limits`.
