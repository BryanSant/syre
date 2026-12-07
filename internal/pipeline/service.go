package pipeline

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
)

// Repo is a repo as runs need it. Repos belong to the hub's legacy core; Repos adapts
// them.
type Repo struct {
	ID        string
	Name      string
	RemoteURL string
	// Hosted: the hub hosts the repo (internal/githost). Its runs start from the git
	// host's ref changes, which see every push to it, not from merges.
	Hosted bool
	// DefaultBranch is the repo's default branch ("" when it names none).
	DefaultBranch string
	// Pipeline is the hub-stored pipeline (TOML) of a repo that cannot carry
	// .syre/pipeline.toml ("": the repo's own file).
	Pipeline   string
	ProjectIDs []string
}

// HasProject reports whether the repo is in project id.
func (r Repo) HasProject(id string) bool { return slices.Contains(r.ProjectIDs, id) }

// Project is a project as runs need it.
type Project struct {
	ID   string
	Name string
	// Container is the image the project's work runs in (nil: on the host).
	Container *protocol.ContainerSpec
}

// Repos is what the domain needs of the legacy core's projects and repos. Errors wrap
// ErrNotFound for what does not exist.
type Repos interface {
	Repo(ctx context.Context, id string) (Repo, error)
	Project(ctx context.Context, id string) (Project, error)
	// FindProject finds a project by id, sid or name.
	FindProject(ctx context.Context, ref string) (Project, error)
	// FindRepo finds a repo of project projectID by id, sid or name.
	FindRepo(ctx context.Context, projectID, ref string) (Repo, error)
}

// Blobs is what the domain needs of the blob store: a passed run's artifacts must be in
// it.
type Blobs interface {
	Stat(ctx context.Context, d blob.Digest) (blob.Info, error)
}

// Registry is what the domain needs of the hub's OCI registry: a passed run's images go
// into it, and leave it with their rows.
type Registry interface {
	// PushImage records the image whose root manifest is root (every blob it reaches is
	// in the blob store already) as the project's repository name, tagged tag.
	PushImage(ctx context.Context, projectID, name, tag string, root ImageRoot) (PushedImage, error)
	// UntagImage deletes the repository's tag when it still names digest (a later run
	// of the same commit may have moved it); a tag or repository that is gone is fine.
	UntagImage(ctx context.Context, projectID, name, tag, digest string) error
}

// ImageRoot is an image's root manifest, as a run's end names it.
type ImageRoot struct {
	Digest    string
	MediaType string
	Size      int64
}

// PushedImage is an image the registry recorded: where (<project key>/<name>:<tag>), its
// size with everything it reaches, and every digest it reaches besides its root.
type PushedImage struct {
	Reference string
	Size      int64
	Blobs     []string
}

// ErrNoRegistry: the hub keeps no images (it has no blob store).
var ErrNoRegistry = errors.New("this hub has no registry (it has no blob store)")

// Updates tells browsers about a run (a fleet.update of kind "pipeline_run").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Deps is what a Service is built from.
type Deps struct {
	Store   Store
	Repos   Repos
	Fleet   fleet.Dispatcher
	Updates Updates
	// Events is kicked after a run's end put RunFinished in the outbox.
	Events *events.Bus
	// Blobs is the hub's blob store (nil: the hub has none; a run with artifacts then
	// ends in error).
	Blobs Blobs
	// Keep names the digests other domains still need (a live release, F3): retention
	// keeps the artifacts and images with those digests, and their runs.
	Keep blob.Referrer
	// Registry is the hub's OCI registry (a passed run's images go into it).
	Registry Registry
	Logger   *slog.Logger
}

// Service is the pipeline domain's contract: the REST handler (pipelinehttp), the
// controller's inspect and pulse, and other domains call these methods only.
type Service struct {
	store    Store
	repos    Repos
	fleet    fleet.Dispatcher
	updates  Updates
	bus      *events.Bus
	blobs    Blobs
	keep     blob.Referrer
	registry Registry
	logger   *slog.Logger

	// active are the runs each machine runs (from its hello, or sent since): a run
	// running on a machine that is not here once the machine is current was lost.
	mu     sync.Mutex
	active map[string]map[string]bool
}

// New builds the Service and attaches it to d.Fleet: its queue is placed in every
// scheduler pass, it handles pipeline.step and pipeline.result, and it watches machines
// link (the runs they still have) and catch up (the runs they lost).
func New(d Deps) *Service {
	s := &Service{store: d.Store, repos: d.Repos, fleet: d.Fleet, updates: d.Updates, bus: d.Events, blobs: d.Blobs,
		keep: d.Keep, registry: d.Registry, logger: cmp.Or(d.Logger, slog.Default()), active: map[string]map[string]bool{}}
	d.Fleet.AddQueue(s)
	d.Fleet.Handle(protocol.MsgPipelineStep, s.onStep)
	d.Fleet.Handle(protocol.MsgPipelineResult, s.onResult)
	d.Fleet.Watch(ActiveKind, fleet.Watcher{Linked: s.linked, Current: s.failLost})
	return s
}

// ActiveKind keys the pipeline runs a machine lists as still running in worker.hello.
const ActiveKind = "pipeline"

// maxRefusals is how many machines may refuse a run for its requires before it ends in
// error instead of being placed again.
const maxRefusals = 3

// Subject names a run in the placement log and as a slot holder.
func Subject(runID string) string { return "pipeline:" + runID }

// TriggerBranch reports whether a merge into branch starts a run: it is the repo's
// default branch (deliveryDefault when the repo names none) and not under syre/.
func TriggerBranch(repoDefault, branch, deliveryDefault string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "syre/") {
		return false
	}
	return branch == cmp.Or(strings.TrimSpace(repoDefault), strings.TrimSpace(deliveryDefault))
}

// Request asks for a run of a repo's pipeline at a ref (branch or tag) or a commit.
type Request struct {
	ProjectID string
	RepoID    string
	Ref       string
	SHA       string
	Trigger   string
	TaskID    string
	// Key, when set, makes the request idempotent (Run.Key).
	Key string
	// Once: a commit that already has a run on Ref (in any state), or a run on Ref still
	// queued with no commit yet (it builds the branch's head when it starts), is not run
	// again; that run is returned. For a polled push, which may be a merge Syre made and
	// is building already.
	Once bool
}

// Queue queues a run. A run of the same repo at the same commit that is still queued or
// running, or a run made with the same Key, is returned instead of a second one.
func (s *Service) Queue(ctx context.Context, req Request) (Run, error) {
	req.Ref, req.SHA = strings.TrimSpace(req.Ref), strings.TrimSpace(req.SHA)
	if req.Ref == "" && req.SHA == "" {
		return Run{}, fmt.Errorf("%w: a pipeline run needs a ref or a commit", ErrInvalid)
	}
	if req.Ref != "" && !gitutil.ValidRef(req.Ref) {
		return Run{}, fmt.Errorf("%w: %q is not a branch or tag name", ErrInvalid, req.Ref)
	}
	if req.SHA != "" && !gitutil.ValidSHA(req.SHA) {
		return Run{}, fmt.Errorf("%w: %q is not a commit id", ErrInvalid, req.SHA)
	}
	repo, err := s.repos.Repo(ctx, req.RepoID)
	if err != nil {
		return Run{}, err
	}
	if req.ProjectID == "" && len(repo.ProjectIDs) > 0 {
		req.ProjectID = repo.ProjectIDs[0]
	}
	if !repo.HasProject(req.ProjectID) {
		return Run{}, fmt.Errorf("%w: repo %s is not in the project", ErrNotFound, repo.Name)
	}
	if req.Once && req.SHA != "" && req.Ref != "" {
		runs, err := s.store.ListRuns(ctx, RunFilter{RepoID: repo.ID, Ref: req.Ref, Limit: 50})
		if err != nil {
			return Run{}, err
		}
		for _, r := range runs {
			if r.SHA == req.SHA || (r.SHA == "" && r.State == protocol.PipelineQueued) {
				return r, nil
			}
		}
	}
	if req.SHA != "" {
		live, err := s.store.ListRuns(ctx, RunFilter{RepoID: repo.ID, States: []string{protocol.PipelineQueued, protocol.PipelineRunning}})
		if err == nil {
			for _, r := range live {
				if r.SHA != "" && (strings.HasPrefix(r.SHA, req.SHA) || strings.HasPrefix(req.SHA, r.SHA)) {
					return r, nil
				}
			}
		}
	}
	run, err := s.store.CreateRun(ctx, Run{
		ProjectID: req.ProjectID, RepoID: repo.ID, Ref: req.Ref, SHA: req.SHA,
		Trigger: cmp.Or(req.Trigger, TriggerManual), TaskID: req.TaskID, Key: req.Key,
		Requires: s.requiresFor(ctx, repo),
	})
	if err != nil {
		return run, err
	}
	s.logger.Info("pipeline run queued", "run", run.SID, "repo", repo.Name, "ref", run.Ref, "sha", run.SHA, "trigger", run.Trigger)
	s.broadcast(ctx, run)
	s.fleet.Kick()
	return run, nil
}

// requiresFor is what a new run of repo is placed by: the union of the hub-stored
// pipeline's requires, else what a machine last read from the repo's own file (the
// latest run that recorded any). Union across steps: one machine runs every step of a
// run.
func (s *Service) requiresFor(ctx context.Context, repo Repo) fleet.Requires {
	if strings.TrimSpace(repo.Pipeline) != "" {
		if p, err := spec.Parse([]byte(repo.Pipeline)); err == nil {
			return p.Requires()
		}
		return fleet.Requires{}
	}
	runs, err := s.store.ListRuns(ctx, RunFilter{RepoID: repo.ID, Limit: 20})
	if err != nil {
		return fleet.Requires{}
	}
	for _, r := range runs {
		if r.State == protocol.PipelinePassed || r.State == protocol.PipelineFailed || r.State == protocol.PipelineCanceled {
			return r.Requires
		}
	}
	return fleet.Requires{}
}

// Get returns a run, with its steps, by id or sid.
func (s *Service) Get(ctx context.Context, ref string) (Run, error) {
	id, err := s.store.ResolveRun(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Run{}, err
	}
	return s.store.GetRun(ctx, id)
}

// List returns runs without their steps, newest first.
func (s *Service) List(ctx context.Context, f RunFilter) ([]Run, error) {
	return s.store.ListRuns(ctx, f)
}

// StepTail returns one step of a run (by id or sid) with its output tail.
func (s *Service) StepTail(ctx context.Context, runRef string, index int) (Step, error) {
	id, err := s.store.ResolveRun(ctx, strings.TrimSpace(runRef))
	if err != nil {
		return Step{}, err
	}
	return s.store.GetStep(ctx, id, index)
}

// Artifacts lists recorded artifacts, the newest run's first.
func (s *Service) Artifacts(ctx context.Context, f ArtifactFilter) ([]Artifact, error) {
	return s.store.ListArtifacts(ctx, f)
}

// FindArtifact returns the artifact called name of the newest run of repoID at commit
// sha that has one (ErrNotFound when none does).
func (s *Service) FindArtifact(ctx context.Context, repoID, sha, name string) (Artifact, error) {
	return s.store.FindArtifact(ctx, repoID, sha, name)
}

// Images lists recorded images, the newest run's first.
func (s *Service) Images(ctx context.Context, f ImageFilter) ([]Image, error) {
	return s.store.ListImages(ctx, f)
}

// FindImage returns the image called name of the newest run of repoID at commit sha that
// has one (ErrNotFound when none does).
func (s *Service) FindImage(ctx context.Context, repoID, sha, name string) (Image, error) {
	return s.store.FindImage(ctx, repoID, sha, name)
}

// ReferencedDigests names every blob an artifact or an image names (blob.Referrer): the
// blob store keeps them.
func (s *Service) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) {
	ds, err := s.store.Digests(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]blob.Digest, len(ds))
	for i, d := range ds {
		out[i] = blob.Digest(d)
	}
	return out, nil
}

// FindProject and FindRepo resolve the project and repo a request names (REST).
func (s *Service) FindProject(ctx context.Context, ref string) (Project, error) {
	return s.repos.FindProject(ctx, ref)
}

func (s *Service) FindRepo(ctx context.Context, projectID, ref string) (Repo, error) {
	return s.repos.FindRepo(ctx, projectID, ref)
}

// Cancel stops a run (by id or sid): a queued one ends at once; a running one is
// stopped on its machine, which reports it canceled (or, when the machine is offline,
// it ends now and the machine's later report is ignored).
func (s *Service) Cancel(ctx context.Context, ref string) (Run, error) {
	run, err := s.Get(ctx, ref)
	if err != nil {
		return run, err
	}
	switch run.State {
	case protocol.PipelineQueued:
		s.finish(ctx, run, nil, RunEnd{ID: run.ID, State: protocol.PipelineCanceled, At: time.Now().UTC()})
	case protocol.PipelineRunning:
		if s.fleet.Send(run.WorkerID, protocol.MsgPipelineCancel, protocol.PipelineCancel{RunID: run.ID}) == nil {
			return run, nil
		}
		s.finish(ctx, run, nil, RunEnd{ID: run.ID, State: protocol.PipelineCanceled,
			Error: "the machine was offline when the run was canceled", At: time.Now().UTC()})
	default:
		return run, fmt.Errorf("%w: run %s already ended (%s)", ErrInvalid, run.SID, run.State)
	}
	return s.store.GetRun(ctx, run.ID)
}

// AcceptsUpload reports whether machine may upload blobs for run runID: the run is
// running there (blob.UploadScope).
func (s *Service) AcceptsUpload(ctx context.Context, machine, runID string) bool {
	_, ok := s.runningOn(ctx, machine, runID)
	return ok
}

// finish ends a run (once), with its artifacts and its RunFinished event, and does what
// follows a run's end. steps are the run's steps as last reported (nil: the stored
// ones).
func (s *Service) finish(ctx context.Context, run Run, steps []Step, end RunEnd) {
	if steps == nil {
		steps = run.Steps
	}
	ev := RunFinished{
		RunID: run.ID, RunSID: run.SID, ProjectID: run.ProjectID, RepoID: run.RepoID, Ref: run.Ref,
		SHA: cmp.Or(end.SHA, run.SHA), Trigger: run.Trigger, TaskID: run.TaskID, MachineID: run.WorkerID,
		State: end.State, Error: end.Error, Artifacts: end.Artifacts, Images: end.Images, DeployFile: end.DeployFile,
		ComposeFiles: end.ComposeFiles, HostFile: end.HostFile, HostScripts: end.HostScripts, FinishedAt: end.At,
	}
	if repo, err := s.repos.Repo(ctx, run.RepoID); err == nil {
		ev.Repo, ev.DefaultBranch = repo.Name, TriggerBranch(repo.DefaultBranch, run.Ref, "")
	}
	if end.State == protocol.PipelineFailed {
		ev.FailedStep = failingStep(steps, end.DigestJSON)
	}
	ended, err := s.store.FinishRun(ctx, end, ev)
	if err != nil {
		s.logger.Warn("finish pipeline run failed", "run_id", end.ID, "err", err)
		return
	}
	if !ended {
		return
	}
	if s.bus != nil {
		s.bus.Kick()
	}
	cur, err := s.store.GetRun(ctx, end.ID)
	if err != nil {
		return
	}
	s.logger.Info("pipeline run ended", "run", cur.SID, "state", cur.State, "sha", cur.SHA, "artifacts", len(end.Artifacts),
		"images", len(end.Images), "err", cur.Error)
	s.broadcast(ctx, cur)
	s.fleet.Kick()
}

// failingStep is the name of the failing step ("" when none failed).
func failingStep(steps []Step, digestJSON string) string {
	for _, st := range steps {
		if st.State == protocol.StepFailed {
			return st.Name
		}
	}
	if d := digestOf(digestJSON); d != nil && d.Verify != nil {
		return d.Verify.Step
	}
	return ""
}

// FailingStep is the name of run's failing step ("" when none failed).
func FailingStep(run Run) string { return failingStep(run.Steps, run.DigestJSON) }

// Digest is a run's digest (nil when it has none).
func Digest(run Run) *protocol.RunDigest { return digestOf(run.DigestJSON) }

func digestOf(raw string) *protocol.RunDigest {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var d protocol.RunDigest
	if json.Unmarshal([]byte(raw), &d, protocol.JSONOptions) != nil {
		return nil
	}
	return &d
}

// runArtifacts checks a passed result's artifacts (each named once, its blob in the
// store) and converts them.
func (s *Service) runArtifacts(ctx context.Context, in []protocol.PipelineArtifact) ([]ArtifactFile, error) {
	if s.blobs == nil {
		return nil, errors.New("the run has artifacts but this hub has no blob store")
	}
	seen := map[string]bool{}
	out := make([]ArtifactFile, 0, len(in))
	for _, a := range in {
		name := strings.TrimSpace(a.Name)
		if name == "" || strings.ContainsAny(name, "/\\") || seen[name] {
			return nil, fmt.Errorf("artifact name %q is empty, a path or used twice", a.Name)
		}
		seen[name] = true
		dg, err := blob.ParseDigest(a.Digest)
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", name, err)
		}
		info, err := s.blobs.Stat(ctx, dg)
		if err != nil {
			return nil, fmt.Errorf("artifact %s (%s) is not in the hub's blob store", name, dg)
		}
		out = append(out, ArtifactFile{Step: a.Step, Name: name, Path: a.Path, Digest: string(dg), Size: info.Size})
	}
	return out, nil
}

// runImages puts a passed result's images into the hub's registry as
// <project>/<name>, tagged with the run's commit: every blob each reaches must be in the
// blob store already (syred uploaded them over its link). A registry that refuses one
// ends the run in error.
func (s *Service) runImages(ctx context.Context, run Run, sha string, in []protocol.PipelineImage) ([]ImageFile, error) {
	if s.registry == nil {
		return nil, ErrNoRegistry
	}
	if !gitutil.ValidSHA(sha) {
		return nil, fmt.Errorf("the run's images need its commit, and %q is not one", sha)
	}
	seen := map[string]bool{}
	out := make([]ImageFile, 0, len(in))
	for _, im := range in {
		if !spec.ValidImageName(im.Name) || seen[im.Name] {
			return nil, fmt.Errorf("image name %q is not an image name or is used twice", im.Name)
		}
		seen[im.Name] = true
		if _, err := blob.ParseDigest(im.Digest); err != nil {
			return nil, fmt.Errorf("image %s: %w", im.Name, err)
		}
		pushed, err := s.registry.PushImage(ctx, run.ProjectID, im.Name, sha, ImageRoot{Digest: im.Digest, MediaType: im.MediaType, Size: im.Size})
		if err != nil {
			return nil, fmt.Errorf("image %s: the registry refused it: %w", im.Name, err)
		}
		out = append(out, ImageFile{Name: im.Name, Digest: im.Digest, MediaType: im.MediaType, ManifestSize: im.Size, Size: pushed.Size,
			Platform: im.Platform, Reference: pushed.Reference, Blobs: pushed.Blobs})
	}
	return out, nil
}

// broadcast tells browsers about a run (its steps without output tails).
func (s *Service) broadcast(ctx context.Context, run Run) {
	if s.updates == nil {
		return
	}
	if run.Steps == nil {
		if full, err := s.store.GetRun(ctx, run.ID); err == nil {
			run = full
		}
	}
	s.updates.Broadcast(protocol.FleetKindPipelineRun, s.View(ctx, run, false))
}
