package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/blob/blobhttp"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/pipeline/pipelinehttp"
	"github.com/BryanSant/syre/internal/pipeline/pipelinesql"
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
// A new domain (F3 deploy, ...) is added here and nowhere else in the controller: build
// its store and Service, subscribe its handlers, mount its handler, add its retention
// step, and register what it needs from other domains (Pins for blobs a release keeps).

// modules are the factory domains of a hub NewServer built (zero for a bare NewHub:
// every use checks).
type modules struct {
	bus       *events.Bus
	pipelines *pipeline.Service
	blobs     *blob.Service
	// pins are the blobs something besides artifact rows still needs (F3 adds live
	// releases): retention keeps them and the artifacts that name them.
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
	// The blob store (pipeline artifacts) lives in [blobs] dir, else next to the database.
	var disk blob.Store
	var maxBlob int64
	if dir := blobsDir(cfg); dir != "" {
		bs, err := blob.NewDisk(dir, cfg.Blobs.MaxBytes())
		if err != nil {
			return fmt.Errorf("open the blob store: %w", err)
		}
		disk, maxBlob = bs, cfg.Blobs.MaxBytes()
	}
	return s.hub.compose(disk, maxBlob)
}

// compose builds the factory domains over the hub's database, with disk as the blob
// store (nil: the hub has none) taking blobs of at most maxBlob bytes.
func (h *Hub) compose(disk blob.Store, maxBlob int64) error {
	sq, ok := h.store.(interface{ DB() *sql.DB })
	if !ok {
		return errors.New("the hub's factory domains need its SQLite database")
	}
	db := sq.DB()
	outbox := eventsql.New(db)
	bus := events.New(outbox, h.logger)
	pins := &blob.Pins{}

	pipes := pipeline.New(pipeline.Deps{
		Store: pipelinesql.New(db, outbox), Repos: coreRepos{h}, Fleet: h.dispatch, Updates: browserUpdates{h},
		Events: bus, Blobs: disk, Keep: pins, Logger: h.logger,
	})
	blobs := blob.New(blob.Deps{
		Store: disk, MaxSize: maxBlob, Fleet: h.dispatch, Scope: pipes,
		Referrers: []blob.Referrer{pipes, pins}, Lifetime: h.ctx, Logger: h.logger,
	})

	// Subscriptions. Names are stable: the outbox records which handled each event.
	events.On(bus, "pipeline.run-merged-commit", pipes.OnMergeLanded)
	events.On(bus, "pipeline.forget-deleted-repo", pipes.OnRepoDeleted)
	events.On(bus, "pipeline.forget-deleted-project", pipes.OnProjectDeleted)
	events.On(bus, "pulse.pipeline-failed", h.onPipelineRunFinished)

	h.mods = modules{
		bus: bus, pipelines: pipes, blobs: blobs, pins: pins,
		retention: []retentionStep{{name: "pipeline", batch: func(ctx context.Context, now time.Time, days RetentionDays, limit int) (store.CompactBatchResult, error) {
			res, err := pipes.Compact(ctx, now, pipeline.Retention{KeepPassed: days.ArtifactRuns, EndedFor: time.Duration(days.PipelineDays) * 24 * time.Hour}, limit)
			if errors.Is(err, pipeline.ErrKeepUnavailable) {
				return store.CompactBatchResult{}, fmt.Errorf("%w: %w", errRetentionSkip, err)
			}
			return store.CompactBatchResult{Rows: res.Rows, Items: res.Items, Done: res.Done}, err
		}}},
		rest: []hubapi.Module{pipelinehttp.New(pipes), blobhttp.New(blobs)},
	}
	h.goBackground(bus.Run)
	return nil
}

// mountModules mounts the domains' REST routes, each behind the authentication it names.
func (s *Server) mountModules() {
	for _, m := range s.hub.mods.rest {
		for _, r := range m.Routes() {
			var next http.Handler
			switch r.Access {
			case hubapi.Machine:
				next = s.requireMachine(m.ServeHTTP)
			case hubapi.MachineOrPerson:
				next = s.requireMachineOrBrowser(m.ServeHTTP)
			default:
				next = s.requireBrowserAuth(m.ServeHTTP)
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

// pipelineErr makes a store error the pipeline domain's.
func pipelineErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: pipeline.ErrNotFound}
	}
	return err
}

// coreRepos is pipeline.Repos over the hub's projects and repos.
type coreRepos struct{ h *Hub }

func pipelineRepo(r store.Repo) pipeline.Repo {
	return pipeline.Repo{ID: r.ID, Name: r.Name, RemoteURL: r.RemoteURL, DefaultBranch: r.DefaultBranch,
		Pipeline: r.Pipeline, ProjectIDs: r.ProjectIDs}
}

func pipelineProject(p store.Project) pipeline.Project {
	return pipeline.Project{ID: p.ID, Name: p.Name, Container: projectContainer(p)}
}

func (c coreRepos) Repo(ctx context.Context, id string) (pipeline.Repo, error) {
	r, err := c.h.store.GetRepo(ctx, id)
	if err != nil {
		return pipeline.Repo{}, pipelineErr(err)
	}
	return pipelineRepo(r), nil
}

func (c coreRepos) Project(ctx context.Context, id string) (pipeline.Project, error) {
	p, err := c.h.store.GetProject(ctx, id)
	if err != nil {
		return pipeline.Project{}, pipelineErr(err)
	}
	return pipelineProject(p), nil
}

func (c coreRepos) FindProject(ctx context.Context, ref string) (pipeline.Project, error) {
	p, err := c.h.resolveProject(ctx, ref)
	if err != nil {
		return pipeline.Project{}, pipelineErr(err)
	}
	return pipelineProject(p), nil
}

func (c coreRepos) FindRepo(ctx context.Context, projectID, ref string) (pipeline.Repo, error) {
	r, err := resolveRepoIn(ctx, c.h.store, projectID, ref)
	if err != nil {
		return pipeline.Repo{}, pipelineErr(err)
	}
	return pipelineRepo(r), nil
}

// browserUpdates tells the web app about a domain's records (fleet.update).
type browserUpdates struct{ h *Hub }

func (b browserUpdates) Broadcast(kind string, item any) { b.h.broadcastFleetUpdate(kind, item) }
