# Trackers: GitHub Issues, Linear and Jira (design)

Status: built (F8 part a). Linked from [factory.md](factory.md) and [modules.md](modules.md);
the work model and the general sync rules are [work.md](work.md#tracker-sync).

Teams that already plan in a tracker keep it. The hub's SQLite stays the source of truth
for everything Syre runs (plan decision 2, "hub-native core plus adapters"): a tracker is a
**sync adapter** on `tracker.Tracker`, beside the ka adapter, and the Orchestrator,
Autopilot and the web app only ever see Syre's issues. The hub adds no public endpoint
(decision 6): every adapter **polls**; no tracker calls the hub.

| Kind | Package | API | Config (`config_json`) |
|---|---|---|---|
| `ka` | `internal/tracker/katracker` | a git clone of the ka store | `store_url`, `project`, `clone_dir?` |
| `github_issues` | `internal/tracker/ghissues` | GitHub REST (github.com, GitHub Enterprise Server) | `repo` (`owner/name`), `host?` (github.com), `api_url?`, `ready_label?` (`ready`), `claim_as?` (a login) |
| `linear` | `internal/tracker/linear` | Linear GraphQL (`https://api.linear.app/graphql`) | `team` (key, `ENG`), `api_url?`, `claim_as?` (a user's email) |
| `jira` | `internal/tracker/jira` | Jira Cloud REST v3 (Data Center with a PAT) | `site` (`https://acme.atlassian.net`), `project` (key), `email?`, `claim_as?` (an accountId) |

A tracker belongs to one project: `POST /api/projects/{id}/trackers {kind, config}`,
`PATCH /api/trackers/{id} {enabled?, config?}` (a new config pulls everything again),
`DELETE /api/trackers/{id}`, `POST /api/trackers/{id}/sync` (one cycle now; 502 with the
error). A tracker row records its cursor, last pull and push, and its last error.

## The sync (unchanged for every adapter)

`tracker.Syncer` runs a cycle per enabled tracker every 30 s and about 2 s after an issue
changes: **pull, then push**.

- **Pull** returns the items the tracker changed since the cursor (each adapter's own: a
  timestamp, re-reading the last instant so nothing is lost; an unchanged item is skipped
  by its version). An item with no Syre issue creates one with the status the tracker
  gives it (the backlog when it gives none); others merge by **field ownership**: title, body, kind, acceptance
  text, labels, priority, **assignee** and parent take the tracker's value; the status takes
  it only while Syre is not working the issue (no lease; not running, awaiting a decision or
  in review) and has no unpushed change; acceptance `done` flags merge with OR; blocked_by
  as a set union.
- **Push** sends every issue Syre changed since its last sync (initiatives first, then
  epics, then the rest, so children can name their parents). The tracker's answer gives the
  version the next pull will see, so **Syre's own push is never pulled back as a change**.
- **Versions.** An item's version is the tracker's updated stamp plus a hash of the fields
  Syre syncs: an edit in the same second as the last sync still counts.
- **Tombstones.** An item the tracker deleted (ka; Linear archived or trashed) cancels an
  idle issue and is never pushed again. GitHub and Jira do not report deletions.

## What each tracker can carry

`tracker.Caps` says what an adapter represents; the syncer skips the rest.

| | ka | GitHub Issues | Linear | Jira |
|---|---|---|---|---|
| Status | ka's workflow | open/closed + ready label | workflow state type | status category + name, by transition |
| Priority | P0..P3 | label `P1` (also `priority: P1`) | urgent/high/medium/low | Highest/High/Medium/Low(est) |
| Kind | ka kind | label (bug, chore, spike, epic, initiative) | label | issue type |
| Labels | yes | yes | yes | yes |
| Assignee (pull) | — | first login | email | display name |
| Hierarchy | yes | no | sub-issues | parent (epics, sub-tasks) |
| blocked_by | yes | no | `blocks` relations | no |
| Acceptance | ka items | task list under "## Acceptance" | task list under "## Acceptance" | no |
| Claims | ka claim (`authority: syre`) | `claim_as` assigned | `claim_as` assigned | `claim_as` assigned |

Every mapping goes through a typed enum with an exhaustive switch (`issueState`,
`stateReason` on GitHub; `stateType`, `priority`, `relationType` on Linear;
`statusCategory` on Jira); a value the tracker adds later falls to a stated default.

**Status in detail.**

- *GitHub Issues* has two states. Closed as completed is `done`, closed as not planned (or
  duplicate) `canceled`; open is `ready` with the ready label, else `backlog`. Syre pushes
  done and canceled as a close with that reason, ready as open with the label, anything else
  as open without it (running, review and the rest show as open: GitHub has no word for
  them). Kind and priority are labels Syre reads and writes back; a feature has none.
- *Linear*: triage and backlog are `backlog`, unstarted `ready`, started `running` (or
  `review` when the state's name says review), completed `done`, canceled `canceled`. A push
  picks the team's first state of the type its status needs; awaiting_decision and failed
  leave the state as it is.
- *Jira*: the status category `new` is `backlog` when the status is named Backlog, else
  `ready`; `indeterminate` is `running`, `review` when the name says review,
  `awaiting_decision` when it says blocked; `done` is `done`, `canceled` when the resolution
  or name says won't do, canceled, duplicate or declined. A push moves the issue with a
  transition to a status of the right category (and name, when the workflow has one);
  awaiting_decision and failed leave it. Descriptions are Atlassian Document Format, read
  and written as plain text.

**Claims.** ka has claims with an authority; the others have assignees. With `claim_as` set
(a bot account), Syre assigns that account while it leases an issue and unassigns it when
the lease ends, without touching the people assigned; a pulled issue assigned to it shows
as Syre's claim, and its other assignee is the issue's assignee in Syre. Without
`claim_as` nothing is claimed. Human assignees are pulled only: Syre never assigns a
person.

**Issue IDs.** The external ID is what Syre shows as the issue's ID: `api#41` on GitHub
(the repo's name and the number), `ENG-123` on Linear, `PLAT-12` on Jira.

## Credentials

Tokens live where forge tokens live: the hub's `settings`, sealed with the hub's secret
key and bound to `forge_token:<host>` ([forges.md](forges.md#storage-and-security)). A
person stores one with `PUT /api/forges/{host}/token {token}` for the tracker's host:
`github.com` (or the GHE host), `api.linear.app`, the Jira site's host. Each cycle the
adapter asks `tracker.Credentials` (the hub's `trackerCreds`, over the forge resolver's
`Token`) for its host's token: the stored token first, then `git credential fill` and `gh`
for GitHub, all non-interactive. Tokens are never in a tracker's config, a response, a
log or an error.

- GitHub: a fine-grained or classic token with issues read and write.
- Linear: a personal API key (sent as `Authorization: <key>`), or an OAuth token
  (`lin_oauth_…`, sent as Bearer).
- Jira Cloud: an API token with `email` in the config (HTTP Basic); Jira Data Center: a
  personal access token without `email` (Bearer).

## Rate limits

Every adapter (and every forge client) sends its requests through `internal/ratelimit`,
one client shared per kind of caller, so a host's limits hold all of its requests:

- It reads `Retry-After` (seconds or a date), GitHub's `X-RateLimit-Remaining`/`Reset`
  (Unix seconds), GitLab's `RateLimit-*`, Linear's `X-RateLimit-Requests-*` (Unix ms) and
  Jira's `X-RateLimit-Reset` (a time). A 429, or a 4xx that says no request remains or to
  retry after (GitHub's 403, Linear's 400), is a limit; so is a GraphQL error with code
  `RATELIMITED`.
- A limit that ends within 10 s is waited out and the request sent once more; a longer one
  fails at once with a `*ratelimit.Error` naming when it ends. A successful answer that used
  the window's last request holds the next one until the reset, so the limit is not hit.
- The syncer skips a tracker whose cycle hit a limit until it ends (its last error says
  until when); a person's sync now still asks and reports it.

## The web app

Projects and repos → a project's **Trackers** connects one with its kind's typed settings,
shows its last pull and push and its last error (a rate limit says until when), pauses it,
syncs it now, and pastes the token the hub keeps for its host (write-only, the forge token
store). A repo's **Release** switch there sets its release gate on external CI, with its
head's external state, the failed job's digest and a link to the CI; a pipeline run's
detail and Ship show a commit's external CI too.

## Tests

`internal/tracker/trackertest.Run` is the **contract** every adapter passes, through the real
`Syncer` and a real SQLite store: a person's issue is pulled with its fields; a cycle with
nothing changed writes nothing; Syre's lease (and a checked acceptance item) shows in the
tracker; a person's retitle is pulled while Syre keeps the status; an issue filed in Syre
appears with its title and priority; Syre's done shows as done and its echo is not taken
for a change. ka runs it against a real store in a bare git repo; GitHub, Linear and Jira
against `httptest` fakes of their APIs that keep issues in memory. Each adapter also maps a
recorded page of its API (`testdata/`) and turns a rate-limited answer into a
`*ratelimit.Error`. No test calls a real tracker.

## Not done

- GitHub sub-issues and issue dependencies, Jira issue links (blocked_by), Jira acceptance
  (no checklist field), comments in any direction.
- Webhooks: never (decision 6).
- An MCP surface: trackers are a person's configuration (REST only).
