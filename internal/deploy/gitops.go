package deploy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy/gitops"
	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// GitOps environments (docs/design/gitops.md). Instead of sending deploy.apply to
// machines, a deploy commits the release's image digests into a manifests repo that
// Argo CD or Flux applies to a cluster: the hub clones the repo's branch, edits the files
// the environment's rules name, commits (the message carries the release, its commits
// and who approved it) and pushes, fast-forward only. Syre has no cluster client: the
// deploy is applied once the commit is pushed, or, with Argo CD configured, once Argo CD
// reports the application synced to that commit and healthy; a degraded application,
// or one that is not healthy in time, is rolled back by committing the previous
// release's digests. Asking for a rollback is a deploy of the previous release, so it
// commits that release's digests too.

// Deployer is how an environment's deploys reach where it runs.
type Deployer string

const (
	// DeployerSyred: each target machine's syred applies the release (dispatch.go).
	DeployerSyred Deployer = "syred"
	// DeployerGitOps: the hub commits the release's image digests to a manifests repo.
	DeployerGitOps Deployer = "gitops"
)

// Valid reports whether d is a deployer.
func (d Deployer) Valid() bool {
	switch d {
	case DeployerSyred, DeployerGitOps:
		return true
	}
	return false
}

// GitOps is a gitops environment's manifests repo and how a release is written into it.
type GitOps struct {
	// RepoID is a repo of the project (hosted by Syre, or with an external remote; Repo is
	// its name), or URL an external git URL (http or https) the hub reads and writes with
	// the forge token it stores for the URL's host. Exactly one is set. On input, Repo
	// names the repo (id, sid or name).
	RepoID string `json:"repo_id,omitempty"`
	Repo   string `json:"repo,omitempty"`
	URL    string `json:"url,omitempty"`
	// Branch is the branch Argo CD or Flux follows.
	Branch string `json:"branch"`
	// Path is the directory the edits' files are in ("" the repo's root).
	Path  string       `json:"path,omitempty"`
	Edits []GitOpsEdit `json:"edits"`
	// ArgoCD, when set, is asked whether the application synced the commit and is
	// healthy; without it a deploy is applied once its commit is pushed (Flux).
	ArgoCD *ArgoCD `json:"argocd,omitzero"`
}

// GitOpsEdit writes one image service's digest into one file (gitops.Edit).
type GitOpsEdit struct {
	Rule gitops.Kind `json:"rule"`
	// Service is the release's image service whose image this pins.
	Service string `json:"service"`
	// File is relative to the environment's Path (the kustomize rule's default:
	// kustomization.yaml).
	File string `json:"file,omitempty"`
	// Key is the yaml rule's key path; Name the kustomize rule's images: entry (default:
	// Repository).
	Key  string `json:"key,omitempty"`
	Name string `json:"name,omitempty"`
	// Repository is where the cluster pulls the image (written with its digest). An
	// external image defaults to its own repository; a pipeline image needs one: the
	// hub's registry's address, or an external repository the hub pushes it to.
	Repository string `json:"repository,omitempty"`
}

// ArgoCD is the Argo CD application a gitops environment's commits feed.
type ArgoCD struct {
	URL         string `json:"url"`
	Application string `json:"application"`
	// SecretSet is the environment's secret set holding ARGOCD_AUTH_TOKEN (ArgoTokenKey).
	SecretSet string `json:"secret_set"`
	// TimeoutMS is how long the application has to be synced and healthy at the commit
	// (0: DefaultArgoTimeout).
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
}

// ArgoTokenKey is the key of an Argo CD environment's secret set that holds its API
// token (the name Argo CD's own CLI reads).
const ArgoTokenKey = "ARGOCD_AUTH_TOKEN"

// DefaultArgoTimeout is how long Argo CD has to report a gitops deploy's commit synced
// and healthy.
const DefaultArgoTimeout = 10 * time.Minute

// Timeout is how long the application has.
func (a ArgoCD) Timeout() time.Duration {
	if a.TimeoutMS <= 0 {
		return DefaultArgoTimeout
	}
	return time.Duration(a.TimeoutMS) * time.Millisecond
}

// GitOpsApply is what a gitops deploy did in its manifests repo.
type GitOpsApply struct {
	// Commit is the commit that pins the release (the branch's head when the manifests
	// pinned it already: Unchanged); Files the files it changed.
	Commit    string     `json:"commit,omitempty"`
	Unchanged bool       `json:"unchanged,omitzero"`
	Files     []string   `json:"files,omitempty"`
	PushedAt  *time.Time `json:"pushed_at,omitzero"`
	// Attempts counts the tries that failed (a clone or push the remote refused); NextAt
	// is when the next is; Error the last one's error.
	Attempts int        `json:"attempts,omitzero"`
	NextAt   *time.Time `json:"next_at,omitzero"`
	Error    string     `json:"error,omitempty"`
	// Argo is Argo CD's last answer about the application, at CheckedAt.
	Argo      *gitops.AppStatus `json:"argo,omitzero"`
	CheckedAt *time.Time        `json:"checked_at,omitzero"`
	// RollbackCommit is the commit that put the previous release's digests back.
	RollbackCommit string `json:"rollback_commit,omitempty"`
}

// ManifestRepos reads and writes a gitops environment's manifests repo for the hub (the
// composition root: the git host for a repo Syre hosts, the stored forge token for an
// external one).
type ManifestRepos interface {
	// Clone clones g's branch into dir (absent).
	Clone(ctx context.Context, projectID string, g GitOps, dir string) error
	// Push pushes dir's HEAD to g's branch, a fast-forward only (an error wrapping
	// ErrConflict when the branch moved on), as by (who approved the deploy, or Syre).
	Push(ctx context.Context, projectID string, g GitOps, dir, by string) error
}

// Bounds of a gitops environment.
const (
	maxGitOpsEdits = 32
	// gitOpsAttempts is how many failed clones or pushes end a deploy failed.
	gitOpsAttempts = 5
	// GitOpsPoll is how often the runner looks at gitops deploys that wait (on Argo CD,
	// or for their next try).
	GitOpsPoll = 10 * time.Second
	// gitOpsTimeout bounds one clone, edit, commit and push.
	gitOpsTimeout = 5 * time.Minute
)

var (
	branchRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	repositoryRe = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-]+[a-z0-9]+)*)*$`)
	argoAppRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// checkGitOps validates a gitops environment's configuration and resolves its repo in the
// project.
func (s *Service) checkGitOps(ctx context.Context, projectID string, g *GitOps) error {
	if g == nil {
		return fmt.Errorf("%w: a gitops environment names its manifests repo, branch and edits (gitops)", ErrInvalid)
	}
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: gitops: "+format, append([]any{ErrInvalid}, args...)...))
	}
	g.Repo, g.URL, g.Branch, g.Path = strings.TrimSpace(g.Repo), strings.TrimSpace(g.URL), strings.TrimSpace(g.Branch), strings.Trim(strings.TrimSpace(g.Path), "/")
	ref := cmp.Or(g.RepoID, g.Repo)
	switch {
	case ref != "" && g.URL != "":
		bad("name the manifests repo by repo or by url, not both")
	case ref != "":
		repos, err := s.projects.Repos(ctx, projectID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(repos, func(r Repo) bool { return r.ID == ref || strings.EqualFold(r.Name, ref) })
		if i < 0 {
			bad("the project has no repo %q", ref)
		} else {
			g.RepoID, g.Repo = repos[i].ID, repos[i].Name
		}
	case g.URL != "":
		u, err := url.Parse(g.URL)
		switch {
		case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "":
			bad("url %q is not an http(s) git URL", g.URL)
		case u.User != nil:
			bad("url carries a credential; the hub uses the forge token it stores for %s", u.Host)
		}
	default:
		bad("repo (a repo of the project) or url (an external git URL) is required")
	}
	if !branchRe.MatchString(g.Branch) || strings.Contains(g.Branch, "..") || strings.HasSuffix(g.Branch, ".lock") {
		bad("branch %q is not a branch name", g.Branch)
	}
	if g.Path != "" {
		if why := gitops.CheckFile(g.Path); why != "" {
			bad("path %q %s", g.Path, why)
		}
	}
	if len(g.Edits) == 0 || len(g.Edits) > maxGitOpsEdits {
		bad("between 1 and %d edits say where the release's images go", maxGitOpsEdits)
	}
	for i := range g.Edits {
		ed := &g.Edits[i]
		where := fmt.Sprintf("edit %d", i+1)
		ed.Service, ed.File, ed.Key, ed.Name, ed.Repository = strings.TrimSpace(ed.Service), strings.TrimSpace(ed.File),
			strings.TrimSpace(ed.Key), strings.TrimSpace(ed.Name), strings.TrimSpace(ed.Repository)
		if !spec.ValidName(ed.Service) {
			bad("%s: service %q is not a service name of the deploy file", where, ed.Service)
		}
		switch ed.Rule {
		case gitops.KindKustomize:
			ed.File = cmp.Or(ed.File, gitops.DefaultKustomization)
			if ed.Key != "" {
				bad("%s: key is the yaml rule's; the kustomize rule names its images: entry (name)", where)
			}
		case gitops.KindYAML:
			if err := gitops.CheckKey(ed.Key); err != nil {
				bad("%s: key: %s", where, strings.TrimPrefix(err.Error(), gitops.ErrInvalid.Error()+": "))
			}
			if ed.Name != "" {
				bad("%s: name is the kustomize rule's", where)
			}
		default:
			bad("%s: rule %q is not %s or %s", where, ed.Rule, gitops.KindKustomize, gitops.KindYAML)
		}
		if why := gitops.CheckFile(ed.File); why != "" {
			bad("%s: file %q %s", where, ed.File, why)
		}
		if ed.Repository != "" && !repositoryRe.MatchString(ed.Repository) {
			bad("%s: repository %q is not an image repository (ghcr.io/acme/api: no tag, no digest)", where, ed.Repository)
		}
	}
	if a := g.ArgoCD; a != nil {
		a.URL, a.Application, a.SecretSet = strings.TrimSpace(a.URL), strings.TrimSpace(a.Application), strings.TrimSpace(a.SecretSet)
		if u, err := url.Parse(a.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			bad("argocd: url %q is not an http(s) URL", a.URL)
		}
		if !argoAppRe.MatchString(a.Application) {
			bad("argocd: application %q is not an Argo CD application name", a.Application)
		}
		if !spec.ValidName(a.SecretSet) {
			bad("argocd: secret_set names the environment's secret set holding %s", ArgoTokenKey)
		}
		if a.TimeoutMS != 0 && (a.TimeoutMS < time.Minute.Milliseconds() || a.TimeoutMS > (2*time.Hour).Milliseconds()) {
			bad("argocd: timeout_ms is between one minute and two hours")
		}
	}
	return errors.Join(errs...)
}

// --- the apply seam -----------------------------------------------------------------

// Applier is how a queued deploy reaches the place its environment runs: the seam
// between the domain's deploys and what applies them. It has two real implementations
// (decision 2): syred on each target machine (dispatch.go) and a gitops commit on the hub.
type Applier interface {
	// Targets are the machines a deploy of e is queued with (none for gitops).
	Targets(e Environment) []string
	// Refusal says why rel cannot be applied this way ("" when it can): a service of a
	// kind it does not deploy.
	Refusal(rel Release) string
	// Queued starts d, queued just now in e (asked for with no approval, or approved).
	Queued(ctx context.Context, d Deploy, e Environment)
}

// applierOf is e's Applier.
func (s *Service) applierOf(e Environment) Applier {
	switch e.Deployer {
	case DeployerGitOps:
		return gitOpsApplier{s}
	case DeployerSyred:
	}
	return syredApplier{s}
}

// syredApplier applies a deploy on its environment's machines: each target is placed by
// the scheduler and its syred gets deploy.apply (dispatch.go).
type syredApplier struct{ s *Service }

func (a syredApplier) Targets(e Environment) []string { return e.Targets }

func (a syredApplier) Refusal(rel Release) string {
	for _, sv := range rel.Services {
		switch sv.Kind {
		case protocol.ServiceImage:
			return fmt.Sprintf("service %s is an image service: a gitops environment deploys it (its manifests run the image); syred deploys binary and compose services", sv.Name)
		case protocol.ServiceStatic:
			return fmt.Sprintf("service %s is a %s service, which syred does not deploy yet", sv.Name, sv.Kind)
		case protocol.ServiceBinary, protocol.ServiceCompose:
		}
	}
	return ""
}

func (a syredApplier) Queued(ctx context.Context, d Deploy, e Environment) {
	if len(e.Targets) == 0 {
		a.s.finish(ctx, d, Failed{Error: fmt.Sprintf("%s has no target machines; add one in Settings → Environments", e.Name)})
		return
	}
	a.s.broadcast(ctx, d.ID)
	a.s.fleet.Kick()
}

// gitOpsApplier applies a deploy by a commit to its environment's manifests repo, made by
// the hub's gitops runner (RunGitOps).
type gitOpsApplier struct{ s *Service }

func (a gitOpsApplier) Targets(Environment) []string { return nil }

func (a gitOpsApplier) Refusal(rel Release) string {
	for _, sv := range rel.Services {
		switch sv.Kind {
		case protocol.ServiceImage:
		case protocol.ServiceBinary, protocol.ServiceCompose, protocol.ServiceStatic:
			return fmt.Sprintf("service %s is a %s service: a gitops environment deploys image services only (kind = \"image\"), whose digests its manifests pin", sv.Name, sv.Kind)
		}
	}
	return ""
}

func (a gitOpsApplier) Queued(ctx context.Context, d Deploy, _ Environment) {
	a.s.broadcast(ctx, d.ID)
	a.s.kickGitOps()
}

// --- the runner -----------------------------------------------------------------------

// kickGitOps asks the gitops runner for a pass soon.
func (s *Service) kickGitOps() {
	select {
	case s.gitopsKick <- struct{}{}:
	default:
	}
}

// RunGitOps applies gitops environments' deploys until ctx ends: at start (a deploy the
// hub stopped in the middle of goes on), when one is queued, and every GitOpsPoll.
func (s *Service) RunGitOps(ctx context.Context) {
	t := time.NewTicker(GitOpsPoll)
	defer t.Stop()
	for {
		s.StepGitOps(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.gitopsKick:
		}
	}
}

// StepGitOps moves every gitops deploy that has not ended on as far as it can now,
// oldest first, one per environment at a time.
func (s *Service) StepGitOps(ctx context.Context) {
	live, err := s.store.ListDeploys(ctx, DeployFilter{States: []protocol.DeployState{protocol.DeployQueued, protocol.DeployApplying, protocol.DeployHealthCheck}})
	if err != nil {
		s.logger.Warn("list gitops deploys failed", "err", err)
		return
	}
	slices.SortFunc(live, func(a, b Deploy) int { return a.CreatedAt.Compare(b.CreatedAt) })
	envs := map[string]Environment{}
	busy := map[string]string{}
	for _, d := range live {
		if d.State != protocol.DeployQueued {
			busy[d.EnvironmentID] = cmp.Or(busy[d.EnvironmentID], d.ID)
		}
	}
	for _, d := range live {
		if ctx.Err() != nil {
			return
		}
		e, ok := envs[d.EnvironmentID]
		if !ok {
			if e, err = s.store.GetEnvironment(ctx, d.EnvironmentID); err != nil {
				continue
			}
			envs[e.ID] = e
		}
		if e.Deployer != DeployerGitOps {
			continue
		}
		if other, ok := busy[e.ID]; ok && other != d.ID {
			continue
		}
		busy[e.ID] = d.ID
		s.advanceGitOps(ctx, d, e)
	}
}

// advanceGitOps moves one gitops deploy on: start it, commit and push the release, and
// with Argo CD wait for the application to be healthy at that commit.
func (s *Service) advanceGitOps(ctx context.Context, d Deploy, e Environment) {
	now := time.Now().UTC()
	if e.GitOps == nil {
		s.finish(ctx, d, Failed{Error: e.Name + " is a gitops environment without its manifests repo (Settings → Environments)"})
		return
	}
	if d.State == protocol.DeployQueued {
		prev, err := s.CurrentRelease(ctx, e.ID)
		if err == nil {
			err = s.store.StartDeploy(ctx, d.ID, prev, now)
		}
		if err != nil {
			s.logger.Warn("start a gitops deploy failed", "deploy", d.SID, "err", err)
			return
		}
		if d, err = s.store.GetDeploy(ctx, d.ID); err != nil || d.State != protocol.DeployApplying {
			return // canceled meanwhile
		}
		s.broadcast(ctx, d.ID)
	}
	g := GitOpsApply{}
	if d.GitOps != nil {
		g = *d.GitOps
	}
	if d.State == protocol.DeployApplying {
		if g.NextAt != nil && now.Before(*g.NextAt) {
			return
		}
		rel, err := s.store.GetRelease(ctx, d.ReleaseID)
		if err != nil {
			return
		}
		res, err := s.commitRelease(ctx, d, e, rel)
		if err != nil {
			g.Attempts++
			g.Error = oneLine(err.Error())
			if errors.Is(err, gitops.ErrInvalid) || errors.Is(err, ErrInvalid) || g.Attempts >= gitOpsAttempts {
				s.saveGitOps(ctx, d, g)
				s.finish(ctx, d, Failed{Error: "the manifests repo was not changed: " + g.Error})
				return
			}
			next := now.Add(time.Duration(g.Attempts) * 30 * time.Second)
			g.NextAt = &next
			s.saveGitOps(ctx, d, g)
			s.logger.Warn("gitops commit failed; tried again later", "deploy", d.SID, "attempt", g.Attempts, "err", err)
			return
		}
		g.Commit, g.Unchanged, g.Files, g.PushedAt, g.NextAt, g.Error = res.commit, res.unchanged, res.files, &now, nil, ""
		s.saveGitOps(ctx, d, g)
		s.logger.Info("gitops commit pushed", "deploy", d.SID, "env", e.Name, "commit", res.commit, "unchanged", res.unchanged)
		if e.GitOps.ArgoCD == nil {
			s.finish(ctx, d, Succeeded{})
			return
		}
		if err := s.store.SetDeployState(ctx, d.ID, protocol.DeployHealthCheck); err != nil {
			s.logger.Warn("record a gitops deploy's state failed", "deploy", d.SID, "err", err)
			return
		}
		d.State = protocol.DeployHealthCheck
		s.broadcast(ctx, d.ID)
	}
	if d.State == protocol.DeployHealthCheck {
		s.checkArgo(ctx, d, e, g, now)
	}
}

// checkArgo asks Argo CD about a gitops deploy's commit: healthy ends it succeeded,
// degraded (or not healthy in time) rolls it back.
func (s *Service) checkArgo(ctx context.Context, d Deploy, e Environment, g GitOpsApply, now time.Time) {
	a := e.GitOps.ArgoCD
	if a == nil {
		s.finish(ctx, d, Succeeded{})
		return
	}
	pushed := now
	if g.PushedAt != nil {
		pushed = *g.PushedAt
	}
	token, err := s.argoToken(ctx, e)
	var st gitops.AppStatus
	if err == nil {
		// Argo CD compares with git every few minutes; until it has the commit, ask it now.
		refresh := g.Argo == nil || g.Argo.Revision != g.Commit
		st, err = gitops.ArgoCD{URL: a.URL, Token: token, HTTP: s.http}.Application(ctx, a.Application, refresh)
	}
	g.CheckedAt = &now
	if err != nil {
		g.Error = oneLine(err.Error())
	} else {
		g.Argo, g.Error = &st, ""
	}
	s.saveGitOps(ctx, d, g)
	verdict := gitops.VerdictWaiting
	if err == nil {
		verdict = st.Judge(g.Commit)
	}
	switch verdict {
	case gitops.VerdictHealthy:
		s.finish(ctx, d, Succeeded{})
	case gitops.VerdictDegraded:
		why := fmt.Sprintf("Argo CD reports %s degraded at %s", a.Application, short(g.Commit))
		if st.Message != "" {
			why += ": " + oneLine(st.Message)
		}
		s.rollbackGitOps(ctx, d, e, g, why)
	case gitops.VerdictWaiting:
		if now.Sub(pushed) < a.Timeout() {
			return
		}
		why := fmt.Sprintf("Argo CD did not report %s synced and healthy at %s within %s", a.Application, short(g.Commit), a.Timeout())
		switch {
		case err != nil:
			why += " (" + g.Error + ")"
		case g.Argo != nil:
			why += fmt.Sprintf(" (sync %s at %s, health %s)", st.Sync, short(st.Revision), st.Health)
		}
		s.rollbackGitOps(ctx, d, e, g, why)
	}
}

// argoToken is the Argo CD API token in the environment's secret set.
func (s *Service) argoToken(ctx context.Context, e Environment) (string, error) {
	set, err := s.store.GetSecretSet(ctx, e.ID, e.GitOps.ArgoCD.SecretSet)
	if err != nil {
		return "", fmt.Errorf("%s has no secret set %s with %s", e.Name, e.GitOps.ArgoCD.SecretSet, ArgoTokenKey)
	}
	m, err := s.openSet(set)
	if err != nil {
		return "", err
	}
	tok := m[ArgoTokenKey]
	if tok == "" {
		return "", fmt.Errorf("secret set %s of %s has no %s", set.Name, e.Name, ArgoTokenKey)
	}
	return tok, nil
}

// rollbackGitOps puts the previous release's digests back with a commit and ends the
// deploy rolled back (failed, when that commit cannot be made: the manifests still pin
// the release).
func (s *Service) rollbackGitOps(ctx context.Context, d Deploy, e Environment, g GitOpsApply, why string) {
	res, err := s.commitRollback(ctx, d, e, g, why)
	if err != nil {
		s.finish(ctx, d, Failed{Error: why + "; putting the previous release back failed, so the manifests still pin this release: " + oneLine(err.Error())})
		return
	}
	g.RollbackCommit = res.commit
	s.saveGitOps(ctx, d, g)
	s.finish(ctx, d, RolledBack{Reason: why + "; the manifests pin the previous release again (" + short(res.commit) + ")"})
}

func (s *Service) saveGitOps(ctx context.Context, d Deploy, g GitOpsApply) {
	if err := s.store.SetDeployGitOps(ctx, d.ID, g); err != nil {
		s.logger.Warn("record a gitops deploy failed", "deploy", d.SID, "err", err)
		return
	}
	s.broadcast(ctx, d.ID)
}

// --- commits --------------------------------------------------------------------------

// committed is a commit the runner made (or found made).
type committed struct {
	commit    string
	files     []string
	unchanged bool
}

// gitOpsEdits are the edits that pin rel's images as e's rules say.
func gitOpsEdits(g GitOps, rel Release) ([]gitops.Edit, error) {
	images := map[string]protocol.DeployImage{}
	for _, sv := range rel.Services {
		if sv.Kind == protocol.ServiceImage && len(sv.Images) == 1 {
			images[sv.Name] = sv.Images[0]
		}
	}
	out := make([]gitops.Edit, 0, len(g.Edits))
	for i, ed := range g.Edits {
		im, ok := images[ed.Service]
		if !ok {
			return nil, fmt.Errorf("%w: edit %d pins service %s, which release %s has no image service of", ErrInvalid, i+1, ed.Service, rel.SID)
		}
		repo := ed.Repository
		if repo == "" {
			if !im.External {
				return nil, fmt.Errorf("%w: edit %d (service %s): the image is the pipeline's, so the edit says where the cluster pulls it (repository: the hub's registry address, or a repository the hub pushes it to)", ErrInvalid, i+1, ed.Service)
			}
			repo, _, _ = strings.Cut(im.Reference, "@")
		}
		name := ed.Name
		if ed.Rule == gitops.KindKustomize && name == "" {
			name = repo
		}
		out = append(out, gitops.Edit{Kind: ed.Rule, File: path.Join(g.Path, ed.File), Key: ed.Key, Name: name, Repository: repo, Digest: im.Digest})
	}
	return out, nil
}

// trailer lines in the runner's commits name the deploy, so a commit pushed just before
// the hub stopped is found instead of made twice.
const (
	trailerDeploy   = "Syre-Deploy: "
	trailerRollback = "Syre-Rollback: "
)

// commitRelease writes d's release into e's manifests repo and pushes it.
func (s *Service) commitRelease(ctx context.Context, d Deploy, e Environment, rel Release) (committed, error) {
	edits, err := gitOpsEdits(*e.GitOps, rel)
	if err != nil {
		return committed{}, err
	}
	msg := s.releaseMessage(ctx, d, e, rel, edits)
	return s.gitOpsCommit(ctx, d, e, trailerDeploy+d.SID, msg, func(repo string) ([]string, error) {
		return gitops.Apply(repo, edits)
	})
}

// commitRollback puts back what d's commit replaced: the previous release's digests, or,
// with no previous release, the files as they were before the commit.
func (s *Service) commitRollback(ctx context.Context, d Deploy, e Environment, g GitOpsApply, why string) (committed, error) {
	var prev Release
	if d.PreviousReleaseID != "" {
		var err error
		if prev, err = s.store.GetRelease(ctx, d.PreviousReleaseID); err != nil {
			return committed{}, err
		}
	}
	proj := d.ProjectID
	if p, err := s.projects.Project(ctx, d.ProjectID); err == nil {
		proj = p.Name
	}
	var b strings.Builder
	if prev.ID != "" {
		fmt.Fprintf(&b, "Roll back %s in %s to release %s\n\n", proj, e.Name, prev.SID)
	} else {
		fmt.Fprintf(&b, "Roll back %s in %s to before release %s\n\n", proj, e.Name, releaseSID(ctx, s, d.ReleaseID))
	}
	fmt.Fprintf(&b, "%s.\nDeploy %s of release %s is rolled back.\n\n%s%s\n", why, d.SID, releaseSID(ctx, s, d.ReleaseID), trailerRollback, d.SID)
	return s.gitOpsCommit(ctx, d, e, trailerRollback+d.SID, b.String(), func(repo string) ([]string, error) {
		if prev.ID != "" {
			edits, err := gitOpsEdits(*e.GitOps, prev)
			if err != nil {
				return nil, err
			}
			return gitops.Apply(repo, edits)
		}
		return restoreFiles(ctx, repo, g)
	})
}

func releaseSID(ctx context.Context, s *Service, id string) string {
	if r, err := s.store.GetRelease(ctx, id); err == nil {
		return r.SID
	}
	return id
}

// restoreFiles puts g's files back as they were before g's commit (the deploy's release
// was the first: there is no previous release to pin).
func restoreFiles(ctx context.Context, repo string, g GitOpsApply) ([]string, error) {
	if g.Unchanged || g.Commit == "" {
		return nil, nil
	}
	var changed []string
	for _, f := range g.Files {
		if _, err := git(ctx, repo, "checkout", g.Commit+"^", "--", f); err != nil {
			return changed, err
		}
		changed = append(changed, f)
	}
	return changed, nil
}

// releaseMessage is the commit message of a release's commit: the release, the deploy,
// who asked and who approved, each repo's commit and each image as written.
func (s *Service) releaseMessage(ctx context.Context, d Deploy, e Environment, rel Release, edits []gitops.Edit) string {
	proj := d.ProjectID
	if p, err := s.projects.Project(ctx, d.ProjectID); err == nil {
		proj = p.Name
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Deploy release %s of %s to %s\n\n", rel.SID, proj, e.Name)
	fmt.Fprintf(&b, "Deploy %s (%s), asked for by %s.\n", d.SID, d.Trigger, cmp.Or(d.Requester, RequesterSyre))
	if d.Approver != "" {
		fmt.Fprintf(&b, "Approved by %s.\n", d.Approver)
	} else {
		fmt.Fprintf(&b, "Not approved by anyone: %s does not require approval.\n", e.Name)
	}
	b.WriteString("\nCommits:\n")
	for _, r := range rel.Repos {
		fmt.Fprintf(&b, "  %s %s (pipeline run %s)\n", r.Repo, r.SHA, r.RunSID)
	}
	b.WriteString("\nImages:\n")
	seen := map[string]bool{}
	for _, ed := range edits {
		if v := ed.Value(); !seen[v] {
			seen[v] = true
			fmt.Fprintf(&b, "  %s\n", v)
		}
	}
	fmt.Fprintf(&b, "\n%s%s\nSyre-Release: %s\n", trailerDeploy, d.SID, rel.SID)
	return b.String()
}

// gitOpsCommit clones e's manifests repo, makes the change edit describes in it and
// pushes it as one commit with message, unless a commit carrying trailer is on the
// branch already (pushed before the hub stopped). A push the branch refused because it
// moved on is made again on a fresh clone.
func (s *Service) gitOpsCommit(ctx context.Context, d Deploy, e Environment, trailer, message string, edit func(repo string) ([]string, error)) (committed, error) {
	if s.manifests == nil {
		return committed{}, errors.New("this hub cannot write manifests repos")
	}
	ctx, cancel := context.WithTimeout(ctx, gitOpsTimeout)
	defer cancel()
	base := s.workDir
	if base != "" {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return committed{}, err
		}
	}
	work, err := os.MkdirTemp(base, "gitops-"+d.SID+"-*")
	if err != nil {
		return committed{}, err
	}
	defer func() { _ = os.RemoveAll(work) }() // a work clone; nothing in it is kept
	by := cmp.Or(d.Approver, RequesterSyre)
	var last error
	for attempt := range 3 {
		repo := filepath.Join(work, fmt.Sprintf("repo-%d", attempt))
		if err := s.manifests.Clone(ctx, d.ProjectID, *e.GitOps, repo); err != nil {
			return committed{}, fmt.Errorf("clone the manifests repo: %w", err)
		}
		if sha, err := findTrailer(ctx, repo, trailer); err != nil {
			return committed{}, err
		} else if sha != "" {
			files, _ := changedFiles(ctx, repo, sha) //nolint:errcheck // the commit is the answer; its file list only decorates it
			return committed{commit: sha, files: files}, nil
		}
		files, err := edit(repo)
		if err != nil {
			return committed{}, err
		}
		if len(files) == 0 {
			head, err := git(ctx, repo, "rev-parse", "HEAD")
			return committed{commit: head, unchanged: true}, err
		}
		if _, err := git(ctx, repo, append([]string{"add", "--"}, files...)...); err != nil {
			return committed{}, err
		}
		if _, err := gitIn(ctx, repo, message, "-c", "user.name=Syre", "-c", "user.email=syre@syre.invalid", "commit", "--quiet", "--no-verify", "-F", "-"); err != nil {
			return committed{}, err
		}
		head, err := git(ctx, repo, "rev-parse", "HEAD")
		if err != nil {
			return committed{}, err
		}
		err = s.manifests.Push(ctx, d.ProjectID, *e.GitOps, repo, by)
		if errors.Is(err, ErrConflict) {
			last = err
			continue
		}
		if err != nil {
			return committed{}, fmt.Errorf("push to the manifests repo: %w", err)
		}
		return committed{commit: head, files: files}, nil
	}
	return committed{}, fmt.Errorf("push to the manifests repo: the branch kept moving: %w", last)
}

// findTrailer is the newest of the branch's last 50 commits whose message has the line
// trailer ("" none).
func findTrailer(ctx context.Context, repo, trailer string) (string, error) {
	out, err := git(ctx, repo, "log", "-n", "50", "--format=%H%x00%B%x1e")
	if err != nil {
		return "", err
	}
	for rec := range strings.SplitSeq(out, "\x1e") {
		sha, body, ok := strings.Cut(strings.TrimSpace(rec), "\x00")
		if !ok {
			continue
		}
		for line := range strings.SplitSeq(body, "\n") {
			if strings.TrimSpace(line) == trailer {
				return sha, nil
			}
		}
	}
	return "", nil
}

func changedFiles(ctx context.Context, repo, sha string) ([]string, error) {
	out, err := git(ctx, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", sha)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitIn(ctx, dir, "", args...)
}

// gitIn runs git in dir with stdin (none for "").
func gitIn(ctx context.Context, dir, stdin string, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
