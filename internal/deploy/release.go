package deploy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
)

// Releases. A repo's latest run on its default branch is its head; when a run ends, the
// domain records it and tries to build a release of the project: every repo of the
// project whose head carries a deploy file must have passed, every service its file
// declares is pinned to the head's commit and the digest of the artifact it names, and a
// release with the same content is not built twice.
//
// The deploy file is the one at the commit the run built: the run's machine read it from
// the commit (.syre/deploy.toml) and it came with the run's end (RunFinished.DeployFile).
// The hub has no copy of a repo in general, and reading the file from the commit the
// pipeline passed is the only reading that cannot drift from what was built.

// OnRunFinished records a default-branch run's end as its repo's head and builds a
// release when the project's heads allow one. A run that says nothing about the code
// (canceled, error, skipped) leaves the head as it was. Redelivery is harmless: a head
// that is not newer changes nothing, and a release with the same content is not built
// twice.
func (s *Service) OnRunFinished(ctx context.Context, _ events.Meta, ev pipeline.RunFinished) error {
	if !ev.DefaultBranch || ev.ProjectID == "" || ev.RepoID == "" {
		return nil
	}
	if ev.State != protocol.PipelinePassed && ev.State != protocol.PipelineFailed {
		return nil
	}
	newer, err := s.store.PutHead(ctx, Head{ProjectID: ev.ProjectID, RepoID: ev.RepoID, Repo: ev.Repo, RunID: ev.RunID,
		RunSID: ev.RunSID, SHA: ev.SHA, Passed: ev.Passed(), DeployFile: ev.DeployFile, ComposeFiles: ev.ComposeFiles, FinishedAt: ev.FinishedAt})
	if err != nil {
		return err
	}
	if !newer || ev.State != protocol.PipelinePassed {
		return nil
	}
	if _, err := s.buildRelease(ctx, ev.ProjectID); err != nil && !errors.Is(err, errNoRelease) {
		return err
	}
	return nil
}

// errNoRelease: the project's heads allow no release now (a repo's latest run failed,
// or no repo has a deploy file); it is not an error of the caller's.
var errNoRelease = errors.New("no release")

// BuildRelease builds a release of a project from its repos' heads, or returns the
// release with the same content when there is one. It returns ErrNotFound when the heads
// allow none (no repo has a deploy file, or one's latest run did not pass); a head that
// cannot be released records why (Head.Problem).
func (s *Service) BuildRelease(ctx context.Context, projectID string) (Release, error) {
	rel, err := s.buildRelease(ctx, projectID)
	if errors.Is(err, errNoRelease) {
		return Release{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return rel, err
}

func (s *Service) buildRelease(ctx context.Context, projectID string) (Release, error) {
	heads, err := s.store.ListHeads(ctx, projectID)
	if err != nil {
		return Release{}, err
	}
	bound := map[string]bool{}
	if repos, err := s.projects.Repos(ctx, projectID); err == nil {
		for _, r := range repos {
			bound[r.ID] = true
		}
	} else if !errors.Is(err, ErrNotFound) {
		return Release{}, err
	}
	gated := map[string]bool{}
	gates, err := s.store.ListReleaseGates(ctx, projectID)
	if err != nil {
		return Release{}, err
	}
	for _, g := range gates {
		gated[g.RepoID] = g.ExternalChecks
	}
	rel := Release{ProjectID: projectID}
	owner := map[string]string{}
	for _, h := range heads {
		if !bound[h.RepoID] || strings.TrimSpace(h.DeployFile) == "" {
			continue
		}
		if !h.Passed {
			return Release{}, fmt.Errorf("%w: %s's latest run on its default branch (%s) did not pass", errNoRelease, h.Repo, h.RunSID)
		}
		external := ExternalNotRequired
		if gated[h.RepoID] {
			ext := s.external(ctx, h)
			if ext.State != ExternalPassed {
				problem := gateProblem(h, ext)
				if h.Problem != problem {
					s.setProblem(ctx, projectID, h.RepoID, problem)
				}
				return Release{}, fmt.Errorf("%w: %s", errNoRelease, problem)
			}
			external = ExternalPassed
		} else if h.External.State != ExternalNotRequired {
			s.recordExternal(ctx, h, ExternalCheck{}) // the gate was turned off since
		}
		svcs, problem := s.pin(ctx, h)
		if problem != "" {
			if h.Problem != problem {
				s.setProblem(ctx, projectID, h.RepoID, problem)
				s.logger.Warn("release not built", "project_id", projectID, "repo", h.Repo, "sha", h.SHA, "problem", problem)
			}
			return Release{}, fmt.Errorf("%w: %s", errNoRelease, problem)
		}
		if h.Problem != "" {
			s.setProblem(ctx, projectID, h.RepoID, "")
		}
		for _, sv := range svcs {
			if other, dup := owner[sv.Name]; dup {
				problem := fmt.Sprintf("service %s is declared by both %s and %s", sv.Name, other, h.Repo)
				s.setProblem(ctx, projectID, h.RepoID, problem)
				return Release{}, fmt.Errorf("%w: %s", errNoRelease, problem)
			}
			owner[sv.Name] = h.Repo
		}
		rel.Repos = append(rel.Repos, ReleaseRepo{RepoID: h.RepoID, Repo: h.Repo, SHA: h.SHA, RunID: h.RunID, RunSID: h.RunSID, External: external})
		rel.Services = append(rel.Services, svcs...)
	}
	if len(rel.Services) == 0 {
		return Release{}, fmt.Errorf("%w: no repo of the project has a deploy file", errNoRelease)
	}
	slices.SortFunc(rel.Repos, func(a, b ReleaseRepo) int { return strings.Compare(a.RepoID, b.RepoID) })
	slices.SortFunc(rel.Services, func(a, b protocol.DeployService) int { return strings.Compare(a.Name, b.Name) })
	rel.Key = releaseKey(rel)
	rel, created, err := s.store.CreateRelease(ctx, rel, func(r Release) []Event {
		names := make([]string, len(r.Services))
		for i, sv := range r.Services {
			names[i] = sv.Name
		}
		return []Event{ReleaseCreated{ReleaseID: r.ID, ReleaseSID: r.SID, ProjectID: r.ProjectID, Repos: r.Repos,
			Services: names, CreatedAt: r.CreatedAt}}
	})
	if err != nil {
		return rel, err
	}
	if created {
		s.kick()
		s.logger.Info("release built", "release", rel.SID, "project_id", projectID, "services", len(rel.Services), "repos", len(rel.Repos))
		if s.updates != nil {
			s.updates.Broadcast(protocol.FleetKindRelease, rel)
		}
	}
	return rel, nil
}

// setProblem records why a head cannot be released (a failure is logged: the release is
// tried again on the next run's end).
func (s *Service) setProblem(ctx context.Context, projectID, repoID, problem string) {
	if err := s.store.SetHeadProblem(ctx, projectID, repoID, problem); err != nil {
		s.logger.Warn("record a release problem failed", "project_id", projectID, "repo_id", repoID, "err", err)
	}
}

// pin parses a head's deploy file and pins each service to its artifact; the problem
// says why it cannot be released.
func (s *Service) pin(ctx context.Context, h Head) ([]protocol.DeployService, string) {
	f, err := spec.Parse([]byte(h.DeployFile))
	if err != nil {
		return nil, fmt.Sprintf("%s at %s: %s", spec.Path, gitutil.ShortSHA(h.SHA), oneLine(err.Error()))
	}
	out := make([]protocol.DeployService, 0, len(f.Services))
	for _, sv := range f.Services {
		ds := protocol.DeployService{Name: sv.Name, Kind: sv.Kind, Repo: h.Repo, SHA: h.SHA, Logs: sv.Logs, SecretSet: sv.Secrets}
		switch sv.Kind {
		case protocol.ServiceBinary:
			art, err := s.artifacts.FindArtifact(ctx, h.RepoID, h.SHA, sv.Artifact)
			if errors.Is(err, pipeline.ErrNotFound) {
				return nil, fmt.Sprintf("service %s names artifact %s, which no passed run of %s at %s produced", sv.Name, sv.Artifact, h.Repo, gitutil.ShortSHA(h.SHA))
			}
			if err != nil {
				return nil, err.Error()
			}
			ds.Artifact, ds.Run = protocol.DeployArtifact{Name: art.Name, Digest: art.Digest, Size: art.Size}, sv.Run
		case protocol.ServiceCompose:
			if problem := s.pinCompose(ctx, h, sv, &ds); problem != "" {
				return nil, problem
			}
		case protocol.ServiceImage:
			di, problem := s.pinImage(ctx, h, sv.Name, sv.Image)
			if problem != "" {
				return nil, fmt.Sprintf("service %s: %s", sv.Name, problem)
			}
			ds.Images = []protocol.DeployImage{di}
		case protocol.ServiceStatic:
			return nil, fmt.Sprintf("service %s: %s services are not deployable yet", sv.Name, sv.Kind)
		}
		if hc := sv.Health; hc != nil {
			ds.Health = &protocol.DeployHealth{HTTP: hc.HTTP, IntervalMS: hc.Interval.Milliseconds(), TimeoutMS: hc.Timeout.Milliseconds(),
				StartGraceMS: hc.StartGrace.Milliseconds()}
		}
		out = append(out, ds)
	}
	return out, ""
}

// pinCompose pins a compose service: each image it maps, built by a passed run of the
// head's commit, and its compose file from that commit with those images' digests in
// it. The problem says why it cannot be pinned.
func (s *Service) pinCompose(ctx context.Context, h Head, sv spec.Service, ds *protocol.DeployService) string {
	text, ok := h.ComposeFiles[sv.Compose]
	switch {
	case !ok:
		return fmt.Sprintf("service %s: its compose file %s is not at %s", sv.Name, sv.Compose, gitutil.ShortSHA(h.SHA))
	case len(text) > protocol.DeployFileMax:
		return fmt.Sprintf("service %s: its compose file %s is larger than %d bytes", sv.Name, sv.Compose, protocol.DeployFileMax)
	}
	refs := map[string]string{}
	for _, svc := range slices.Sorted(maps.Keys(sv.Images)) {
		name := sv.Images[svc]
		if spec.ExternalImage(name) {
			di, err := externalImage(svc, name)
			if err != nil {
				return fmt.Sprintf("service %s: image %s (compose service %s): %s", sv.Name, name, svc, err)
			}
			ds.Images = append(ds.Images, di)
			refs[svc] = di.Pinned()
			continue
		}
		img, err := s.artifacts.FindImage(ctx, h.RepoID, h.SHA, name)
		if errors.Is(err, pipeline.ErrNotFound) {
			return fmt.Sprintf("service %s runs image %s (compose service %s), which no passed run of %s at %s built", sv.Name, name, svc, h.Repo, gitutil.ShortSHA(h.SHA))
		}
		if err != nil {
			return err.Error()
		}
		di := deployImage(svc, img)
		ds.Images = append(ds.Images, di)
		refs[svc] = di.Pinned()
	}
	pinned, err := pinCompose(text, refs)
	if err != nil {
		return fmt.Sprintf("service %s: compose file %s at %s %s", sv.Name, sv.Compose, gitutil.ShortSHA(h.SHA), oneLine(err.Error()))
	}
	ds.Compose = pinned
	return ""
}

// pinImage pins one image a service runs: an external image as the deploy file pins it,
// or the pipeline image of that name a passed run of the head's commit built. The
// problem says why it cannot be pinned.
func (s *Service) pinImage(ctx context.Context, h Head, service, name string) (protocol.DeployImage, string) {
	if spec.ExternalImage(name) {
		di, err := externalImage(service, name)
		if err != nil {
			return di, fmt.Sprintf("image %s: %s", name, err)
		}
		return di, ""
	}
	img, err := s.artifacts.FindImage(ctx, h.RepoID, h.SHA, name)
	if errors.Is(err, pipeline.ErrNotFound) {
		return protocol.DeployImage{}, fmt.Sprintf("image %s was built by no passed run of %s at %s", name, h.Repo, gitutil.ShortSHA(h.SHA))
	}
	if err != nil {
		return protocol.DeployImage{}, err.Error()
	}
	return deployImage(service, img), ""
}

// releaseKey is a release's content: its repos' commits and its pinned services. What
// the release gate saw is not content: turning the gate on does not make a release new.
func releaseKey(r Release) string {
	repos := slices.Clone(r.Repos)
	for i := range repos {
		repos[i].External = ExternalNotRequired
	}
	// Plain data: marshaling cannot fail.
	b, _ := json.Marshal(struct {
		Repos    []ReleaseRepo
		Services []protocol.DeployService
	}{repos, r.Services}, json.Deterministic(true))
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// OnReleaseCreated deploys a new release to the project's first environment (in
// promotion order). Keyed by the release: a redelivery returns the deploy the first made.
func (s *Service) OnReleaseCreated(ctx context.Context, _ events.Meta, ev ReleaseCreated) error {
	envs, err := s.store.ListEnvironments(ctx, ev.ProjectID)
	if err != nil {
		return err
	}
	if len(envs) == 0 {
		return nil
	}
	rel, err := s.store.GetRelease(ctx, ev.ReleaseID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.request(context.WithoutCancel(ctx), rel, envs[0], TriggerRelease, RequesterSyre, "release:"+rel.ID)
	return dropInvalid(err)
}

// OnDeployFinished promotes a release that succeeded in an environment to the next one
// (a new release on its way, or a promotion; never a rollback). Keyed by the deploy.
func (s *Service) OnDeployFinished(ctx context.Context, _ events.Meta, ev DeployFinished) error {
	if ev.State != protocol.DeploySucceeded || ev.Trigger == TriggerRollback {
		return nil
	}
	envs, err := s.store.ListEnvironments(ctx, ev.ProjectID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(envs, func(e Environment) bool { return e.ID == ev.EnvironmentID })
	if i < 0 || i == len(envs)-1 {
		return nil
	}
	rel, err := s.store.GetRelease(ctx, ev.ReleaseID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// A newer release that already reached this environment goes on instead.
	if cur, err := s.CurrentRelease(ctx, ev.EnvironmentID); err == nil && cur != "" && cur != rel.ID {
		return nil
	}
	_, err = s.request(context.WithoutCancel(ctx), rel, envs[i+1], TriggerPromote, RequesterSyre, "promote:"+ev.DeployID)
	return dropInvalid(err)
}

// dropInvalid drops what a retry cannot fix.
func dropInvalid(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// OnRepoDeleted forgets a deleted repo's heads; OnProjectDeleted everything of a deleted
// project. Deleting nothing is fine.
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	if ev.RepoID == "" {
		return nil
	}
	return s.store.DeleteRepo(ctx, ev.RepoID)
}

func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	return s.store.DeleteProject(ctx, ev.ProjectID)
}

// --- the release gate on external CI ------------------------------------------------

// external asks the repo's forge for the head commit's external CI and records what it
// said on the head.
func (s *Service) external(ctx context.Context, h Head) ExternalCheck {
	ext := ExternalCheck{State: ExternalUnknown, Summary: "the hub cannot read external CI (no forge is configured)"}
	if s.checks != nil {
		got, err := s.checks.CommitChecks(ctx, h.RepoID, h.SHA)
		switch {
		case err != nil:
			ext.Summary = oneLine(err.Error())
		case got.State == ExternalNotRequired:
			ext = ExternalCheck{State: ExternalNone}
		default:
			ext = got
		}
	}
	s.recordExternal(ctx, h, ext)
	return ext
}

// recordExternal stores ext on the head when it changed (and tells browsers).
func (s *Service) recordExternal(ctx context.Context, h Head, ext ExternalCheck) {
	if h.External == ext {
		return
	}
	if err := s.store.SetHeadExternal(ctx, h.ProjectID, h.RepoID, h.SHA, ext); err != nil {
		s.logger.Warn("record a head's external checks failed", "project_id", h.ProjectID, "repo", h.Repo, "err", err)
		return
	}
	if s.updates != nil {
		h.External = ext
		s.updates.Broadcast(protocol.FleetKindDeployHead, h)
	}
}

// gateProblem says why the gate holds a head.
func gateProblem(h Head, ext ExternalCheck) string {
	at := gitutil.ShortSHA(h.SHA)
	detail := ""
	if ext.Summary != "" {
		detail = ": " + ext.Summary
	}
	switch ext.State {
	case ExternalNone:
		return fmt.Sprintf("waiting for external CI to report on %s%s", at, detail)
	case ExternalPending:
		return fmt.Sprintf("waiting for external checks on %s%s", at, detail)
	case ExternalFailed:
		return fmt.Sprintf("external checks failed on %s%s", at, detail)
	case ExternalUnknown:
		return fmt.Sprintf("cannot read the external checks of %s%s", at, detail)
	case ExternalNotRequired, ExternalPassed:
	}
	return ""
}

// ReleaseGates returns a project's release gates (the repos that have one), with each
// repo's name.
func (s *Service) ReleaseGates(ctx context.Context, projectRef string) ([]ReleaseGate, error) {
	p, err := s.projects.FindProject(ctx, strings.TrimSpace(projectRef))
	if err != nil {
		return nil, err
	}
	gates, err := s.store.ListReleaseGates(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	if repos, err := s.projects.Repos(ctx, p.ID); err == nil {
		for _, r := range repos {
			names[r.ID] = r.Name
		}
	}
	out := gates[:0]
	for _, g := range gates {
		if name, ok := names[g.RepoID]; ok {
			g.Repo = name
			out = append(out, g)
		}
	}
	return out, nil
}

// SetReleaseGate sets what a repo's head needs besides a passed pipeline run to be
// released (repoRef: the repo's id, sid or name among the project's repos). The project's
// release is tried again at once: a gate turned off may let a held head go.
func (s *Service) SetReleaseGate(ctx context.Context, projectRef, repoRef string, externalChecks bool, person string) (ReleaseGate, error) {
	p, err := s.projects.FindProject(ctx, strings.TrimSpace(projectRef))
	if err != nil {
		return ReleaseGate{}, err
	}
	repos, err := s.projects.Repos(ctx, p.ID)
	if err != nil {
		return ReleaseGate{}, err
	}
	repoRef = strings.TrimSpace(repoRef)
	i := slices.IndexFunc(repos, func(r Repo) bool { return r.ID == repoRef || strings.EqualFold(r.Name, repoRef) })
	if i < 0 {
		return ReleaseGate{}, fmt.Errorf("%w: project %s has no repo %q", ErrNotFound, p.Name, repoRef)
	}
	g := ReleaseGate{ProjectID: p.ID, RepoID: repos[i].ID, Repo: repos[i].Name, ExternalChecks: externalChecks, UpdatedBy: person,
		UpdatedAt: time.Now().UTC()}
	if err := s.store.PutReleaseGate(ctx, g); err != nil {
		return ReleaseGate{}, err
	}
	if _, err := s.buildRelease(ctx, p.ID); err != nil && !errors.Is(err, errNoRelease) {
		s.logger.Warn("build a release after a gate changed failed", "project", p.Name, "err", err)
	}
	return g, nil
}

// RecheckExternal asks again for the external CI of every head the release gate holds
// and builds each project's release once its heads may go.
func (s *Service) RecheckExternal(ctx context.Context) error {
	projects, err := s.store.GatedProjects(ctx)
	if err != nil {
		return err
	}
	for _, id := range projects {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.buildRelease(ctx, id); err != nil && !errors.Is(err, errNoRelease) {
			s.logger.Warn("build a release held by its gate failed", "project_id", id, "err", err)
		}
	}
	return nil
}

// ExternalInterval is how often the release gate asks again for held heads' external CI.
const ExternalInterval = time.Minute

// WatchExternal runs RecheckExternal every interval (ExternalInterval when 0) until ctx
// ends. Polling only: no forge calls the hub.
func (s *Service) WatchExternal(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = ExternalInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.RecheckExternal(ctx); err != nil && ctx.Err() == nil {
				s.logger.Warn("recheck external CI failed", "err", err)
			}
		}
	}
}

// oneLine joins a multi-line message.
func oneLine(s string) string {
	return cmp.Or(strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", "; ")), " "), s)
}
