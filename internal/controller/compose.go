package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/alert/alerthttp"
	"github.com/BryanSant/syre/internal/alert/alertsql"
	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/blob/blobhttp"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/deploy/deployhttp"
	"github.com/BryanSant/syre/internal/deploy/deploysql"
	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/epic/epichttp"
	"github.com/BryanSant/syre/internal/epic/epicsql"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/githost/githostapi"
	"github.com/BryanSant/syre/internal/githost/githostsql"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/incident/incidenthttp"
	"github.com/BryanSant/syre/internal/incident/incidentsql"
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/maintenance/maintenancehttp"
	"github.com/BryanSant/syre/internal/maintenance/maintenancesql"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/pipeline/pipelinehttp"
	"github.com/BryanSant/syre/internal/pipeline/pipelinesql"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/provenance/provenancehttp"
	"github.com/BryanSant/syre/internal/provenance/provenancesql"
	"github.com/BryanSant/syre/internal/registry"
	"github.com/BryanSant/syre/internal/registry/registryapi"
	"github.com/BryanSant/syre/internal/registry/registrysql"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/review/reviewhttp"
	"github.com/BryanSant/syre/internal/review/reviewsql"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/runbook/runbookhttp"
	"github.com/BryanSant/syre/internal/runbook/runbooksql"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/snapshot/snapshothttp"
	"github.com/BryanSant/syre/internal/snapshot/snapshotsql"
	"github.com/BryanSant/syre/internal/store"
)

// The hub's composition root (docs/design/modules.md, "Composition root"). The factory
// domains are separate packages behind their own contracts; this is the one place that
// builds them and wires them together and to the hub:
//
//   - the event bus over its outbox in the hub's database, and every subscription;
//   - each domain's store (its own schema file, the hub's *sql.DB), its Service, its
//     REST handler (mounted behind the authentication each route names);
//   - the fleet.Dispatcher the domains run work on machines through (fleet_dispatch.go);
//   - adapters from the legacy core (projects, repos, browsers) to the small interfaces
//     the domains declare, and the domains' retention steps.
//
// A new domain (deploy, incident, ...) is added here and nowhere else in the controller: build
// its store and Service, subscribe its handlers, mount its handler, add its retention
// step, and register what it needs from other domains (Pins for blobs a release keeps).

// modules are the factory domains of a hub NewServer built (zero for a bare NewHub:
// every use checks).
type modules struct {
	bus       *events.Bus
	pipelines *pipeline.Service
	blobs     *blob.Service
	blobStore blob.Store
	deploys   *deploy.Service
	incidents *incident.Service
	githost   *githost.Service
	runbooks  *runbook.Service
	// maintenance runs the scheduled maintenance checks.
	maintenance *maintenance.Service
	// registry is the OCI registry (nil for a hub without a blob store).
	registry *registry.Service
	// snapshots keeps chat turns' snapshots in the shadow repos.
	snapshots *snapshot.Service
	// reviews keeps review rounds, seen files, inline comments and Change Guides.
	reviews *review.Service
	// provenance records who wrote each line a merge delivered (Agent Blame).
	provenance *provenance.Service
	// epics consolidates epics' children on integration branches in the shadow repos.
	epics *epic.Service
	// pins are the blobs something besides artifact rows still needs (the deploy
	// domain's live releases): retention keeps them and the artifacts that name them.
	pins *blob.Pins
	// retention are the domains' steps in a compaction pass, after the base schema's.
	retention []retentionStep
	// rest are the domains' REST handlers.
	rest []hubapi.Module
}

// retentionStep is a domain's step in a compaction pass: bounded batches until done.
type retentionStep struct {
	name  string
	batch func(ctx context.Context, now time.Time, days RetentionDays, limit int) (store.CompactBatchResult, error)
}

// errRetentionSkip: a step cannot run this pass (what it must keep is unknown).
var errRetentionSkip = errors.New("skipped this pass")

// compose builds the factory domains of s's hub from its configuration.
func (s *Server) compose(cfg config.ControllerConfig) error {
	// The blob store (pipeline artifacts, images, bundles) is the disk in [blobs] dir (else
	// next to the database), or the bucket [blobs] backend names; the registry's uploads in
	// progress stay on the disk either way.
	var disk blob.Store
	var maxBlob int64
	uploads := ""
	if dir := blobsDir(cfg); dir != "" {
		bs, err := openBlobStore(cfg.Blobs, dir, s.hub.secretBox, os.Getenv)
		if err != nil {
			return fmt.Errorf("open the blob store: %w", err)
		}
		disk, maxBlob, uploads = bs, cfg.Blobs.MaxBytes(), filepath.Join(dir, registryUploads)
		s.hub.goBackground(func(ctx context.Context) { s.hub.checkBlobStore(ctx, bs) })
	}
	return s.hub.compose(composeConfig{
		blobs: disk, maxBlob: maxBlob, registryUploads: uploads, incidents: incidentConfig(cfg.Incidents),
		maintenance: maintenance.Config{MaxOpenIssues: cfg.Maintenance.MaxOpenIssues}, hubDir: hubDataDir(cfg),
		gitDir: gitDir(cfg), git: githost.Config{MaxRequestBytes: cfg.Git.MaxRequestBytes(), Timeout: cfg.Git.Timeout(), PollInterval: cfg.Git.PollInterval()},
		credentials: machineGitCredentials{s}, snapshots: snapshot.Config{ReplayTokens: cfg.Snapshots.ReplayTokens},
	})
}

// composeConfig is what the hub's domains are built from besides its database.
type composeConfig struct {
	// blobs is the blob store (nil: the hub has none), taking blobs of at most maxBlob bytes.
	blobs   blob.Store
	maxBlob int64
	// registryUploads holds the registry's uploads in progress (with blobs).
	registryUploads string
	// incidents tunes the incident domain.
	incidents incident.Config
	// gitDir holds the hosted repos ("": the hub hosts none); git tunes the git host.
	gitDir string
	git    githost.Config
	// credentials mints the git credential of a machine the hub attaches to (nil: none).
	credentials githost.Credentials
	// maintenance tunes the maintenance domain; hubDir is the hub's data directory (what a
	// disk check of the hub measures; "" none).
	maintenance maintenance.Config
	hubDir      string
	// snapshots tunes the snapshot domain.
	snapshots snapshot.Config
	// externalInterval is how often the release gate asks again for held heads'
	// external CI (0: deploy.ExternalInterval).
	externalInterval time.Duration
}

// gitOpsWorkDir is where gitops deploys clone manifests repos while they commit: next to
// the database ("": the system's temporary directory, for an in-memory hub).
func gitOpsWorkDir(hubDir string) string {
	if hubDir == "" {
		return ""
	}
	return filepath.Join(hubDir, "gitops")
}

// hubDataDir is the directory of the hub's database ("" for an in-memory hub).
func hubDataDir(cfg config.ControllerConfig) string {
	if cfg.DBPath == "" {
		return ""
	}
	return filepath.Dir(cfg.DBPath)
}

// incidentConfig is the incident domain's configuration from hub.toml [incidents].
func incidentConfig(c config.IncidentsConfig) incident.Config {
	out := incident.Config{ResolveAfter: c.ResolveAfter, MaxOpenIssues: c.MaxOpenIssues}
	switch {
	case c.WatchWindowMinutes < 0:
		out.WatchWindow = -1 // never
	case c.WatchWindowMinutes > 0:
		out.WatchWindow = time.Duration(c.WatchWindowMinutes) * time.Minute
	}
	return out
}

// compose builds the factory domains over the hub's database: each builder adds its
// domains to a composition in dependency order, then their subscriptions, the
// modules the hub keeps, and their background work.
func (h *Hub) compose(cc composeConfig) error {
	c, err := h.newComposition(cc)
	if err != nil {
		return err
	}
	c.buildDelivery()
	if err := c.buildGitHost(); err != nil {
		return err
	}
	c.buildOperations()
	c.buildWorkHistory()
	if err := c.buildStorage(); err != nil {
		return err
	}
	c.subscribe()
	h.mods = c.modules()
	c.start()
	return nil
}

// composition is the factory domains compose builds, in the order it builds them,
// with what they share: the database and its outbox, the event bus, the blob pins
// and the late-bound adapters that name domains built after their users.
type composition struct {
	h      *Hub
	cc     composeConfig
	disk   blob.Store
	db     *sql.DB
	outbox *eventsql.Outbox
	bus    *events.Bus
	pins   *blob.Pins
	// images, pulls and manifests are filled once the registry, the external
	// registries and the git host they front are built.
	images    *registryImages
	pulls     *registryPulls
	manifests *manifestRepos

	pipes     *pipeline.Service
	deploys   *deploy.Service
	incs      *incident.Service
	git       *githost.Service
	books     *runbook.Service
	maint     *maintenance.Service
	snaps     *snapshot.Service
	revs      *review.Service
	prov      *provenance.Service
	epics     *epic.Service
	blobs     *blob.Service
	reg       *registry.Service
	externals *registry.Externals
	alerts    *alert.Service
}

// newComposition opens the event bus over the hub's database and the adapters the
// domains share.
func (h *Hub) newComposition(cc composeConfig) (*composition, error) {
	sq, ok := h.store.(interface{ DB() *sql.DB })
	if !ok {
		return nil, errors.New("the hub's factory domains need its SQLite database")
	}
	db := sq.DB()
	outbox := eventsql.New(db)
	return &composition{
		h: h, cc: cc, disk: cc.blobs, db: db, outbox: outbox,
		bus:       events.New(outbox, h.logger),
		pins:      &blob.Pins{},
		images:    &registryImages{},    // the registry is built below (it needs the blob domain)
		pulls:     &registryPulls{},     // the external registries too
		manifests: &manifestRepos{h: h}, // and the git host, gitops environments' manifests repos
	}, nil
}

// buildDelivery builds the pipeline, deploy and incident domains.
func (c *composition) buildDelivery() {
	c.pipes = pipeline.New(pipeline.Deps{
		Store: pipelinesql.New(c.db, c.outbox), Repos: coreRepos{c.h}, Fleet: c.h.dispatch, Updates: browserUpdates{c.h},
		Events: c.bus, Blobs: c.disk, Keep: c.pins, Registry: c.images, Logger: c.h.logger,
	})
	c.deploys = deploy.New(deploy.Deps{
		Store: deploysql.New(c.db, c.outbox), Projects: coreProjects{c.h}, Machines: coreMachines{c.h}, Artifacts: c.pipes, Checks: forgeChecks{c.h},
		Registries: c.pulls, Fleet: c.h.dispatch, Manifests: c.manifests, WorkDir: gitOpsWorkDir(c.cc.hubDir), Secrets: boxSealer{c.h, secrets.SecretSet}, Audit: hubAudit{c.h},
		Updates: browserUpdates{c.h}, Events: c.bus, Background: hubBackground{c.h}, Logger: c.h.logger,
	})
	c.pins.Add("releases", c.deploys)
	c.incs = incident.New(incident.Deps{
		Store: incidentsql.New(c.db, c.outbox), Deploys: c.deploys, Issues: coreIssues{c.h}, Fleet: c.h.dispatch, Updates: browserUpdates{c.h},
		Events: c.bus, Config: c.cc.incidents, Logger: c.h.logger,
	})
}

// buildGitHost builds the git host (hosted repos, mirrors, shadow repos).
func (c *composition) buildGitHost() error {
	gitDeps := githost.Deps{
		Store: githostsql.New(c.db, c.outbox), Repos: coreHostedRepos{c.h}, Events: c.bus, Fleet: c.h.dispatch, Machines: coreGitMachines{c.h},
		Remotes: coreRemotes{c.h}, Dir: c.cc.gitDir, Config: c.cc.git, Background: hubBackground{c.h}, Logger: c.h.logger,
	}
	if c.cc.credentials != nil {
		gitDeps.Credentials = c.cc.credentials
	}
	if c.disk != nil {
		gitDeps.Blobs = c.disk // the bundles mirrors fetch
	}
	git, err := githost.New(gitDeps)
	if err != nil {
		return fmt.Errorf("open the git host: %w", err)
	}
	c.pins.Add("mirrors", git)
	c.manifests.git = git
	c.git = git
	return nil
}

// buildOperations builds the runbook and maintenance domains.
func (c *composition) buildOperations() {
	c.books = runbook.New(runbook.Deps{
		Store: runbooksql.New(c.db, c.outbox), Projects: coreRunbookProjects{c.h}, Environments: deployEnvironments{c.deploys},
		Machines: coreRunbookMachines{c.h}, Fleet: c.h.dispatch, Updates: browserUpdates{c.h}, Events: c.bus, Logger: c.h.logger,
	})
	c.maint = maintenance.New(maintenance.Deps{
		Store: maintenancesql.New(c.db, c.outbox), Projects: coreMaintenanceProjects{c.h}, Machines: coreMaintenanceMachines{c.h},
		Issues: coreMaintenanceIssues{c.h}, Runbooks: runbookApplied{c.books}, Mirrors: hostedMirrors{c.h, c.git}, Fleet: c.h.dispatch,
		Updates: browserUpdates{c.h}, Events: c.bus, Config: c.cc.maintenance, HubDir: c.cc.hubDir, Logger: c.h.logger,
	})
}

// buildWorkHistory builds the snapshot, review, provenance and epic domains.
func (c *composition) buildWorkHistory() {
	snapDeps := snapshot.Deps{
		Store: snapshotsql.New(c.db, c.outbox), Chats: coreSnapshotChats{c.h}, Repos: coreSnapshotRepos{c.h}, Fleet: c.h.dispatch, Events: c.bus,
		Updates: browserUpdates{c.h}, Config: c.cc.snapshots, Background: hubBackground{c.h}, Logger: c.h.logger,
	}
	if c.cc.gitDir != "" {
		snapDeps.Shadows = c.git // the shadow repos live with the hosted repos
	}
	if c.disk != nil {
		snapDeps.Blobs = c.disk // the bundles turns travel in
	}
	c.snaps = snapshot.New(snapDeps)
	c.pins.Add("snapshots", c.snaps)
	revDeps := review.Deps{
		Store: reviewsql.New(c.db, c.outbox), Work: coreReviewWork{c.h}, Snapshots: c.snaps, Reviewers: coreReviewers{c.h}, Runs: coreReviewRuns{c.h},
		Delivery: coreReviewDelivery{c.h}, CI: reviewCI{c.h}, Events: c.bus, Updates: browserUpdates{c.h}, Logger: c.h.logger,
	}
	if c.cc.gitDir != "" {
		revDeps.Shadows = c.git // the change is read from the shadow repos
	}
	c.revs = review.New(revDeps)
	provDeps := provenance.Deps{
		Store: provenancesql.New(c.db), Snapshots: c.snaps, Issues: coreProvenanceIssues{c.h}, Chats: coreProvenanceChats{c.h}, Repos: coreProvenanceRepos{c.h},
		Reviews: reviewComments{c.revs}, Fleet: c.h.dispatch, Background: hubBackground{c.h}, Logger: c.h.logger,
	}
	if c.cc.gitDir != "" {
		provDeps.Shadows = c.git // the delivered patches are computed in the shadow repos
	}
	c.prov = provenance.New(provDeps)
	epicDeps := epic.Deps{Store: epicsql.New(c.db), Work: coreEpicWork{c.h}, Snapshots: c.snaps, Fleet: c.h.dispatch, Updates: browserUpdates{c.h},
		Background: hubBackground{c.h}, Logger: c.h.logger}
	if c.cc.gitDir != "" {
		epicDeps.Shadows = c.git // the integration branches live in the shadow repos
	}
	if c.disk != nil {
		epicDeps.Blobs = c.disk // the fan-out bundles
	}
	c.epics = epic.New(epicDeps)
}

// buildStorage builds the blob domain, the registry (with a blob store), the
// external registries and alerts.
func (c *composition) buildStorage() error {
	var err error
	c.blobs = blob.New(blob.Deps{
		Store: c.disk, MaxSize: c.cc.maxBlob, Fleet: c.h.dispatch, Scope: uploadScopes{c.pipes, c.snaps, c.h.sessionMoves.SessionFiles()},
		Downloads: downloadScopes{c.deploys, c.git, c.snaps, c.h.sessionMoves.SessionFiles(), c.epics}, Referrers: []blob.Referrer{c.pipes, c.pins, c.h.sessionMoves.SessionFiles(), c.epics, &c.h.workArtifacts}, Background: hubBackground{c.h}, Logger: c.h.logger,
	})
	if c.disk != nil {
		if c.reg, err = registry.New(registry.Deps{
			Store: registrysql.New(c.db), Projects: coreRegistryProjects{c.h}, Blobs: c.disk, Keeper: c.blobs, MaxBlob: c.cc.maxBlob,
			UploadDir: c.cc.registryUploads, Logger: c.h.logger,
		}); err != nil {
			return fmt.Errorf("open the registry: %w", err)
		}
		c.pins.Add("registry", c.reg)
		events.On(c.bus, "registry.forget-deleted-project", c.reg.OnProjectDeleted)
		c.images.reg = c.reg
	}
	extDeps := registry.ExternalDeps{Store: registrysql.New(c.db), Sealer: boxSealer{c.h, secrets.RegistryCredential}, Tokens: trackerCreds{c.h}, Projects: coreRegistryProjects{c.h},
		Keeper: c.blobs, Updates: browserUpdates{c.h}, Logger: c.h.logger}
	if c.disk != nil {
		extDeps.Blobs = c.disk // the images pushed to external registries
	}
	c.externals = registry.NewExternals(extDeps)
	c.pulls.ext = c.externals
	c.alerts = alert.New(alert.Deps{Store: alertsql.New(c.db), Incidents: c.incs, Projects: alertProjects{c.h, c.deploys}, Sealer: boxSealer{c.h, secrets.AlertSource},
		Updates: browserUpdates{c.h}, Logger: c.h.logger})
	return nil
}

// subscribe subscribes the domains' and the hub's handlers to the bus.
func (c *composition) subscribe() {
	// Names are stable: the outbox records which handled each event.
	events.On(c.bus, "pipeline.run-merged-commit", c.pipes.OnMergeLanded)
	events.On(c.bus, "pipeline.run-pushed-commit", c.pipes.OnRefsUpdated)
	events.On(c.bus, "githost.keep-deleted-repo", c.git.OnRepoDeleted)
	events.On(c.bus, "githost.mirror-pushed-refs", c.git.OnRefsUpdated)
	events.On(c.bus, "githost.note-delivered-head", c.git.OnMergeLanded)
	events.On(c.bus, "pipeline.forget-deleted-repo", c.pipes.OnRepoDeleted)
	events.On(c.bus, "pipeline.forget-deleted-project", c.pipes.OnProjectDeleted)
	events.On(c.bus, "pulse.pipeline-failed", c.h.onPipelineRunFinished)
	events.On(c.bus, "deploy.release-passed-runs", c.deploys.OnRunFinished)
	events.On(c.bus, "deploy.deploy-new-release", c.deploys.OnReleaseCreated)
	events.On(c.bus, "deploy.promote-succeeded", c.deploys.OnDeployFinished)
	events.On(c.bus, "deploy.forget-deleted-repo", c.deploys.OnRepoDeleted)
	events.On(c.bus, "deploy.forget-deleted-project", c.deploys.OnProjectDeleted)
	events.On(c.bus, "pulse.deploy-awaiting-approval", c.h.onDeployRequested)
	events.On(c.bus, "pulse.deploy-rolled-back", c.h.onDeployFinished)
	events.On(c.bus, "incident.respond-opened", c.incs.OnIncidentOpened)
	events.On(c.bus, "incident.note-resolved", c.incs.OnIncidentResolved)
	events.On(c.bus, "incident.record-fix", c.incs.OnMergeLanded)
	events.On(c.bus, "incident.forget-deleted-project", c.incs.OnProjectDeleted)
	events.On(c.bus, "incident.resolve-removed-services", c.incs.OnDeployFinished)
	events.On(c.bus, "autopilot.resume-for-incident", c.h.resumeAutopilotForIncident)
	events.On(c.bus, "pulse.incident-opened", c.h.onIncidentResponded)
	events.On(c.bus, "pulse.incident-resolved", c.h.onIncidentResolved)
	events.On(c.bus, "runbook.record-revision", c.books.OnRunFinished)
	events.On(c.bus, "runbook.forget-deleted-repo", c.books.OnRepoDeleted)
	events.On(c.bus, "runbook.forget-deleted-project", c.books.OnProjectDeleted)
	events.On(c.bus, "maintenance.respond-tripped", c.maint.OnTripped)
	events.On(c.bus, "maintenance.note-recovered", c.maint.OnRecovered)
	events.On(c.bus, "maintenance.forget-deleted-project", c.maint.OnProjectDeleted)
	events.On(c.bus, "pulse.maintenance-tripped", c.h.onMaintenanceResponded)
	events.On(c.bus, "registry.push-external-images", c.externals.OnRunFinished)
	events.On(c.bus, "registry.forget-deleted-project-pushes", c.externals.OnProjectDeleted)
	events.On(c.bus, "alert.forget-deleted-project", c.alerts.OnProjectDeleted)
	events.On(c.bus, "snapshot.clock-delivered-issue", c.snaps.OnMergeLanded)
	events.On(c.bus, "snapshot.reap-deleted-chat", c.snaps.OnChatDeleted)
	events.On(c.bus, "snapshot.reap-deleted-project", c.snaps.OnProjectDeleted)
	events.On(c.bus, "snapshot.forget-deleted-repo", c.snaps.OnRepoDeleted)
	events.On(c.bus, "review.outdate-comments", c.revs.OnTurnSnapshotted)
	events.On(c.bus, "review.forget-deleted-project", c.revs.OnProjectDeleted)
	events.On(c.bus, "review.forget-deleted-repo", c.revs.OnRepoDeleted)
	events.On(c.bus, "provenance.record-merge", c.prov.OnMergeLanded)
	events.On(c.bus, "provenance.forget-deleted-repo", c.prov.OnRepoDeleted)
	events.On(c.bus, "provenance.forget-deleted-project", c.prov.OnProjectDeleted)
	events.On(c.bus, "epic.merge-reviewed-child", c.epics.OnIssueReviewReady)
	events.On(c.bus, "epic.merge-snapshotted-child", c.epics.OnTurnSnapshotted)
	events.On(c.bus, "epic.follow-delivered-default", c.epics.OnMergeLanded)
	events.On(c.bus, "epic.follow-pushed-default", c.epics.OnRefsUpdated)
	events.On(c.bus, "epic.forget-deleted-project", c.epics.OnProjectDeleted)
	events.On(c.bus, "epic.forget-deleted-repo", c.epics.OnRepoDeleted)
}

// modules are the built domains the hub keeps, with their retention steps and REST
// handlers.
func (c *composition) modules() modules {
	m := modules{
		bus: c.bus, pipelines: c.pipes, blobs: c.blobs, blobStore: c.disk, deploys: c.deploys, incidents: c.incs, githost: c.git, runbooks: c.books, maintenance: c.maint, registry: c.reg,
		snapshots: c.snaps, reviews: c.revs, provenance: c.prov, epics: c.epics, pins: c.pins,
		retention: []retentionStep{{name: "pipeline", batch: func(ctx context.Context, now time.Time, days RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := c.pipes.Compact(ctx, now, pipeline.Retention{KeepPassed: days.ArtifactRuns, EndedFor: time.Duration(days.PipelineDays) * 24 * time.Hour}, limit)
			if errors.Is(err, pipeline.ErrKeepUnavailable) {
				return store.CompactBatchResult{}, fmt.Errorf("%w: %w", errRetentionSkip, err)
			}
			return store.CompactBatchResult{Rows: res.Rows, Items: res.Items, Done: res.Done}, err
		}}, {name: "deploys", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := c.deploys.Compact(ctx, deploy.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: res.Items, Done: res.Done}, err
		}}, {name: "incidents", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			n, done, err := c.incs.Compact(ctx, incident.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: int64(n), Items: n, Done: done}, err
		}}, {name: "maintenance", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			n, done, err := c.maint.Compact(ctx, maintenance.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: int64(n), Items: n, Done: done}, err
		}}, {name: "snapshots", batch: func(ctx context.Context, now time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := c.snaps.Compact(ctx, now, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}}, {name: "provenance", batch: func(ctx context.Context, now time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := c.prov.Compact(ctx, now, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}}},
		rest: []hubapi.Module{pipelinehttp.New(c.pipes), blobhttp.New(c.blobs), deployhttp.New(c.deploys), incidenthttp.New(c.incs), githostapi.New(c.git), runbookhttp.New(c.books),
			maintenancehttp.New(c.maint), snapshothttp.New(c.snaps), registryapi.NewExternals(c.externals), alerthttp.New(c.alerts), reviewhttp.New(c.revs),
			provenancehttp.New(c.prov), epichttp.New(c.epics)},
	}
	if c.reg != nil {
		// Before the blob collector (the pass's last step): what the registry forgets
		// here, the collector sweeps in the same pass.
		m.retention = append(m.retention, retentionStep{name: "registry", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := c.reg.Compact(ctx, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}})
		m.rest = append(m.rest, registryapi.New(c.reg))
	}
	return m
}

// start runs the domains' background work on the hub's lifetime.
func (c *composition) start() {
	h := c.h
	h.goBackground(c.bus.Run)
	h.goBackground(c.incs.Run)
	h.goBackground(c.maint.Run)
	h.goBackground(c.alerts.Run)
	if c.disk != nil {
		h.goBackground(c.externals.RunPushes)
	}
	h.goBackground(func(ctx context.Context) { c.deploys.WatchExternal(ctx, c.cc.externalInterval) })
	h.goBackground(c.deploys.RunGitOps)
	h.goBackground(c.git.RunPolls)
	h.goBackground(func(ctx context.Context) {
		// Reviewers that answered (or died) while the hub was down are processed now.
		if err := c.revs.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the pending review rounds failed", "err", err)
		}
	})
	h.goBackground(func(ctx context.Context) {
		// Merges that landed while their provenance was being computed are computed now.
		if err := c.prov.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the pending merges' provenance failed", "err", err)
		}
	})
	h.goBackground(func(ctx context.Context) {
		// Children that reached review while the hub was down are merged now, and gates
		// that were running start again.
		c.epics.Reconcile(ctx)
	})
	h.goBackground(func(ctx context.Context) {
		// A push recorded on disk but not in the database (the hub stopped between the
		// two) is published now.
		if err := c.git.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the hosted repos' refs failed", "err", err)
		}
	})
}

// mountModules mounts the domains' REST routes, each behind the authentication it names.
func (s *Server) mountModules() {
	for _, m := range s.hub.mods.rest {
		s.mountModule(m)
	}
}

// mountModule mounts one REST module's routes, each behind the authentication it names
// (a split-out core package's registerXRoutes mounts its own this way; its tests check
// its Routes, TestCorePackageRoutesAndAuth the mounted paths and authentication).
func (s *Server) mountModule(m hubapi.Module) {
	// A person's routes see who they are (the identity requireBrowserAuth attached).
	withPerson := func(w http.ResponseWriter, r *http.Request) {
		if id := identityFrom(r.Context()); id.User != "" {
			r = r.WithContext(hubapi.WithPersonName(r.Context(), id.User))
		}
		m.ServeHTTP(w, r)
	}
	for _, r := range m.Routes() {
		var next http.Handler
		switch r.Access {
		case hubapi.Machine:
			next = s.requireMachine(m.ServeHTTP)
		case hubapi.MachineOrPerson:
			next = s.requireMachineOrBrowser(withPerson)
		case hubapi.Person:
			next = s.requireBrowserAuth(withPerson)
		case hubapi.Public:
			next = m
		}
		s.mux.Handle(r.Pattern, next)
	}
}

// requireMachine admits a request carrying an active machine credential (any request
// with --no-auth).
func (s *Server) requireMachine(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := s.machineAuth.Authenticate(r); !ok || b.Removed != nil {
			hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "a machine credential is required"})
			return
		}
		next(w, r)
	})
}

// requireMachineOrBrowser admits a machine credential or what requireBrowserAuth admits.
func (s *Server) requireMachineOrBrowser(next http.HandlerFunc) http.Handler {
	browser := s.requireBrowserAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, isMachine := auth.ParseMachineCredential(auth.BearerToken(r)); isMachine {
			s.requireMachine(next).ServeHTTP(w, r)
			return
		}
		browser.ServeHTTP(w, r)
	})
}

// gitDir is where the hub keeps the repos it hosts: [git] dir, else next to the database
// ("" for a hub without either).
func gitDir(cfg config.ControllerConfig) string {
	if d := strings.TrimSpace(cfg.Git.Dir); d != "" {
		return d
	}
	if cfg.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "git")
}

// registryUploads is the registry's upload directory in the blob directory (the blob
// store reads only its sha256/ directory).
const registryUploads = "uploads"

// blobsDir is where the hub keeps blobs: [blobs] dir, else next to the database ("" for
// a hub without either, such as an in-memory test hub).
func blobsDir(cfg config.ControllerConfig) string {
	if d := strings.TrimSpace(cfg.Blobs.Dir); d != "" {
		return d
	}
	if cfg.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "blobs")
}

// --- adapters from the legacy core ------------------------------------------------

// domainErr keeps err's message and makes it match kind (a domain's error) too.
type domainErr struct{ err, kind error }

func (e domainErr) Error() string   { return e.err.Error() }
func (e domainErr) Unwrap() []error { return []error{e.err, e.kind} }

// notFoundAs makes a not-found err (store.ErrNotFound, or one of also) match the
// domain's not-found kind too. Any other error passes through unchanged, so a
// failing read is never reported as a missing record.
func notFoundAs(kind, err error, also ...error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrNotFound) || slices.ContainsFunc(also, func(a error) bool { return errors.Is(err, a) }) {
		return domainErr{err: err, kind: kind}
	}
	return err
}

// coreRepos is pipeline.Repos over the hub's projects and repos.
type coreRepos struct{ h *Hub }

func pipelineRepo(r store.Repo) pipeline.Repo {
	return pipeline.Repo{ID: r.ID, Name: r.Name, RemoteURL: r.RemoteURL, Hosted: r.Hosted(), DefaultBranch: r.DefaultBranch,
		Pipeline: r.Pipeline, ProjectIDs: r.ProjectIDs}
}

func pipelineProject(p store.Project) pipeline.Project {
	return pipeline.Project{ID: p.ID, Name: p.Name, Container: projectContainer(p)}
}

func (c coreRepos) Repo(ctx context.Context, id string) (pipeline.Repo, error) {
	r, err := c.h.store.GetRepo(ctx, id)
	if err != nil {
		return pipeline.Repo{}, notFoundAs(pipeline.ErrNotFound, err)
	}
	return pipelineRepo(r), nil
}

func (c coreRepos) Project(ctx context.Context, id string) (pipeline.Project, error) {
	p, err := c.h.store.GetProject(ctx, id)
	if err != nil {
		return pipeline.Project{}, notFoundAs(pipeline.ErrNotFound, err)
	}
	return pipelineProject(p), nil
}

func (c coreRepos) FindProject(ctx context.Context, ref string) (pipeline.Project, error) {
	p, err := c.h.resolveProject(ctx, ref)
	if err != nil {
		return pipeline.Project{}, notFoundAs(pipeline.ErrNotFound, err)
	}
	return pipelineProject(p), nil
}

func (c coreRepos) FindRepo(ctx context.Context, projectID, ref string) (pipeline.Repo, error) {
	r, err := resolveRepoIn(ctx, c.h.store, projectID, ref)
	if err != nil {
		return pipeline.Repo{}, notFoundAs(pipeline.ErrNotFound, err)
	}
	return pipelineRepo(r), nil
}

// registryImages is pipeline.Registry over the hub's registry (nil for a hub without a
// blob store: a run that built images then ends in error).
type registryImages struct{ reg *registry.Service }

func (r *registryImages) PushImage(ctx context.Context, projectID, name, tag string, root pipeline.ImageRoot) (pipeline.PushedImage, error) {
	if r.reg == nil {
		return pipeline.PushedImage{}, pipeline.ErrNoRegistry
	}
	got, err := r.reg.PushImage(ctx, projectID, name, tag, oci.Descriptor{Digest: blob.Digest(root.Digest), MediaType: root.MediaType, Size: root.Size})
	if err != nil {
		return pipeline.PushedImage{}, err
	}
	out := pipeline.PushedImage{Reference: got.Reference, Size: got.Size, Blobs: make([]string, len(got.Blobs))}
	for i, d := range got.Blobs {
		out.Blobs[i] = string(d)
	}
	return out, nil
}

func (r *registryImages) UntagImage(ctx context.Context, projectID, name, tag, digest string) error {
	if r.reg == nil {
		return nil
	}
	return r.reg.UntagImage(ctx, projectID, name, tag, blob.Digest(digest))
}

// registryPulls is deploy.Registries over the external registries (set once they are
// built, after the blob domain).
type registryPulls struct{ ext *registry.Externals }

func (r *registryPulls) PullCredential(ctx context.Context, reference string) (oci.Credential, time.Time, bool, error) {
	if r.ext == nil {
		return oci.Credential{}, time.Time{}, false, errors.New("the hub's external registries are not ready")
	}
	return r.ext.PullCredential(ctx, reference)
}

// boxSealer is a domain's Sealer (registry, alert, deploy) over the hub's secret key,
// read when used (the key is set after the domains are built), with each value bound
// to its record by bind: a registry host, an alert source, a secret set.
type boxSealer struct {
	h    *Hub
	bind func(id string) secrets.Binding
}

func (s boxSealer) Seal(id, plaintext string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Seal(s.bind(id), plaintext)
}

func (s boxSealer) Open(id, sealed string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Open(s.bind(id), sealed)
}

// alertProjects is alert.Projects over the hub's projects and the deploy domain's
// environments.
type alertProjects struct {
	h       *Hub
	deploys *deploy.Service
}

func (a alertProjects) FindProject(ctx context.Context, ref string) (string, string, error) {
	p, err := a.h.resolveProject(ctx, strings.TrimSpace(ref))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", "", domainErr{err: err, kind: alert.ErrNotFound}
		}
		return "", "", err
	}
	return p.ID, p.Name, nil
}

func (a alertProjects) Environment(ctx context.Context, projectID, ref string) (string, string, error) {
	e, err := a.deploys.Environment(ctx, projectID, strings.TrimSpace(ref))
	if err != nil {
		if errors.Is(err, deploy.ErrNotFound) {
			return "", "", domainErr{err: err, kind: alert.ErrNotFound}
		}
		return "", "", err
	}
	if e.ProjectID != projectID {
		return "", "", fmt.Errorf("%w: environment %s is another project's", alert.ErrNotFound, ref)
	}
	return e.ID, e.Name, nil
}

// coreRegistryProjects is registry.Projects over the hub's projects.
type coreRegistryProjects struct{ h *Hub }

func (c coreRegistryProjects) Projects(ctx context.Context) ([]registry.Project, error) {
	ps, err := c.h.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]registry.Project, 0, len(ps))
	for _, p := range ps {
		out = append(out, registry.Project{ID: p.ID, SID: p.SID, Name: p.Name})
	}
	return out, nil
}

// downloadScopes admits a machine's blob download when any domain does: a deploy's
// artifact, a mirror's bundle.
type downloadScopes []blob.DownloadScope

func (d downloadScopes) AcceptsDownload(ctx context.Context, machine, scope string, dg blob.Digest) bool {
	for _, s := range d {
		if s.AcceptsDownload(ctx, machine, scope, dg) {
			return true
		}
	}
	return false
}

// coreProjects is deploy.Projects over the hub's projects and repos.
type coreProjects struct{ h *Hub }

func (c coreProjects) Project(ctx context.Context, id string) (deploy.Project, error) {
	p, err := c.h.store.GetProject(ctx, id)
	if err != nil {
		return deploy.Project{}, notFoundAs(deploy.ErrNotFound, err)
	}
	return deploy.Project{ID: p.ID, Name: p.Name}, nil
}

func (c coreProjects) FindProject(ctx context.Context, ref string) (deploy.Project, error) {
	p, err := c.h.resolveProject(ctx, ref)
	if err != nil {
		return deploy.Project{}, notFoundAs(deploy.ErrNotFound, err)
	}
	return deploy.Project{ID: p.ID, Name: p.Name}, nil
}

func (c coreProjects) Repos(ctx context.Context, projectID string) ([]deploy.Repo, error) {
	repos, err := c.h.store.ListRepos(ctx, projectID)
	if err != nil {
		return nil, notFoundAs(deploy.ErrNotFound, err)
	}
	out := make([]deploy.Repo, 0, len(repos))
	for _, r := range repos {
		out = append(out, deploy.Repo{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// coreMachines is deploy.Machines over the hub's fleet: a machine's role and whether its
// policy allows deploy work (policy.AllowedWork, as the placement gate reads it).
type coreMachines struct{ h *Hub }

func (c coreMachines) Machine(ctx context.Context, ref string) (deploy.Machine, error) {
	w, err := c.h.store.GetWorker(ctx, c.h.resolveMachine(ctx, strings.TrimSpace(ref)))
	if err != nil {
		return deploy.Machine{}, domainErr{err: fmt.Errorf("no machine %s", ref), kind: deploy.ErrNotFound}
	}
	p := workerPolicy(w)
	m := deploy.Machine{ID: w.ID, Name: w.Name, Role: protocol.MachineRoleDedicated}
	if p != nil && p.Role != "" {
		m.Role = p.Role
	}
	for _, work := range policy.AllowedWork(p) {
		if work == protocol.WorkDeploy {
			m.AllowsDeploy = true
		}
	}
	return m, nil
}

// coreIssues is incident.IssueFiler over the hub's issues (the legacy core's tracker):
// the bug issues incidents file, their notes, their holds.
type coreIssues struct{ h *Hub }

// incidentCaller is who incidents act as on issues.
var incidentCaller = IssueCaller{Actor: "agent/syre", IsOperator: true}

func incidentIssue(tk store.Issue) incident.Issue {
	st := incident.IssueActive
	switch tk.Status {
	case store.IssueStatusDone:
		st = incident.IssueDone
	case store.IssueStatusCanceled:
		st = incident.IssueCanceled
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview, store.IssueStatusFailed:
	}
	return incident.Issue{ID: tk.ID, Ref: store.IssueDisplayID(tk), Status: st}
}

// File files a bug issue, ready for Autopilot, with the service's repo bound. An issue
// holding bug.Marker was filed by an earlier try of the same response: it is returned.
func (c coreIssues) File(ctx context.Context, bug incident.Bug) (incident.Issue, error) {
	acc := make([]store.AcceptanceItem, 0, len(bug.Acceptance))
	for _, a := range bug.Acceptance {
		acc = append(acc, store.AcceptanceItem{Text: a})
	}
	tk, err := c.h.fileSystemIssue(ctx, store.Issue{ProjectID: bug.ProjectID, Kind: store.IssueKindBug, Title: bug.Title, Body: bug.Body,
		Acceptance: acc, Labels: []string{incident.Label}, Priority: "P1", Status: store.IssueStatusReady}, bug.Marker, bug.RepoID)
	if err != nil {
		return incident.Issue{}, notFoundAs(incident.ErrNotFound, err)
	}
	return incidentIssue(tk), nil
}

// fileSystemIssue files tmpl as Syre (its first label is what it is), with repoID bound
// when set, unless an issue of the project of the same kind and label already holds
// marker: an earlier try of the same response filed it, and it is returned.
func (h *Hub) fileSystemIssue(ctx context.Context, tmpl store.Issue, marker, repoID string) (store.Issue, error) {
	ctx = context.WithoutCancel(ctx)
	if len(tmpl.Labels) == 0 || strings.TrimSpace(marker) == "" {
		return store.Issue{}, errors.New("a system issue needs a label and a marker")
	}
	label := tmpl.Labels[0]
	// Without the list, a duplicate cannot be ruled out: fail rather than file one
	// on every retry.
	existing, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: tmpl.ProjectID, Kind: tmpl.Kind, Limit: 1000})
	if err != nil {
		return store.Issue{}, fmt.Errorf("check for an issue filed earlier: %w", err)
	}
	for _, tk := range existing {
		if slices.Contains(tk.Labels, label) && strings.Contains(tk.Body, marker) {
			return tk, nil
		}
	}
	tk, err := h.store.CreateIssue(ctx, tmpl)
	if err != nil {
		return store.Issue{}, err
	}
	if repoID != "" {
		if err := h.store.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoID}); err != nil {
			h.logger.Warn("bind a filed issue to its repo failed", "issue", tk.SID, "repo_id", repoID, "err", err)
		}
	}
	h.appendIssueEvent(ctx, tk.ID, incidentCaller, store.IssueEventCreated, map[string]any{
		"title": tk.Title, "kind": tk.Kind, "status": tk.Status, "priority": tk.Priority, "labels": tk.Labels,
	})
	h.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	h.kickScheduler()
	return tk, nil
}

// commentAsSyre adds Syre's note to an issue.
func (h *Hub) commentAsSyre(ctx context.Context, issueID, body string) error {
	ctx = context.WithoutCancel(ctx)
	created, err := h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: issueID, Kind: store.CommentKindNote, Author: "syre",
		Body: body, CreatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	h.appendIssueEvent(ctx, issueID, incidentCaller, store.IssueEventCommented, map[string]any{"comment_id": created.ID, "kind": created.Kind})
	h.questions.IssueCommented(ctx, issueID)
	return nil
}

// openLabelledIssues counts a project's issues of kind labelled label that are not done
// or canceled.
func (h *Hub) openLabelledIssues(ctx context.Context, projectID string, kind store.IssueKind, label string) (int, error) {
	issues, err := h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Kind: kind, Limit: 5000})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, tk := range issues {
		if slices.Contains(tk.Labels, label) && tk.Status != store.IssueStatusDone && tk.Status != store.IssueStatusCanceled {
			n++
		}
	}
	return n, nil
}

func (c coreIssues) Issue(ctx context.Context, id string) (incident.Issue, error) {
	tk, err := c.h.store.GetIssue(ctx, id)
	if err != nil {
		return incident.Issue{}, notFoundAs(incident.ErrNotFound, err)
	}
	return incidentIssue(tk), nil
}

func (c coreIssues) Comment(ctx context.Context, issueID, body string) error {
	return notFoundAs(incident.ErrNotFound, c.h.commentAsSyre(ctx, issueID, body))
}

// Reopen puts a finished issue back in the queue with a note.
func (c coreIssues) Reopen(ctx context.Context, issueID, note string) error {
	if err := c.requeue(ctx, issueID); err != nil {
		return err
	}
	return c.Comment(ctx, issueID, note)
}

// requeue moves a finished issue to ready (an unfinished one stays as it is).
func (c coreIssues) requeue(ctx context.Context, issueID string) error {
	h := c.h
	ctx = context.WithoutCancel(ctx)
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return notFoundAs(incident.ErrNotFound, err)
	}
	switch tk.Status {
	case store.IssueStatusDone, store.IssueStatusCanceled, store.IssueStatusFailed:
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision, store.IssueStatusReview:
		fallthrough
	default:
		return nil
	}
	prev := tk.Status
	tk.Status = store.IssueStatusReady
	updated, err := h.store.UpdateIssue(ctx, tk)
	if err != nil {
		return notFoundAs(incident.ErrNotFound, err)
	}
	h.appendIssueEvent(ctx, tk.ID, incidentCaller, store.IssueEventTransitioned, map[string]any{"from": prev, "to": updated.Status})
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	h.kickScheduler()
	return nil
}

// Hold places a hold on the issue (Decisions shows it; a person releases it), then puts
// the issue back in the queue when it was finished: releasing the hold sends it to
// Autopilot. An active hold on the issue is kept, not doubled.
func (c coreIssues) Hold(ctx context.Context, issueID, summary string) error {
	h := c.h
	ctx = context.WithoutCancel(ctx)
	if _, ok := h.findEqualHold(ctx, holdSpec{scope: store.HoldScopeIssue, issueID: issueID}); !ok {
		cause := store.Cause{Actor: store.ActorSystem, Source: "incident", Confidence: store.ConfidenceCertain}
		hd, err := h.store.CreateHold(ctx, store.Hold{ScopeKind: store.HoldScopeIssue, IssueID: issueID, Summary: summary, Cause: cause})
		if err != nil {
			return notFoundAs(incident.ErrNotFound, err)
		}
		h.broadcastFleetUpdate(protocol.FleetKindHold, hd)
		ec := cause
		ec.HoldID = hd.ID
		h.recordFleetEvent(ctx, store.FleetEvent{
			Kind: store.EventKindHold, Action: "created", Cause: ec,
			Summary:  fmt.Sprintf("Hold %s placed on %s: %s", hd.SID, h.holdScopeLabel(ctx, hd), hd.Summary),
			MetaJSON: audit.Meta(map[string]any{"hold_sid": hd.SID, "scope": hd.ScopeKind}),
		})
	}
	return c.requeue(ctx, issueID)
}

// OpenIncidentIssues counts a project's incident issues that are not done or canceled.
func (c coreIssues) OpenIncidentIssues(ctx context.Context, projectID string) (int, error) {
	return c.h.openLabelledIssues(ctx, projectID, store.IssueKindBug, incident.Label)
}
