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

// compose builds the factory domains over the hub's database.
func (h *Hub) compose(cc composeConfig) error {
	disk, maxBlob, incidents := cc.blobs, cc.maxBlob, cc.incidents
	sq, ok := h.store.(interface{ DB() *sql.DB })
	if !ok {
		return errors.New("the hub's factory domains need its SQLite database")
	}
	db := sq.DB()
	outbox := eventsql.New(db)
	bus := events.New(outbox, h.logger)
	pins := &blob.Pins{}
	images := &registryImages{}       // the registry is built below (it needs the blob domain)
	pulls := &registryPulls{}         // the external registries too
	manifests := &manifestRepos{h: h} // and the git host, gitops environments' manifests repos

	pipes := pipeline.New(pipeline.Deps{
		Store: pipelinesql.New(db, outbox), Repos: coreRepos{h}, Fleet: h.dispatch, Updates: browserUpdates{h},
		Events: bus, Blobs: disk, Keep: pins, Registry: images, Logger: h.logger,
	})
	deploys := deploy.New(deploy.Deps{
		Store: deploysql.New(db, outbox), Projects: coreProjects{h}, Machines: coreMachines{h}, Artifacts: pipes, Checks: forgeChecks{h},
		Registries: pulls, Fleet: h.dispatch, Manifests: manifests, WorkDir: gitOpsWorkDir(cc.hubDir), Secrets: hubSealer{h}, Audit: hubAudit{h},
		Updates: browserUpdates{h}, Events: bus, Logger: h.logger,
	})
	pins.Add("releases", deploys)
	incs := incident.New(incident.Deps{
		Store: incidentsql.New(db, outbox), Deploys: deploys, Issues: coreIssues{h}, Fleet: h.dispatch, Updates: browserUpdates{h},
		Events: bus, Config: incidents, Logger: h.logger,
	})
	gitDeps := githost.Deps{
		Store: githostsql.New(db, outbox), Repos: coreHostedRepos{h}, Events: bus, Fleet: h.dispatch, Machines: coreGitMachines{h},
		Remotes: coreRemotes{h}, Dir: cc.gitDir, Config: cc.git, Logger: h.logger,
	}
	if cc.credentials != nil {
		gitDeps.Credentials = cc.credentials
	}
	if disk != nil {
		gitDeps.Blobs = disk // the bundles mirrors fetch
	}
	git, err := githost.New(gitDeps)
	if err != nil {
		return fmt.Errorf("open the git host: %w", err)
	}
	pins.Add("mirrors", git)
	manifests.git = git
	books := runbook.New(runbook.Deps{
		Store: runbooksql.New(db, outbox), Projects: coreRunbookProjects{h}, Environments: deployEnvironments{deploys},
		Machines: coreRunbookMachines{h}, Fleet: h.dispatch, Updates: browserUpdates{h}, Events: bus, Logger: h.logger,
	})
	maint := maintenance.New(maintenance.Deps{
		Store: maintenancesql.New(db, outbox), Projects: coreMaintenanceProjects{h}, Machines: coreMaintenanceMachines{h},
		Issues: coreMaintenanceIssues{h}, Runbooks: runbookApplied{books}, Mirrors: hostedMirrors{h, git}, Fleet: h.dispatch,
		Updates: browserUpdates{h}, Events: bus, Config: cc.maintenance, HubDir: cc.hubDir, Logger: h.logger,
	})
	snapDeps := snapshot.Deps{
		Store: snapshotsql.New(db, outbox), Chats: coreSnapshotChats{h}, Repos: coreSnapshotRepos{h}, Fleet: h.dispatch, Events: bus,
		Updates: browserUpdates{h}, Config: cc.snapshots, Lifetime: h.ctx, Logger: h.logger,
	}
	if cc.gitDir != "" {
		snapDeps.Shadows = git // the shadow repos live with the hosted repos
	}
	if disk != nil {
		snapDeps.Blobs = disk // the bundles turns travel in
	}
	snaps := snapshot.New(snapDeps)
	pins.Add("snapshots", snaps)
	revDeps := review.Deps{
		Store: reviewsql.New(db, outbox), Work: coreReviewWork{h}, Snapshots: snaps, Reviewers: coreReviewers{h}, Runs: coreReviewRuns{h},
		Delivery: coreReviewDelivery{h}, CI: reviewCI{h}, Events: bus, Updates: browserUpdates{h}, Logger: h.logger,
	}
	if cc.gitDir != "" {
		revDeps.Shadows = git // the change is read from the shadow repos
	}
	revs := review.New(revDeps)
	provDeps := provenance.Deps{
		Store: provenancesql.New(db), Snapshots: snaps, Issues: coreProvenanceIssues{h}, Chats: coreProvenanceChats{h}, Repos: coreProvenanceRepos{h},
		Reviews: reviewComments{revs}, Fleet: h.dispatch, Lifetime: h.ctx, Logger: h.logger,
	}
	if cc.gitDir != "" {
		provDeps.Shadows = git // the delivered patches are computed in the shadow repos
	}
	prov := provenance.New(provDeps)
	epicDeps := epic.Deps{Store: epicsql.New(db), Work: coreEpicWork{h}, Snapshots: snaps, Fleet: h.dispatch, Updates: browserUpdates{h},
		Lifetime: h.ctx, Logger: h.logger}
	if cc.gitDir != "" {
		epicDeps.Shadows = git // the integration branches live in the shadow repos
	}
	if disk != nil {
		epicDeps.Blobs = disk // the fan-out bundles
	}
	epics := epic.New(epicDeps)
	blobs := blob.New(blob.Deps{
		Store: disk, MaxSize: maxBlob, Fleet: h.dispatch, Scope: uploadScopes{pipes, snaps, &h.sessionMoves},
		Downloads: downloadScopes{deploys, git, snaps, &h.sessionMoves, epics}, Referrers: []blob.Referrer{pipes, pins, &h.sessionMoves, epics}, Lifetime: h.ctx, Logger: h.logger,
	})
	var reg *registry.Service
	if disk != nil {
		if reg, err = registry.New(registry.Deps{
			Store: registrysql.New(db), Projects: coreRegistryProjects{h}, Blobs: disk, Keeper: blobs, MaxBlob: maxBlob,
			UploadDir: cc.registryUploads, Logger: h.logger,
		}); err != nil {
			return fmt.Errorf("open the registry: %w", err)
		}
		pins.Add("registry", reg)
		events.On(bus, "registry.forget-deleted-project", reg.OnProjectDeleted)
		images.reg = reg
	}
	extDeps := registry.ExternalDeps{Store: registrysql.New(db), Sealer: registrySealer{h}, Tokens: trackerCreds{h}, Projects: coreRegistryProjects{h},
		Keeper: blobs, Updates: browserUpdates{h}, Logger: h.logger}
	if disk != nil {
		extDeps.Blobs = disk // the images pushed to external registries
	}
	externals := registry.NewExternals(extDeps)
	pulls.ext = externals
	alerts := alert.New(alert.Deps{Store: alertsql.New(db), Incidents: incs, Projects: alertProjects{h, deploys}, Sealer: alertSealer{h},
		Updates: browserUpdates{h}, Logger: h.logger})

	// Subscriptions. Names are stable: the outbox records which handled each event.
	events.On(bus, "pipeline.run-merged-commit", pipes.OnMergeLanded)
	events.On(bus, "pipeline.run-pushed-commit", pipes.OnRefsUpdated)
	events.On(bus, "githost.keep-deleted-repo", git.OnRepoDeleted)
	events.On(bus, "githost.mirror-pushed-refs", git.OnRefsUpdated)
	events.On(bus, "githost.note-delivered-head", git.OnMergeLanded)
	events.On(bus, "pipeline.forget-deleted-repo", pipes.OnRepoDeleted)
	events.On(bus, "pipeline.forget-deleted-project", pipes.OnProjectDeleted)
	events.On(bus, "pulse.pipeline-failed", h.onPipelineRunFinished)
	events.On(bus, "deploy.release-passed-runs", deploys.OnRunFinished)
	events.On(bus, "deploy.deploy-new-release", deploys.OnReleaseCreated)
	events.On(bus, "deploy.promote-succeeded", deploys.OnDeployFinished)
	events.On(bus, "deploy.forget-deleted-repo", deploys.OnRepoDeleted)
	events.On(bus, "deploy.forget-deleted-project", deploys.OnProjectDeleted)
	events.On(bus, "pulse.deploy-awaiting-approval", h.onDeployRequested)
	events.On(bus, "pulse.deploy-rolled-back", h.onDeployFinished)
	events.On(bus, "incident.respond-opened", incs.OnIncidentOpened)
	events.On(bus, "incident.note-resolved", incs.OnIncidentResolved)
	events.On(bus, "incident.record-fix", incs.OnMergeLanded)
	events.On(bus, "incident.forget-deleted-project", incs.OnProjectDeleted)
	events.On(bus, "incident.resolve-removed-services", incs.OnDeployFinished)
	events.On(bus, "autopilot.resume-for-incident", h.resumeAutopilotForIncident)
	events.On(bus, "pulse.incident-opened", h.onIncidentResponded)
	events.On(bus, "pulse.incident-resolved", h.onIncidentResolved)
	events.On(bus, "runbook.record-revision", books.OnRunFinished)
	events.On(bus, "runbook.forget-deleted-repo", books.OnRepoDeleted)
	events.On(bus, "runbook.forget-deleted-project", books.OnProjectDeleted)
	events.On(bus, "maintenance.respond-tripped", maint.OnTripped)
	events.On(bus, "maintenance.note-recovered", maint.OnRecovered)
	events.On(bus, "maintenance.forget-deleted-project", maint.OnProjectDeleted)
	events.On(bus, "pulse.maintenance-tripped", h.onMaintenanceResponded)
	events.On(bus, "registry.push-external-images", externals.OnRunFinished)
	events.On(bus, "registry.forget-deleted-project-pushes", externals.OnProjectDeleted)
	events.On(bus, "alert.forget-deleted-project", alerts.OnProjectDeleted)
	events.On(bus, "snapshot.clock-delivered-issue", snaps.OnMergeLanded)
	events.On(bus, "snapshot.reap-deleted-chat", snaps.OnChatDeleted)
	events.On(bus, "snapshot.reap-deleted-project", snaps.OnProjectDeleted)
	events.On(bus, "snapshot.forget-deleted-repo", snaps.OnRepoDeleted)
	events.On(bus, "review.outdate-comments", revs.OnTurnSnapshotted)
	events.On(bus, "review.forget-deleted-project", revs.OnProjectDeleted)
	events.On(bus, "review.forget-deleted-repo", revs.OnRepoDeleted)
	events.On(bus, "provenance.record-merge", prov.OnMergeLanded)
	events.On(bus, "provenance.forget-deleted-repo", prov.OnRepoDeleted)
	events.On(bus, "provenance.forget-deleted-project", prov.OnProjectDeleted)
	events.On(bus, "epic.merge-reviewed-child", epics.OnIssueReviewReady)
	events.On(bus, "epic.merge-snapshotted-child", epics.OnTurnSnapshotted)
	events.On(bus, "epic.follow-delivered-default", epics.OnMergeLanded)
	events.On(bus, "epic.follow-pushed-default", epics.OnRefsUpdated)
	events.On(bus, "epic.forget-deleted-project", epics.OnProjectDeleted)
	events.On(bus, "epic.forget-deleted-repo", epics.OnRepoDeleted)

	h.mods = modules{
		bus: bus, pipelines: pipes, blobs: blobs, deploys: deploys, incidents: incs, githost: git, runbooks: books, maintenance: maint, registry: reg,
		snapshots: snaps, reviews: revs, provenance: prov, epics: epics, pins: pins,
		retention: []retentionStep{{name: "pipeline", batch: func(ctx context.Context, now time.Time, days RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := pipes.Compact(ctx, now, pipeline.Retention{KeepPassed: days.ArtifactRuns, EndedFor: time.Duration(days.PipelineDays) * 24 * time.Hour}, limit)
			if errors.Is(err, pipeline.ErrKeepUnavailable) {
				return store.CompactBatchResult{}, fmt.Errorf("%w: %w", errRetentionSkip, err)
			}
			return store.CompactBatchResult{Rows: res.Rows, Items: res.Items, Done: res.Done}, err
		}}, {name: "deploys", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := deploys.Compact(ctx, deploy.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: res.Items, Done: res.Done}, err
		}}, {name: "incidents", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			n, done, err := incs.Compact(ctx, incident.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: int64(n), Items: n, Done: done}, err
		}}, {name: "maintenance", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			n, done, err := maint.Compact(ctx, maintenance.DefaultRetention, limit)
			return store.CompactBatchResult{Rows: int64(n), Items: n, Done: done}, err
		}}, {name: "snapshots", batch: func(ctx context.Context, now time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := snaps.Compact(ctx, now, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}}, {name: "provenance", batch: func(ctx context.Context, now time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := prov.Compact(ctx, now, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}}},
		rest: []hubapi.Module{pipelinehttp.New(pipes), blobhttp.New(blobs), deployhttp.New(deploys), incidenthttp.New(incs), githostapi.New(git), runbookhttp.New(books),
			maintenancehttp.New(maint), snapshothttp.New(snaps), registryapi.NewExternals(externals), alerthttp.New(alerts), reviewhttp.New(revs),
			provenancehttp.New(prov), epichttp.New(epics)},
	}
	if reg != nil {
		// Before the blob collector (the pass's last step): what the registry forgets
		// here, the collector sweeps in the same pass.
		h.mods.retention = append(h.mods.retention, retentionStep{name: "registry", batch: func(ctx context.Context, _ time.Time, _ RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := reg.Compact(ctx, limit)
			return store.CompactBatchResult{Rows: res.Rows, Items: int(res.Rows), Done: res.Done}, err
		}})
		h.mods.rest = append(h.mods.rest, registryapi.New(reg))
	}
	h.goBackground(bus.Run)
	h.goBackground(incs.Run)
	h.goBackground(maint.Run)
	h.goBackground(alerts.Run)
	if disk != nil {
		h.goBackground(externals.RunPushes)
	}
	h.goBackground(func(ctx context.Context) { deploys.WatchExternal(ctx, cc.externalInterval) })
	h.goBackground(deploys.RunGitOps)
	h.goBackground(git.RunPolls)
	h.goBackground(func(ctx context.Context) {
		// Reviewers that answered (or died) while the hub was down are processed now.
		if err := revs.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the pending review rounds failed", "err", err)
		}
	})
	h.goBackground(func(ctx context.Context) {
		// Merges that landed while their provenance was being computed are computed now.
		if err := prov.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the pending merges' provenance failed", "err", err)
		}
	})
	h.goBackground(func(ctx context.Context) {
		// Children that reached review while the hub was down are merged now, and gates
		// that were running start again.
		epics.Reconcile(ctx)
	})
	h.goBackground(func(ctx context.Context) {
		// A push recorded on disk but not in the database (the hub stopped between the
		// two) is published now.
		if err := git.Reconcile(ctx); err != nil {
			h.logger.Warn("reconcile the hosted repos' refs failed", "err", err)
		}
	})
	return nil
}

// mountModules mounts the domains' REST routes, each behind the authentication it names.
func (s *Server) mountModules() {
	for _, m := range s.hub.mods.rest {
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
			}
			s.mux.Handle(r.Pattern, next)
		}
	}
}

// requireMachine admits a request carrying an active machine credential (any request
// with --no-auth).
func (s *Server) requireMachine(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := s.authenticateMachine(r); !ok || b.removed != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "a machine credential is required"})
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
	got, err := r.reg.PushImage(ctx, projectID, name, tag, oci.Descriptor{Digest: oci.Digest(root.Digest), MediaType: root.MediaType, Size: root.Size})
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

// registrySealer is registry.Sealer over the hub's secret key, bound to a registry host.
type registrySealer struct{ h *Hub }

func (s registrySealer) Seal(host, plaintext string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Seal(secrets.RegistryCredential(host), plaintext)
}

func (s registrySealer) Open(host, sealed string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Open(secrets.RegistryCredential(host), sealed)
}

// alertSealer is alert.Sealer over the hub's secret key, bound to a source's id.
type alertSealer struct{ h *Hub }

func (s alertSealer) Seal(id, plaintext string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Seal(secrets.AlertSource(id), plaintext)
}

func (s alertSealer) Open(id, sealed string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Open(secrets.AlertSource(id), sealed)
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

// browserUpdates tells the web app about a domain's records (fleet.update).
type browserUpdates struct{ h *Hub }

func (b browserUpdates) Broadcast(kind protocol.FleetKind, item any) {
	b.h.broadcastFleetUpdate(kind, item)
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

// hubSealer is deploy.Sealer over the hub's secret key (read when used: the key is set
// after the domains are built).
type hubSealer struct{ h *Hub }

func (s hubSealer) Seal(setID, plaintext string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Seal(secrets.SecretSet(setID), plaintext)
}

func (s hubSealer) Open(setID, sealed string) (string, error) {
	if s.h.secretBox == nil {
		return "", errors.New("this hub has no secret key")
	}
	return s.h.secretBox.Open(secrets.SecretSet(setID), sealed)
}

// hubAudit is deploy.Audit over the hub's audit log (the person comes from the request's
// context).
type hubAudit struct{ h *Hub }

func (a hubAudit) Record(ctx context.Context, action, message string, meta map[string]any) {
	a.h.recordAudit(ctx, store.AuditEvent{Action: action, Message: message, MetaJSON: auditMeta(meta)})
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
	h.issueCommented(ctx, issueID)
	return nil
}

// openLabelledIssues counts a project's issues of kind labelled label that are not done
// or canceled.
func (h *Hub) openLabelledIssues(ctx context.Context, projectID, kind, label string) (int, error) {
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
			MetaJSON: auditMeta(map[string]any{"hold_sid": hd.SID, "scope": hd.ScopeKind}),
		})
	}
	return c.requeue(ctx, issueID)
}

// OpenIncidentIssues counts a project's incident issues that are not done or canceled.
func (c coreIssues) OpenIncidentIssues(ctx context.Context, projectID string) (int, error) {
	return c.h.openLabelledIssues(ctx, projectID, store.IssueKindBug, incident.Label)
}
