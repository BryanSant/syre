# Factory modules: domains behind contracts (design)

Status: built (F2.5). The pipeline, blob, deploy, incident, git host, registry, runbook
([runbooks.md](runbooks.md)), maintenance ([maintenance.md](maintenance.md)), snapshot
([snapshots.md](snapshots.md)), review ([review.md](review.md)), provenance
([provenance.md](provenance.md)) and alert ([alerts.md](alerts.md)) domains follow it.
F8's adapters plug into it as consumer interfaces satisfied in the root: the release
gate's external CI (`deploy.ExternalChecks`, [forges.md](forges.md)), ref polling
(`githost.Remotes`), the tracker adapters' credentials ([trackers.md](trackers.md)), the
external registries' pull credentials (`deploy.Registries`,
[registry.md](registry.md#external-registries)) and the alert sources' path into
incidents (`alert.Incidents`, [alerts.md](alerts.md)).
Linked from [factory.md](factory.md).

The open-source product ships as two binaries, `syre` (the hub) and `syred` (the machine
daemon), and stays that way. Syre Cloud may later run the same features as separate
services: an issue tracker, a git host, an OCI registry, a fleet manager, pipelines,
deploys, incidents. Factory code is written so that such a split is a wiring change, not
a rewrite:

- each **domain** is a package tree with one contract (its `Service`), its own store and
  tables, its own REST handler and its own syred side;
- domains meet only through **small interfaces the consumer declares**, **typed events**
  delivered from a durable outbox, and **`fleet.Dispatcher`** for running work on
  machines;
- one **composition root** in the hub builds them and adapts the legacy core (projects,
  repos, issues, chats, the fleet) to the interfaces they declare.

Today every seam is an in-process call. In Cloud a seam becomes a typed client of the
same contract; nothing else in the domain changes.

## A domain's packages

A domain `D` (by example, `pipeline`) owns:

| Package | What | Example |
|---|---|---|
| `internal/D` | Types, the `Service`, the `Store` interface it needs, the events it emits, the interfaces it needs from others, its event subscribers | `internal/pipeline` (`service.go`, `store.go`, `dispatch.go`, `subscribers.go`, `retention.go`, `view.go`), `internal/deploy`, `internal/incident` (`service.go`, `respond.go`), `internal/githost`, `internal/registry` (`service.go`, `gc.go`, `view.go`), `internal/runbook` (`service.go`, `dispatch.go`, `view.go`, `diff.go`), `internal/maintenance` (`service.go`: schedules and the hub timers; `params.go`: the kinds and the judge; `respond.go`), `internal/snapshot` (`service.go`: recording and pulling turns; `view.go`: lists, diffs, files; `restore.go`: fork and revert; `retention.go`), `internal/review` (`service.go`: views and verdicts; `diff.go`: scopes and seen files; `comments.go`: inline comments, Request changes, outdating; `guide.go`: cross-review, guides, reconcile, the reviewer's reads; `ci.go`), `internal/provenance` (`service.go`: recording a landed merge, trailers; `attribute.go`: lines to turns through the snapshots; `matcher.go`: the hunk parser, normalizer, fingerprints and matcher; `blame.go`: lookups; `comments.go`: the work's review comments on blamed lines; `retention.go`), `internal/alert` (`service.go`: sources and the poll loop; `sources.go`: the `Source` interface and its Alertmanager, Datadog and Grafana pollers), `internal/epic` (`service.go`: fan-out starts, fan-in merges in the shadow repos, the final gate and the one delivery; `sync.go`: the default branch's new heads merged into open epics) |
| `internal/D/Dsql` | The SQLite `Store`, its schema file | `internal/pipeline/pipelinesql` (`schema.sql`), `internal/deploy/deploysql`, `internal/incident/incidentsql`, `internal/githost/githostsql`, `internal/registry/registrysql`, `internal/runbook/runbooksql`, `internal/maintenance/maintenancesql`, `internal/snapshot/snapshotsql`, `internal/review/reviewsql`, `internal/provenance/provenancesql`, `internal/alert/alertsql`, `internal/epic/epicsql` |
| `internal/D/Dhttp` | An `http.Handler` with the domain's REST routes | `internal/pipeline/pipelinehttp`, `internal/blob/blobhttp`, `internal/deploy/deployhttp`, `internal/incident/incidenthttp`, `internal/githost/githostapi`, `internal/registry/registryapi`, `internal/runbook/runbookhttp`, `internal/maintenance/maintenancehttp`, `internal/snapshot/snapshothttp`, `internal/review/reviewhttp`, `internal/provenance/provenancehttp`, `internal/alert/alerthttp`, `internal/epic/epichttp` (the registry's `registryapi` also serves the external registries, `ExternalsHandler`); the git host also has `githosthttp` (git's smart HTTP protocol) and `githostssh` (git over SSH), the registry `registryhttp` (the OCI Distribution API at `/v2/`), each with an authenticator (below) |
| `internal/worker/D` | The syred side, registered with the daemon by message type | `internal/worker/pipeline` (`module.go`), `internal/worker/blob` (uploads and downloads), `internal/worker/deploy` (the applier: binary and compose services), `internal/worker/check` (the checks of deployed services), `internal/worker/githost` (keeps the git credential the hub sends, and this machine's mirrors of hosted repos), `internal/worker/runbook` (applies runbooks, and proves them on disposable guests), `internal/worker/maintenance` (measures what a maintenance check asks of the machine), `internal/worker/snapshot` (sends chat turns' snapshots, serves the hub's pulls, restores turns; the chat manager takes the snapshots). Not a domain but shared by them: `internal/worker/checkout` prepares every new checkout from its `.syre/checkout.toml` ([checkouts.md](checkouts.md)) |
| `internal/protocol/D.go` | The wire messages (JSON on the existing link and spool) | `internal/protocol/pipeline.go`, `blob.go`, `deploy.go`, `check.go`, `githost.go`, `runbook.go`, `maintenance.go`, `snapshot.go` |
| `web/src/features/D` | Models, API service, store, Solid components | `features/pipeline`, `features/deploy`, `features/incident`; `features/ship` (the Ship view) reads the deploy and incident features |

A small pure package two sides share is fine too: `internal/decision` summarizes
decision timing for both the hub's Review code and the deploy domain (factory.md,
"Decision timing"). A file format the domain reads on both sides goes in its own package
so syred does not link the hub's code: `internal/pipeline/spec` is the pipeline file's parser,
`internal/deploy/spec` the deploy file's, `internal/runbook/spec` the runbook's, `internal/incident/signature` the log-line
normalization the checks and the incidents share, `internal/maintenance/probe` the
measurements of maintenance checks (the hub measures its own disk, TLS probes and
backups with it, syred the rest). `internal/oci` (image formats, layouts,
archives and Syre's one OCI client) is such a package too: the registry reads what
clients push with its types, syred pushes and pulls images with its client, and the hub
reaches external registries with it. `internal/sigv4` (AWS Signature Version 4, standard
library only) signs the AWS calls Syre makes: ECR's `GetAuthorizationToken` and the S3
protocol of a blob store in a bucket; `internal/gcpauth` trades a Google service account's
key for an access token (GAR's password, a Cloud Storage blob store's token).
`internal/deploy/gitops` is the gitops environments' edit rules and Argo CD client, pure
of the hub ([gitops.md](gitops.md)); `internal/blob/objecttest` an in-memory S3 or Cloud
Storage bucket for tests.

**Where a domain's edge goes** is decided by asking whether Syre Cloud would run the two
halves as separate services. Environments, targets and secret sets are not a domain of
their own: a deploy joins a release and an environment, and approving, superseding,
choosing targets and decrypting a secret set are one piece of state, so `internal/deploy`
holds them all (factory.md, "Deploys"). Checks and incidents are two halves of one
domain on the two sides of the link: syred's checks (`internal/worker/check`) know only
what runs on their machine and report state changes; the hub's incident domain
(`internal/incident`) owns everything after (fingerprints, rollbacks, issues). The check
side reads what the applier runs through the deploy worker's read-only `Deployed`.
Maintenance is a domain of its own, not part of incidents: a maintenance check has no
release, environment or rollback, and Cloud would run a scheduler of host checks apart
from deploys. The two meet only in the issue tracker, each through its own `IssueFiler`
([maintenance.md](maintenance.md), "Why its own domain").

`internal/D` must not import `internal/controller`, `internal/store`,
`internal/store/sqlite`, `internal/worker` or another domain's internals (its exported
contract is fine: the pipeline domain uses `blob.Digest` and `blob.Referrer`). Its logic
is tested against fakes with no hub running (`internal/pipeline/service_test.go`: a fake
Dispatcher and fake Repos over the domain's own SQLite store).
`TestDomainsDoNotDependOnTheHub` (`internal/controller/compose_test.go`) checks the
dependencies of every domain package; a new domain adds its packages to its list.

## The Service

`Service` is the domain's contract: exported methods taking a `context.Context`, plain
data in and out, typed errors (`pipeline.ErrNotFound`, `pipeline.ErrInvalid`; wrapped with
what was wrong). Everything outside the domain calls these methods only: its REST handler,
the controller's MCP tools, `inspect` kinds and pulse text, other domains through their own
interfaces. There is no domain logic in an MCP handler: `inspect kind=pipeline`
(`internal/controller/pipeline_surface.go`) formats what `Service.Get`, `List` and `View`
return.

**Finite states are typed.** Every state, kind or outcome a domain or its protocol
messages have is a named string type with a const block (`protocol.DeployState`,
`deploy.EnvironmentKind`, `deploy.Trigger`, `protocol.ServiceKind`,
`protocol.HealthVerdict`), never a bare `string`; the wire carries the plain lower-case
value. A switch over one names every value (the `exhaustive` linter, with `default` not
counting). A closed set of variants that carry different data is a sealed interface
marked `//sumtype:decl` for `gochecksumtype` (`deploy.Outcome`: succeeded, failed with an
error, rolled back or canceled with a reason; `deploy.Event`, the events the domain
publishes). Errors are compared with `errors.Is`/`errors.As`, and an error dropped in
plumbing carries a one-line reason.

`New(Deps)` builds a Service from what it needs, each a field: its store, the interfaces
it declares, the Dispatcher, the bus, a logger. A domain attaches itself to the
Dispatcher in `New` (its queue, its message handlers, its machine watchers).

## Stores and schema files

A domain's `Store` interface is declared in `internal/D`, small, with no method of another
domain. Its SQLite implementation shares the hub's database (`SQLiteStore.DB()`: one
connection, so transactions stay short) and keeps its tables in its **own schema file**,
embedded in the `Dsql` package and registered from an init func:

```go
//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "pipeline.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "pipeline_runs", Label: "Pipeline runs", RowBytes: 600,
		Tables: []string{"pipeline_runs", "pipeline_steps", "artifacts"}}}})
}
```

Every database is created with the base schema and every registered file and recorded in
`schema_files` with their checksums; a database that records another set or another
checksum is refused, exactly as for the base schema. `sqlite.SchemaChecksum` covers them
all, so a self-update that changes a domain's tables is a schema change. Schema files are
edited in place: there are no migrations. `Storage` puts the tables on their own line of
Settings → Storage.

**No SQL joins and no foreign keys to another domain's tables.** Other domains' rows
(projects, repos, machines, tasks) are named by id only. What a cascade used to do is an
event: deleting a repo publishes `events.RepoDeleted` and the pipeline domain deletes that
repo's runs. Foreign keys inside a domain are fine (`pipeline_steps` → `pipeline_runs`).

A domain's sids (`pl…` for pipeline runs) are minted and resolved by its own store
(`ids.New` against its table); the base store's `ResolveID` knows only the base schema's
kinds.

## One http.Handler per domain

`Dhttp.New(svc)` returns an `http.Handler` that also lists its routes and who may call
each (`hubapi.Module`, `hubapi.Route{Pattern, Access}`; `Access` is a person, a machine
credential, either, or public: a request that authenticates itself, as a machine's join
code does in `machineauthhttp`). The hub mounts every route behind the authentication it names
(`(*Server).mountModules`), so the domain never sees sessions, devices or machine
credentials. JSON in and out goes through `hubapi.WriteJSON`, `WriteError`, `DecodeJSON`;
the handler maps the domain's errors to status codes. Path ids are resolved by the
domain (an id or sid; a project's name through `Repos`). A person's routes get who the
person is from `hubapi.PersonName(ctx)` (the deploy domain records an approver with it);
MCP credentials never pass a person's authentication, so a route that must be a person's
(approving a deploy) is one by being a `hubapi.Person` route.

The git host is the exception that proves the rule: git's smart HTTP protocol is not
REST, and git authenticates with HTTP Basic, so `githosthttp` is mounted at `/git/` as
is and asks a `hubapi.Authenticator` (the hub's `tokenAuth`, over its device, machine
and MCP credentials) for a `hubapi.Principal`. The SSH server (`githostssh`, on its own
listener, `[git] ssh_listen`) asks a `githostssh.Authenticator` (the hub's `gitSSHAuth`:
a machine's fleet key, a person's added key) the same. Who may read and write is the
domain's own decision (`githost.Authorize`), shared by both. Its REST routes (SSH keys,
mirrors) are an ordinary `hubapi.Module`, `githostapi`. The registry is the same shape:
`registryhttp` (the OCI Distribution API) is mounted at `/v2/` as is, with the same
`tokenAuth`, `registry.Authorize` decides, and `registryapi` is its `hubapi.Module`.

## Consumer-side interfaces

A domain that needs something of another declares the smallest interface it can, in its
own package, and the composition root satisfies it:

| Interface | Declared by | Satisfied by |
|---|---|---|
| `pipeline.Repos` (repo, project, find by ref) | pipeline | `coreRepos`, the legacy core's projects and repos (`compose.go`) |
| `pipeline.Blobs` (`Stat`) | pipeline | the blob store |
| `pipeline.Updates` (browser `fleet.update`) | pipeline | `browserUpdates` |
| `pipeline.Registry` (`PushImage`: record a run's image from the blob store, tagged with its commit; `UntagImage`: its retention) | pipeline | `registryImages` (compose.go) over `registry.Service` (none without a blob store: a run that built images ends in error) |
| `blob.UploadScope` (`AcceptsUpload(machine, run)`) | blob | `pipeline.Service` |
| `blob.DownloadScope` (`AcceptsDownload(machine, scope, digest)`) | blob | `downloadScopes` (compose.go): `deploy.Service` (a deploy applying on that machine whose release pins the digest) or `githost.Service` (that machine's mirror's pending bundle) |
| `blob.Referrer` (`ReferencedDigests`): the marks of the blob collector | blob | `pipeline.Service` (artifact rows); `blob.Pins` with `deploy.Service` (live releases), `githost.Service` (pending mirror bundles) and `registry.Service` (every manifest, layer and config it records) |
| `registry.Projects` (every project: id, sid, name) | registry | `coreRegistryProjects` |
| `registry.Keeper` (`Keep`: protect a blob about to be named from the collector) | registry | `blob.Service` |
| `registry.Sealer` (seal and open an external registry's credential, bound to its host) | registry (`Externals`) | `registrySealer` (the hub's secret key, `secrets.RegistryCredential`) |
| `registry.ForgeTokens` (`Token`: GHCR's fallback, the GitHub token of the forge token store) | registry (`Externals`) | `trackerCreds` (`tracker_api.go`) |
| `registry.Updates` (browser `fleet.update`, kind `registry_push`) | registry (`Externals`) | `browserUpdates` |
| `deploy.Registries` (`PullCredential`: the pull-only credential a target asks for to pull an external image a release pins) | deploy | `registryPulls` (compose.go) over `registry.Externals.PullCredential` |
| `deploy.Projects` (project, find, a project's repos) | deploy | `coreProjects` |
| `deploy.Machines` (a machine's role, whether it allows deploy work) | deploy | `coreMachines` (the machine policy, as the placement gate reads it) |
| `deploy.Artifacts` (`FindArtifact`, `FindImage`: a binary service's artifact, a compose service's images) | deploy | `pipeline.Service` |
| `deploy.Sealer` (seal and open a secret set) | deploy | `hubSealer` (the hub's secret key, bound with `secrets.SecretSet`) |
| `deploy.Audit` | deploy | `hubAudit` (the audit log) |
| `deploy.ExternalChecks` (`CommitChecks`: a commit's external CI, for the release gate) | deploy | `forgeChecks` (`external_checks.go`) over the repo's `forge.Client.CommitChecks` ([forges.md](forges.md#external-ci-commitchecks)) |
| `deploy.ManifestRepos` (`Clone`, `Push`: a gitops environment's manifests repo, fast-forward only) | deploy | `manifestRepos` (`gitops_repos.go`): `githost.Service.Clone`/`PushFrom` for a hosted repo, git over HTTPS with the stored forge token for an external one ([gitops.md](gitops.md)) |
| `deploy.Applier` (the apply seam: a deploy's targets, the releases it refuses, starting a queued deploy) | deploy (its own two implementations, not the root's) | `syredApplier` (machines' syred, dispatch.go) and `gitOpsApplier` (the hub's gitops runner) |
| `incident.Deploys` (find a project, environment, release; list deploys; `RollbackDeploy`; `Redactor`) | incident | `deploy.Service` |
| `incident.IssueFiler` (file a bug issue, read, comment, reopen, hold, count open incident issues) | incident | `coreIssues`, the legacy core's issues, holds and comments (`compose.go`) |
| `incident.Updates` (browser `fleet.update`) | incident | `browserUpdates` |
| `githost.Repos` (a repo with its projects; find one by project and name) | githost | `coreHostedRepos` |
| `githost.Credentials` (mint a git credential for a machine the hub attaches to) | githost | `machineGitCredentials` (the hub's machine credentials; none with `--no-auth` or for a joined machine) |
| `githost.Machines` (a machine by reference; the machine whose fleet key has a fingerprint) | githost | `coreGitMachines` (the fleet's workers and `transfer_keys`) |
| `githost.Remotes` (the repos with an external remote; the git environment, with a stored token, to read one) | githost | `coreRemotes` (`remote_polling.go`: the legacy core's repos, the forge token store) |
| `runbook.Projects` (project, find a project or one of its repos) | runbook | `coreRunbookProjects` |
| `runbook.Environments` (an environment's approval policy and targets; a secret set's values for a tofu step) | runbook | `deployEnvironments` over `deploy.Service` (`Environment`, `SecretValues`) |
| `runbook.Machines` (a machine's OS from its facts; the machines that can make disposable guests) | runbook | `coreRunbookMachines` |
| `runbook.Updates` (browser `fleet.update`) | runbook | `browserUpdates` |
| `maintenance.Projects`, `maintenance.Machines` (a machine by reference, its OS) | maintenance | `coreMaintenanceProjects`, `coreMaintenanceMachines` |
| `maintenance.IssueFiler` (file a chore, read, comment, count open maintenance issues) | maintenance | `coreMaintenanceIssues`, over the same legacy-core issues as `coreIssues` (shared `fileSystemIssue`, `commentAsSyre`, `openLabelledIssues`) |
| `maintenance.Runbooks` (`Applied`: the revision last applied to an environment) | maintenance | `runbookApplied` over `runbook.Service.LastApplied` |
| `maintenance.Mirrors` (a hosted repo's mirror: in sync, since when it lags) | maintenance | `hostedMirrors` over `githost.Service.Mirror` |
| `maintenance.Updates` (browser `fleet.update`) | maintenance | `browserUpdates` |
| `alert.Incidents` (`ReportAlert`: an alert that started or stopped firing, into the incident path) | alert | `incident.Service` |
| `alert.Projects` (a project by reference; one of its environments by reference) | alert | `alertProjects` (the legacy core's projects, `deploy.Service.Environment`) |
| `alert.Sealer` (seal and open a source's credentials, bound to its id) | alert | `alertSealer` (the hub's secret key, `secrets.AlertSource`) |
| `alert.Updates` (browser `fleet.update`, kind `alert_source`) | alert | `browserUpdates` |
| `tracker.Credentials` (`Token`: a tracker's API token by host) | the tracker adapters (`internal/tracker`, the legacy core's sync adapters, not a factory domain) | `trackerCreds` (`tracker_api.go`) over the forge resolver's token discovery ([trackers.md](trackers.md#credentials)) |
| `snapshot.Shadows` (a repo's shadow repo; delete it; gc it) | snapshot | `githost.Service` (`Shadow`, `DeleteShadow`, `GCShadow`: the git host's bare-repo machinery, under `<git dir>/shadow`) |
| `snapshot.Chats` (a chat by id or sid, its transcript, create a fork's chat) | snapshot | `coreSnapshotChats` (`snapshots.go`) |
| `snapshot.Repos` (where a machine gets a repo's history, a machine or repo by reference) | snapshot | `coreSnapshotRepos` |
| `blob.UploadScope` and `blob.DownloadScope` for turn bundles | blob | `snapshot.Service` (a pending pull's id; a restore's op id), in `uploadScopes` and `downloadScopes` |
| `review.Work` (a review's subject: an issue's work, or a task's; its author chat, repos, branches, acceptance) | review | `coreReviewWork` (`review_core.go`) |
| `review.Snapshots` (a chat's turns, diffs and files) | review | `snapshot.Service` |
| `review.Shadows` (a repo's shadow repo: quotes, patches, hunks) | review | `githost.Service` |
| `review.Reviewers` (make, prompt, read and close an agent reviewer's chat) | review | `coreReviewers` (`crossreview.go`) |
| `review.Runs` (what a cross-review verdict does to the issue run: complete, escalate, next turn, comment; the retry limit) | review | `coreReviewRuns` |
| `review.Delivery` (carry out a person's verdict: delivery, or the changes as the next turn of the work's chat) | review | `coreReviewDelivery` over the core's `decideTask` (`reviews.go`) |
| `review.CI` (a head's pipeline run; its external CI) | review | `reviewCI` over `pipeline.Service` and the forge's `CommitChecks` |
| `provenance.Snapshots` (a chat's turns; commits fetched into a shadow repo through the pull path, `FetchCommits`) | provenance | `snapshot.Service` |
| `provenance.Shadows` (a repo's shadow repo: blame, patches, the turns' chain) | provenance | `githost.Service` |
| `provenance.Issues` (what a landed merge delivered: issue, task, the work's chats, summary, pinned decisions) | provenance | `coreProvenanceIssues` (`provenance.go`) |
| `provenance.Chats` (a chat's agent and model; each turn's prompt) | provenance | `coreProvenanceChats` |
| `provenance.Repos` (a repo by id or sid) | provenance | `coreProvenanceRepos` |
| `provenance.Reviews` (the review comments of the work a landed merge delivered that left the review: sent, outdated, resolved) | provenance | `reviewComments` (`provenance.go`) over `review.Service.Delivered` |
| `epic.Work` (issues, an issue's epic and children, repos and a repo's default branch, chats, commit messages, resolution issues, notes, a machine for the gate, the delivery task) | epic | `coreEpicWork` (`epic_core.go`) |
| `epic.Snapshots` (the latest stored state of a child's chats; restores; the default branch's head fetched into a shadow repo, `FetchCommits`) | epic | `snapshot.Service` |
| `epic.Shadows` (a repo's shadow repo: the integration branch, merges) | epic | `githost.Service` |
| `hubapi.Authenticator` (a tool's request's `hubapi.Principal`: git over smart HTTP, a registry client) | hubapi, for githosthttp and registryhttp | `tokenAuth` |
| `githostssh.Authenticator` (a public key's `hubapi.Principal`) | githostssh | `gitSSHAuth` (`--no-auth`, else `githost.Service.PrincipalForKey`) |

Interfaces at a service boundary are the contract, and a test's fake is their second
implementation; the rule against single-implementation interfaces is about third-party
drivers and adapters. Store errors of the legacy core reach a domain as its own errors
(`pipelineErr` keeps the message and makes it match `pipeline.ErrNotFound`).

An event says what happened and lets others react in any order; a call through a
consumer's interface is for when one domain decides what another does next and in what
order. The incident domain rolls a deploy back *before* it files the issue, so its own
subscriber to `IncidentOpened` calls `incident.Deploys.RollbackDeploy`, then
`IssueFiler.File`; two subscribers of one event would not keep that order.

## Events

Cross-domain reactions go through typed events on the hub's bus (`internal/events`),
never through a call into the reacting domain or a read of another domain's tables.

```go
// An event: a struct with a stable type name, stored as JSON.
type RunFinished struct{ RunID, RepoID, State string; Artifacts []ArtifactFile; ... }
func (RunFinished) EventType() string { return "pipeline.run_finished" }

// Publish from code that is not in a store transaction.
bus.Publish(ctx, events.MergeLanded{RepoID: id, Branch: "main", SHA: sha})

// Publish in the transaction of the change: an event exists if and only if it committed.
func (s *Store) FinishRun(ctx context.Context, end pipeline.RunEnd, evs ...events.Event) (bool, error) {
	// ... update the run, insert its artifacts, then:
	if err := s.outbox.AppendTx(ctx, tx, evs...); err != nil { return false, err }
	return true, tx.Commit()
}
// ... and kick the bus after the commit: bus.Kick().

// Subscribe a named handler (in the composition root).
events.On(bus, "pipeline.run-merged-commit", pipes.OnMergeLanded)
```

**Delivery.** Events go to the `event_outbox` table (`internal/events/eventsql`, its own
schema file) and the bus delivers each to every subscriber of its type, in process, one
event at a time. A handler that returns an error (or panics) is retried alone, with
backoff from 1 s doubling to 10 minutes; subscribers that handled the event are not called
again. After 50 failed attempts the bus gives up on the event and logs it. Delivered events
are kept a week, given-up ones a month.

**At least once: handlers are idempotent.** The hub can stop after a handler ran and
before the outbox recorded it, so a handler may see an event twice, and after a retry
events may arrive out of order. Key what a handler creates by the event (`events.Meta.ID`:
`OnMergeLanded` queues the run with `Key: "merge:<id>"`, a unique column), make it a no-op
when its effect is there already (`OnRepoDeleted` deletes what is left), or say in a
comment why a repeat is harmless (the pulse subscriber: a trigger shown twice). A handler
returns an error only for what a retry can fix (the database was busy); a request that
can never succeed (a repo deleted since) is logged and dropped.

Subscriber names are stable (the outbox records which names handled an event), unique,
and say who reacts to what: `<domain>.<what it does>`. Subscribe everything before the
bus runs.

Events of today:

| Event | Published by | Subscribers |
|---|---|---|
| `events.IssueReviewReady` | an issue run that passed its gate (`completeIssueRun`) | epic: queue the child's fan-in and merge it into the integration branch |
| `snapshot.TurnSnapshotted` (epic) | snapshot | epic: retry the fan-ins waiting for the turn |
| `events.MergeLanded` (with the issue the task delivered) | delivery (direct merge, PR merged or seen merged) | pipeline: queue a run on the default branch (not for a hosted repo: its push does); incident: record the fix of the incidents that filed the issue; githost: record the merge as a polled repo's known head, so a poll does not take it for a push; snapshot: start the issue's chats' retention clock; provenance: record the merge (with the work's review comments) and attribute its lines to turns; epic: merge the default branch's new head into every open epic's integration branch in the repo |
| `events.ChatDeleted` | the chat API (`deleteChat`) | snapshot: reap the chat's rows, shadow refs and machine refs |
| `snapshot.TurnSnapshotted` | snapshot, when a turn's snapshots of a repo are in the shadow repo | review: outdate the sent comments whose lines the turn changed |
| `review.RoundDecided` | review, when a round gets its verdict (a person's or an agent reviewer's) | none yet |
| `events.RepoDeleted`, `events.ProjectDeleted` | the work API | review: forget a repo's comments and seen files, a project's reviews; provenance: forget a repo's or a project's merges and hunks; snapshot: delete a repo's rows and shadow repo, reap a project's chats; maintenance: delete a project's schedules; runbook: delete the revisions, proofs, applications and grants; pipeline: delete the runs; deploy: forget heads and the project; incident: delete a project's incidents; githost: move a deleted repo's bare repository to `<git dir>/deleted`; registry: forget a project's repositories, and its push targets and pushes; alert: delete a project's sources |
| `githost.RefsUpdated` | githost, with the refs a push (smart HTTP or SSH) or import changed (and at start, for a push whose record was lost); and `Polled`, when a poll saw an external remote's default branch move ([githost.md](githost.md#pushes-made-outside-syre)) | pipeline: queue a run at the new head of the default branch (a polled commit only when it has no run yet); githost: ask a hosted repo's mirror to catch up; epic: merge the default branch's new head into every open epic's integration branch in the repo |
| `pipeline.RunFinished` | pipeline, with the run's end (its artifacts and images, the commit's deploy file and the compose files it names, its runbook and scripts) | controller: the `pipeline_failed` pulse trigger; deploy: record the repo's head, build a release; runbook: record a revision of the repo's runbook; registry: queue the pushes of a passed default-branch run's images to the project's external repositories |
| `runbook.ApplicationRequested`, `runbook.ApplicationFinished` | runbook, when an application waits for a person and when it ends | none yet |
| `maintenance.CheckTripped` | maintenance, when a schedule's result crosses a threshold (or goes from warn to fail) | maintenance: file the issue, or note the open one (idempotent per trip) |
| `maintenance.CheckResponded` | maintenance, once a trip's issue was dealt with | controller: the `maintenance_tripped` pulse trigger |
| `maintenance.CheckRecovered` | maintenance, when a tripped schedule is ok again | maintenance: a note on its issue |
| `deploy.ReleaseCreated` | deploy, with the release | deploy: ask for a deploy in the first environment |
| `deploy.DeployRequested` | deploy, with the deploy | controller: the `deploy_awaiting_approval` pulse trigger |
| `deploy.DeployFinished` | deploy, with the deploy's end | deploy: promote a success to the next environment; incident: resolve the open incidents of services the deployed release no longer has; controller: the `deploy_rolled_back` pulse trigger |
| `incident.IncidentOpened` | incident, with the opening (new or reopened) | incident: respond (the watch window's rollback through `incident.Deploys`, then the issue through `IssueFiler`; idempotent per opening) |
| `incident.IncidentResponded` | incident, once it responded | controller: the `incident_opened` pulse trigger; controller: Play again for a project whose Autopilot finished, when the response filed or requeued an issue |
| `incident.IncidentResolved` | incident, when its check stayed green | incident: a note on its issue; controller: the `incident_resolved` pulse trigger |

The legacy core's events live in `internal/events` (`core.go`) until that core is a
domain of its own. A domain's events live in its package.

## fleet.Dispatcher

`internal/fleet` is the seam a domain uses to run work on machines. It never sees the
hub's WebSocket links, spool or placement code:

```go
type Dispatcher interface {
	AddQueue(q Queue)                // placed in every scheduler pass
	Kick()                           // ask for a pass soon
	Send(machine, msgType string, payload any) error              // current link, no wait
	Reply(ctx context.Context, to Link, msgType string, payload any) error // that link, waits
	ReplyFrame(ctx context.Context, to Link, frame []byte) error   // a binary frame on that link
	Handle(msgType string, h Handler)       // machines' messages by type
	HandleFrame(kind byte, h FrameHandler)  // binary frames by first byte
	Watch(kind string, w Watcher)           // Linked / Current / Unlinked
	Machine(ctx context.Context, id string) (Machine, bool)
}

type Queue interface {
	Schedule(ctx context.Context, p Placer)       // place what it can
	Running(ctx context.Context) ([]Slot, error)  // each holds a slot on its machine
}

type Placer interface {
	Place(ctx context.Context, ask Ask, start func(Placement) bool) bool
}
```

- **Placing.** In every scheduler pass, after queued tasks and before new issue runs, the
  hub calls each queue's `Schedule`. For each piece of queued work the domain builds an
  `Ask`: its work class (`protocol.Work*`, which the machine policy and admission judge),
  its `Requires` (`fleet.Requires`: machine, os, arch, gpu, min RAM, tools), whether it
  needs a container, what holds match, its project/repo/ref (placement rules), and the repo
  it reads (machines with a checkout are preferred; a repo without a remote runs only on
  those). `Place` runs the placement gate and scorer; when a machine takes it, `start`
  claims the work in the domain's store and `Send`s it, and only when that succeeds is the
  placement booked (log, slot, launch reserve). Work no machine can take is noted as
  waiting and the scheduler runs again when a gate opens.
- **Slots.** `Running` lists the domain's work running on machines; each holds one of its
  machine's slots like an issue run.
- **Replies.** `Handle(type, h)` routes a machine's messages to the domain. Spooled
  messages are applied at most once, in order, and the spool's applied seq advances at
  once for a domain's message types. `HandleFrame` does the same for binary frames.
- **Machines.** `Watch(kind, w)`: `Linked` with the work of `kind` the machine's
  `worker.hello` lists as still running (`WorkerHelloPayload.Active[kind]`), `Current` once
  everything it spooled before that link is applied (what it neither runs nor reported is
  lost: the pipeline domain ends such runs in `error`), `Unlinked` when the link ends (the
  blob domain aborts that link's uploads). A `Link` is a machine and a connection number,
  so per-link state ends with its link.

The hub's implementation is `fleetDispatcher` (`internal/controller/fleet_dispatch.go`)
over its links, spool, placement gate and slot count.

## The syred handler registry

On syred, a domain's side registers with the daemon's `hublink.Registry`
(`internal/worker/hublink`) instead of growing the daemon's message switch:

```go
func NewModule(r *hublink.Registry, host Host, logger *slog.Logger) *Module {
	m := &Module{host: host, logger: logger}
	r.Handle(protocol.MsgPipelineRun, m.onRun)          // hub messages by type
	r.Handle(protocol.MsgPipelineCancel, m.onCancel)
	r.Spool(protocol.MsgPipelineStep, spool.ClassTaskEvent)    // outgoing, spooled
	r.Spool(protocol.MsgPipelineResult, spool.ClassFinalStatus)
	r.ReportActive(ActiveKind, m.runs.ids)              // worker.hello's active work
	return m
}
```

`OnLink(fn)` gives a domain that streams frames of its own each hub link
(`hublink.Link`: push a message or frame, done when it ends); the blob uploader and
downloader use it. `HandleFrame(kind, fn)` routes the hub's binary frames by their first
byte (the downloader's blob data frames).
Handlers must not block: long work goes in a goroutine bounded by the context they get.
What the module needs of the daemon it declares as a small `Host` (send, admission,
the workdir root, this machine's facts, uploads), which the daemon adapts
(`internal/worker/daemon_modules.go`, the one place a domain's syred side is attached).

## The composition root

`internal/controller/compose.go` is the one place the hub builds and wires the domains:

1. the event bus over its outbox in the hub's database;
2. the blob store from configuration, and `blob.Pins` (Referrers other domains add);
3. each domain's store and `Service` (`pipeline.New`, `blob.New`), with the Dispatcher
   and the adapters of the legacy core;
4. every event subscription, by name;
5. the domains' retention steps (run after the base schema's in each compaction pass; a
   step whose Referrers fail is skipped that pass): pipeline, deploys, incidents,
   maintenance, snapshots, provenance, registry;
   then the blob collector (`blob.Service.Collect`, mark and sweep over every Referrer);
6. the domains' REST handlers, mounted with `mountModules`.

`NewServer` composes from configuration; the test hub composes with no blob store. The
controller keeps `h.mods` (bus, services, pins) for the surfaces that are its own: MCP,
`inspect`, pulse, Settings → Storage. Code outside the root reaches a domain through its
`Service` only.

## Core packages

The legacy core in `internal/controller` is split, cluster by cluster, into sibling core
packages (`internal/<name>`, singular; `internal/<name>http` only where REST handlers
move). A core package is not a factory domain: it has no store of its own and no events,
and it may use `store` types behind a narrow `Store` interface it declares (which
`store.Store` satisfies), as `internal/tracker` and `internal/orchestrator` do. Like a
domain it has one `Service`, built by `New(Deps)`, and it never imports
`internal/controller`, `internal/worker` or another core package: every cross-package
edge is an adapter in the controller.

What the controller gives a core package:

- **Kernel adapters** (`internal/controller/kernel.go`): `hubLinks` (`fleet.Links` and
  `Send`, `Disconnect`), `hubChats` (send a chat a turn, emit an event into it, with
  `hubchat.SendRequest` and `hubchat.EmitOpts`), `hubTimeline` (record a fleet event),
  `hubBackground` (run work on the hub's lifetime), `browserUpdates` and `hubAudit`.
  A package's own adapters, which bridge it to the controller's other clusters, live in
  `internal/controller/wire_<name>.go`.
- **`fleet.Links`** (`Linked`, `Request`, `Label`) beside `fleet.Dispatcher`. Machine
  messages are registered with `Dispatcher.Handle`, link hooks with `Watch`
  (`Watcher.Disconnected` runs when the machine's current link ends). `fleettest` fakes
  both.
- **Leaf packages** for what every cluster used from the controller's helpers:
  `hubapi` (JSON in and out of handlers), `audit` (actions, sources, the actor in a
  context), `cause` (the cause model's context and phrasing), `hubchat`, `textutil`,
  `ids.Resolve` (a ref to an id, behind `ids.Resolver`).
- **Pure libraries** the controller calls directly, with no `Service`, no state and no
  `wire_<name>.go`: `placement` (the scorer), `routing` (machine selection, the provider
  index and decision, the routing policy's evaluator), `capacity` and `policy`. The hub
  gathers their inputs (directives, accounts, the placement gate) and calls them.
- **`fleetapi`**, the fleet contract: the request, result and view types the MCP and
  REST surfaces share (`DispatchRequest`, `WorkerStatusView`, `InspectResult`,
  `ManageWorkInput`, …), the backend interfaces (`FleetBackend`, `SurfaceBackend`, …),
  the fleet tool table and MCP server constructors, and `RemoteFleetClient`.
  `FleetService` stays in the controller and implements the backends; a core package
  that dispatches or reports fleet state uses these types, never the controller's.

Inside the controller, every cluster already has the shape it will have once it moves,
so an extraction edits only its own files:

- its `Hub` (or `Server`) state is a part struct declared in its own file and embedded
  in `Hub`; `NewHub` and `Shutdown` call the parts' `init`, `start` and `stop` in a fixed
  order;
- its machine messages and link hooks are registered with the dispatcher in its part's
  `init` (`dispatch_order_test.go` pins the order the parts' hooks run in);
- its routes are registered by its own `registerXRoutes`; an extraction replaces the body
  with a `hubapi.Module` (`internal/<name>/<name>http`) mounted through `mountModule`,
  as `agentupdatehttp`, `directivehttp`, `fleetupdatehttp`, `machineauthhttp`,
  `observedhttp`, `questionhttp`, `sessionmovehttp`, `subscriptionhttp` and the
  transfer broker's `brokerhttp` are. The module resolves its own path refs (an
  `ids.Resolver`), and reaches what the hub owns through an interface it declares
  (`sessionmovehttp.Tasks`, `agentupdatehttp.Pins`). Its test checks its `Routes`;
  `TestCorePackageRoutesAndAuth` pins the mounted paths and their authentication;
- its per-chat MCP tools are a provider its part registers with `addChatTools`.

`TestHubImportBoundaries` (`internal/controller/import_guard_test.go`) derives its
package sets from `go list`: nothing under `internal/` outside the controller's tree
imports it, and nothing the hub links in, other than the daemon's own tree, imports
`internal/worker`. A new core package is guarded without being added to a list.

## Deliberately not done

- **No network layer.** No gRPC, no service discovery, no second binary. In-process calls
  through interfaces are the seam; JSON on the existing link and spool is the wire.
- **The legacy core is not extracted.** Projects, repos, issues, chats, tasks, delivery,
  the fleet and the god `store.Store` stay in the controller and the base schema. They are
  adapted to the factory's interfaces in the root; factory code never imports them. No new
  method goes on `store.Store` for a factory domain.
- **One database, one connection.** Domains share the hub's SQLite file and its single
  connection; "own tables" means no joins and no foreign keys across domains, not a
  separate database.
- **Delivery order.** The bus delivers events one at a time per hub with no ordering
  guarantee after a retry; no domain needs more yet.

## Adding a domain (checklist)

1. `internal/D`: types; `Service` and `New(Deps)`; the `Store` interface; typed errors;
   the events it emits (`EventType() string`); the interfaces it needs from others,
   declared here, small; its subscribers (idempotent, keyed by `Meta.ID` or by the facts).
2. `internal/D/Dsql`: the store; `schema.sql` with no foreign keys or joins to other
   domains' tables; `sqlite.RegisterSchema` in an init func (with its Storage line);
   events appended with `eventsql.Outbox.AppendTx` in the transaction of the change; sids
   minted against its own table.
3. `internal/D/Dhttp`: the handler, its routes and their `hubapi.Access`; the domain's
   errors mapped to status codes.
4. Work on machines: a `fleet.Queue` (Schedule, Running) added in `New`; message
   handlers with `Handle`; `Watch` with the hello kind it reports; protocol messages in
   `internal/protocol/D.go`.
5. `internal/worker/D`: register handlers, spooled messages and active work with the
   `hublink.Registry`; declare a `Host`; attach it in `internal/worker/daemon_modules.go`.
6. `compose.go`: build the store and Service, satisfy its interfaces (adapters of the
   legacy core, other domains' Services), subscribe its handlers, add its retention step,
   add its REST handler, add what it pins to `Pins` (the deploy domain: live releases).
7. MCP, `inspect` and pulse text in the controller call the Service only.
8. `web/src/features/D`: models, an API service on `ApiClientService.request` (wired
   in `core/app-context.tsx`), a store, Solid components.
9. Tests: the Service against fakes; the store with its schema; a controller e2e with
   the fake machine; add the packages to `TestDomainsDoNotDependOnTheHub`.
10. Docs: a section in [factory.md](factory.md) or a focused doc linked from it.
