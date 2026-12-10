package deploy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/decision"
	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
)

// Project is a project as the domain needs it. Projects belong to the hub's legacy core;
// Projects adapts them.
type Project struct {
	ID   string
	Name string
}

// Repo is a repo bound to a project.
type Repo struct {
	ID   string
	Name string
}

// Projects is what the domain needs of the legacy core's projects and repos. Errors wrap
// ErrNotFound for what does not exist.
type Projects interface {
	Project(ctx context.Context, id string) (Project, error)
	// FindProject finds a project by id, sid or name.
	FindProject(ctx context.Context, ref string) (Project, error)
	// Repos are the repos bound to a project.
	Repos(ctx context.Context, projectID string) ([]Repo, error)
}

// Machine is a machine as targets need it: its role and whether its policy allows deploy
// work (protocol.WorkDeploy).
type Machine struct {
	ID           string
	Name         string
	Role         string
	AllowsDeploy bool
}

// Machines finds machines (the legacy core's fleet). Errors wrap ErrNotFound.
type Machines interface {
	// Machine finds a machine by id, sid or name.
	Machine(ctx context.Context, ref string) (Machine, error)
}

// Artifacts finds the artifact (or, for a compose service, the image) a deploy file
// names: the pipeline domain's Service. Errors wrap pipeline.ErrNotFound when there is
// none.
type Artifacts interface {
	FindArtifact(ctx context.Context, repoID, sha, name string) (pipeline.Artifact, error)
	FindImage(ctx context.Context, repoID, sha, name string) (pipeline.Image, error)
}

// ExternalChecks reads a commit's external CI: the repo's forge's combined checks
// (forge.Client.CommitChecks, adapted in the composition root). An error says why the
// forge cannot be asked (the repo has no external remote, no credential).
type ExternalChecks interface {
	CommitChecks(ctx context.Context, repoID, sha string) (ExternalCheck, error)
}

// Sealer seals a secret set's values at rest, bound to the set's id (the hub's secret
// key, internal/secrets).
type Sealer interface {
	Seal(setID, plaintext string) (string, error)
	Open(setID, sealed string) (string, error)
}

// Audit records what a person did (an approval) in the hub's audit log.
type Audit interface {
	Record(ctx context.Context, action, message string, meta map[string]any)
}

// Updates tells browsers about the domain's records (a fleet.update of kind "deploy").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// Deps is what a Service is built from.
type Deps struct {
	Store     Store
	Projects  Projects
	Machines  Machines
	Artifacts Artifacts
	// Checks reads external CI for the release gate (nil: a gate that asks holds its
	// head, saying the hub cannot read external CI).
	Checks ExternalChecks
	// Registries mints the credentials targets pull external images with (nil: a
	// target's request is refused).
	Registries Registries
	Fleet      fleet.Dispatcher
	// Manifests reads and writes gitops environments' manifests repos (nil: a gitops
	// deploy fails); WorkDir holds their clones while a commit is made ("": the system's
	// temporary directory); HTTP asks Argo CD (nil: a client with a timeout).
	Manifests ManifestRepos
	WorkDir   string
	HTTP      *http.Client
	// Secrets seals secret sets (nil: the hub has no secret key; secret sets refuse).
	Secrets Sealer
	Audit   Audit
	Updates Updates
	// Events is kicked after a change put an event in the outbox.
	Events *events.Bus
	// Background runs the answers to targets' credential requests (minting asks other
	// services) on the hub's lifetime: the hub's shutdown cancels them and waits for them.
	Background Background
	Logger     *slog.Logger
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the deploy domain's contract: the REST handler (deployhttp), the
// controller's MCP actions, inspect and pulse, and other domains call these methods only.
type Service struct {
	store      Store
	projects   Projects
	machines   Machines
	artifacts  Artifacts
	checks     ExternalChecks
	registries Registries
	fleet      fleet.Dispatcher
	manifests  ManifestRepos
	workDir    string
	http       *http.Client
	secrets    Sealer
	audit      Audit
	updates    Updates
	bus        *events.Bus
	bg         Background
	logger     *slog.Logger

	// mu serializes changes to a deploy's state (two targets' results arriving at once).
	mu sync.Mutex
	// active are the deploys each machine applies (from its hello, or sent since).
	amu    sync.Mutex
	active map[string]map[string]bool
	// gitopsKick asks the gitops runner for a pass.
	gitopsKick chan struct{}
}

// New builds the Service and attaches it to d.Fleet: its queue is placed in every
// scheduler pass, it handles deploy.status and deploy.result, and it watches machines
// link (the deploys they still apply) and catch up (the deploys they lost, the rollbacks
// they still owe).
func New(d Deps) *Service {
	s := &Service{store: d.Store, projects: d.Projects, machines: d.Machines, artifacts: d.Artifacts, checks: d.Checks, registries: d.Registries, fleet: d.Fleet,
		manifests: d.Manifests, workDir: d.WorkDir, http: d.HTTP,
		secrets: d.Secrets, audit: d.Audit, updates: d.Updates, bus: d.Events, bg: d.Background, logger: cmp.Or(d.Logger, slog.Default()),
		active: map[string]map[string]bool{}, gitopsKick: make(chan struct{}, 1)}
	d.Fleet.AddQueue(s)
	d.Fleet.Handle(protocol.MsgDeployStatus, s.onStatus)
	d.Fleet.Handle(protocol.MsgDeployResult, s.onResult)
	d.Fleet.Handle(protocol.MsgDeployCredential, s.onCredential)
	d.Fleet.Watch(ActiveKind, fleet.Watcher{Linked: s.linked, Current: s.current})
	return s
}

// ActiveKind keys the deploys a machine lists as still applying in worker.hello.
const ActiveKind = "deploy"

// kick tells the bus an event is in the outbox.
func (s *Service) kick() {
	if s.bus != nil {
		s.bus.Kick()
	}
}

// --- projects ---------------------------------------------------------------------

// FindProject resolves the project a request names (id, sid or name).
func (s *Service) FindProject(ctx context.Context, ref string) (Project, error) {
	return s.projects.FindProject(ctx, strings.TrimSpace(ref))
}

// --- environments -----------------------------------------------------------------

// EnvironmentInput creates or changes an environment. Nil fields are left as they are
// (on create: RequiresApproval follows the kind, Position goes last, Deployer is syred).
// GitOps replaces a gitops environment's configuration whole.
type EnvironmentInput struct {
	Name             *string          `json:"name"`
	Kind             *EnvironmentKind `json:"kind"`
	RequiresApproval *bool            `json:"requires_approval"`
	Position         *int             `json:"position"`
	Deployer         *Deployer        `json:"deployer"`
	GitOps           *GitOps          `json:"gitops"`
}

// applyDeployer sets e's deployer and gitops configuration from in.
func (s *Service) applyDeployer(ctx context.Context, e *Environment, in EnvironmentInput) error {
	if in.Deployer != nil {
		e.Deployer = Deployer(strings.TrimSpace(string(*in.Deployer)))
	}
	if in.GitOps != nil {
		g := *in.GitOps
		g.Edits = slices.Clone(g.Edits)
		if g.ArgoCD != nil {
			a := *g.ArgoCD
			g.ArgoCD = &a
		}
		g.RepoID = "" // named by Repo on input
		e.GitOps = &g
	}
	switch e.Deployer {
	case DeployerSyred:
		if in.GitOps != nil {
			return fmt.Errorf("%w: gitops is a gitops environment's; set deployer to %s", ErrInvalid, DeployerGitOps)
		}
		e.GitOps = nil
	case DeployerGitOps:
		if len(e.Targets) > 0 {
			return fmt.Errorf("%w: a gitops environment has no target machines; remove %s's first", ErrInvalid, e.Name)
		}
		return s.checkGitOps(ctx, e.ProjectID, e.GitOps)
	default:
		return fmt.Errorf("%w: deployer %q is not %s or %s", ErrInvalid, e.Deployer, DeployerSyred, DeployerGitOps)
	}
	return nil
}

// CreateEnvironment adds an environment to a project.
func (s *Service) CreateEnvironment(ctx context.Context, projectRef string, in EnvironmentInput) (Environment, error) {
	proj, err := s.FindProject(ctx, projectRef)
	if err != nil {
		return Environment{}, err
	}
	if in.Name == nil || in.Kind == nil {
		return Environment{}, fmt.Errorf("%w: an environment has a name and a kind (%s or %s)", ErrInvalid, KindStaging, KindProduction)
	}
	e := Environment{ProjectID: proj.ID, Name: strings.TrimSpace(*in.Name), Kind: EnvironmentKind(strings.TrimSpace(string(*in.Kind))),
		Deployer: DeployerSyred}
	e.RequiresApproval = e.Kind == KindProduction
	if in.RequiresApproval != nil {
		e.RequiresApproval = *in.RequiresApproval
	}
	envs, err := s.store.ListEnvironments(ctx, proj.ID)
	if err != nil {
		return Environment{}, err
	}
	e.Position = len(envs)
	for _, o := range envs {
		e.Position = max(e.Position, o.Position+1)
	}
	if in.Position != nil {
		e.Position = *in.Position
	}
	if err := validEnvironment(e); err != nil {
		return Environment{}, err
	}
	if err := s.applyDeployer(ctx, &e, in); err != nil {
		return Environment{}, err
	}
	e, err = s.store.CreateEnvironment(ctx, e)
	if err != nil {
		return Environment{}, err
	}
	s.logger.Info("environment created", "env", e.SID, "project", proj.Name, "name", e.Name, "kind", e.Kind)
	s.broadcastEnvironment(ctx, e)
	return e, nil
}

func validEnvironment(e Environment) error {
	var errs []error
	if !spec.ValidName(e.Name) {
		errs = append(errs, fmt.Errorf("%w: an environment's name is lower-case letters, digits, '-' and '_' (at most 63)", ErrInvalid))
	}
	if !e.Kind.Valid() {
		errs = append(errs, fmt.Errorf("%w: kind %q is not %s or %s", ErrInvalid, e.Kind, KindStaging, KindProduction))
	}
	if e.Position < 0 || e.Position > 1000 {
		errs = append(errs, fmt.Errorf("%w: position %d is outside 0..1000", ErrInvalid, e.Position))
	}
	return errors.Join(errs...)
}

// Environment returns an environment by id or sid, or by name within a project
// (projectRef may be "").
func (s *Service) Environment(ctx context.Context, projectRef, ref string) (Environment, error) {
	projectID := ""
	if strings.TrimSpace(projectRef) != "" {
		p, err := s.FindProject(ctx, projectRef)
		if err != nil {
			return Environment{}, err
		}
		projectID = p.ID
	}
	id, err := s.store.ResolveEnvironment(ctx, projectID, strings.TrimSpace(ref))
	if err != nil {
		return Environment{}, err
	}
	return s.store.GetEnvironment(ctx, id)
}

// Environments returns a project's environments in promotion order (every project's for
// projectID "").
func (s *Service) Environments(ctx context.Context, projectID string) ([]Environment, error) {
	return s.store.ListEnvironments(ctx, projectID)
}

// UpdateEnvironment changes an environment. Making it production is refused while one of
// its targets is not a serving machine.
func (s *Service) UpdateEnvironment(ctx context.Context, ref string, in EnvironmentInput) (Environment, error) {
	e, err := s.Environment(ctx, "", ref)
	if err != nil {
		return e, err
	}
	if in.Name != nil {
		e.Name = strings.TrimSpace(*in.Name)
	}
	if in.Kind != nil {
		e.Kind = EnvironmentKind(strings.TrimSpace(string(*in.Kind)))
	}
	if in.RequiresApproval != nil {
		e.RequiresApproval = *in.RequiresApproval
	}
	if in.Position != nil {
		e.Position = *in.Position
	}
	if err := validEnvironment(e); err != nil {
		return e, err
	}
	if err := s.applyDeployer(ctx, &e, in); err != nil {
		return e, err
	}
	if e.Kind == KindProduction {
		for _, id := range e.Targets {
			m, err := s.machines.Machine(ctx, id)
			if err != nil {
				continue
			}
			if why := productionRefusal(m); why != "" {
				return e, fmt.Errorf("%w: %s Remove it from %s first", ErrInvalid, why, e.Name)
			}
		}
	}
	if err := s.store.UpdateEnvironment(ctx, e); err != nil {
		return e, err
	}
	s.broadcastEnvironment(ctx, e)
	return s.store.GetEnvironment(ctx, e.ID)
}

// DeleteEnvironment deletes an environment with its secret sets and deploys.
func (s *Service) DeleteEnvironment(ctx context.Context, ref string) error {
	e, err := s.Environment(ctx, "", ref)
	if err != nil {
		return err
	}
	live, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, States: []protocol.DeployState{protocol.DeployApplying, protocol.DeployHealthCheck}})
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("%w: deploy %s is applying in %s; wait for it to end", ErrConflict, live[0].SID, e.Name)
	}
	if err := s.store.DeleteEnvironment(ctx, e.ID); err != nil {
		return err
	}
	s.logger.Info("environment deleted", "env", e.SID, "name", e.Name)
	if s.updates != nil {
		s.updates.Broadcast(protocol.FleetKindEnvironment, map[string]any{"id": e.ID, "project_id": e.ProjectID, "deleted": true})
	}
	return nil
}

// productionRefusal says why m cannot be a production target ("" when it can): it must
// have the serving role (a machine that runs agents or pipeline runs must not run
// production) and allow deploy work.
func productionRefusal(m Machine) string {
	if m.Role != protocol.MachineRoleServing {
		role := cmp.Or(m.Role, protocol.MachineRoleDedicated)
		return fmt.Sprintf("%s is a %s machine, and a production environment accepts only serving machines: a machine that runs agent sessions or pipeline runs must not run production, so nothing an agent does there can reach it. Give %s the serving role (its policy in Fleet), or add it to a staging environment.", m.Name, role, m.Name)
	}
	return ""
}

// AddTarget adds a machine (id, sid or name) to an environment. A production environment
// takes only serving machines; every target must allow deploy work.
func (s *Service) AddTarget(ctx context.Context, envRef, machineRef string) (Environment, error) {
	e, err := s.Environment(ctx, "", envRef)
	if err != nil {
		return e, err
	}
	if e.Deployer == DeployerGitOps {
		return e, fmt.Errorf("%w: %s is a gitops environment: its deploys are commits to its manifests repo, not applied on machines", ErrInvalid, e.Name)
	}
	m, err := s.machines.Machine(ctx, strings.TrimSpace(machineRef))
	if err != nil {
		return e, err
	}
	if e.Kind == KindProduction {
		if why := productionRefusal(m); why != "" {
			return e, fmt.Errorf("%w: %s", ErrInvalid, why)
		}
	}
	if !m.AllowsDeploy {
		return e, fmt.Errorf("%w: %s's policy does not allow deploy work; add deploy to its allowed work (its policy in Fleet) first", ErrInvalid, m.Name)
	}
	if err := s.store.AddTarget(ctx, e.ID, m.ID); err != nil {
		return e, err
	}
	s.logger.Info("environment target added", "env", e.SID, "name", e.Name, "machine", m.Name)
	e, err = s.store.GetEnvironment(ctx, e.ID)
	if err == nil {
		s.broadcastEnvironment(ctx, e)
	}
	return e, err
}

// RemoveTarget removes a machine from an environment.
func (s *Service) RemoveTarget(ctx context.Context, envRef, machineRef string) (Environment, error) {
	e, err := s.Environment(ctx, "", envRef)
	if err != nil {
		return e, err
	}
	id := strings.TrimSpace(machineRef)
	if m, err := s.machines.Machine(ctx, id); err == nil {
		id = m.ID
	}
	ok, err := s.store.RemoveTarget(ctx, e.ID, id)
	if err != nil {
		return e, err
	}
	if !ok {
		return e, fmt.Errorf("%w: %s is not a target of %s", ErrNotFound, machineRef, e.Name)
	}
	e, err = s.store.GetEnvironment(ctx, e.ID)
	if err == nil {
		s.broadcastEnvironment(ctx, e)
	}
	return e, err
}

// --- secret sets ------------------------------------------------------------------

// Bounds of a secret set.
const (
	maxSecretKeys     = 100
	maxSecretValue    = 64 << 10
	maxSecretSetBytes = 256 << 10
)

// secretKeyRe is a secret's key: an environment variable's name.
var secretKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// SecretSetInput changes a secret set: Values sets (adds or replaces) keys, Remove
// deletes keys; keys neither names keep their values.
type SecretSetInput struct {
	Values map[string]string `json:"values"`
	Remove []string          `json:"remove"`
}

// PutSecretSet creates or changes an environment's secret set. The values are sealed at
// rest and never returned.
func (s *Service) PutSecretSet(ctx context.Context, envRef, name string, in SecretSetInput) (SecretSet, error) {
	if s.secrets == nil {
		return SecretSet{}, fmt.Errorf("%w: this hub has no secret key, so it cannot keep secrets", ErrInvalid)
	}
	e, err := s.Environment(ctx, "", envRef)
	if err != nil {
		return SecretSet{}, err
	}
	name = strings.TrimSpace(name)
	if !spec.ValidName(name) {
		return SecretSet{}, fmt.Errorf("%w: a secret set's name is lower-case letters, digits, '-' and '_' (at most 63)", ErrInvalid)
	}
	set, err := s.store.GetSecretSet(ctx, e.ID, name)
	values := map[string]string{}
	switch {
	case err == nil:
		if values, err = s.openSet(set); err != nil {
			return SecretSet{}, err
		}
	case errors.Is(err, ErrNotFound):
		set = SecretSet{ID: ids.UUID(), EnvironmentID: e.ID, Name: name}
	default:
		return SecretSet{}, err
	}
	for k, v := range in.Values {
		if !secretKeyRe.MatchString(k) {
			return SecretSet{}, fmt.Errorf("%w: secret key %q is not an environment variable name (letters, digits, '_')", ErrInvalid, k)
		}
		if len(v) > maxSecretValue {
			return SecretSet{}, fmt.Errorf("%w: the value of %s is longer than %d bytes", ErrInvalid, k, maxSecretValue)
		}
		values[k] = v
	}
	for _, k := range in.Remove {
		delete(values, k)
	}
	if len(values) > maxSecretKeys {
		return SecretSet{}, fmt.Errorf("%w: a secret set holds at most %d keys", ErrInvalid, maxSecretKeys)
	}
	raw, err := json.Marshal(values, json.Deterministic(true))
	if err != nil {
		return SecretSet{}, err
	}
	if len(raw) > maxSecretSetBytes {
		return SecretSet{}, fmt.Errorf("%w: the secret set is larger than %d bytes", ErrInvalid, maxSecretSetBytes)
	}
	if set.Sealed, err = s.secrets.Seal(set.ID, string(raw)); err != nil {
		return SecretSet{}, err
	}
	set.Keys = slices.Sorted(maps.Keys(values))
	set.UpdatedAt = time.Now().UTC()
	if err := s.store.PutSecretSet(ctx, set); err != nil {
		return SecretSet{}, err
	}
	s.logger.Info("secret set saved", "env", e.SID, "set", name, "keys", len(set.Keys))
	s.broadcastEnvironment(ctx, e)
	set.Sealed = ""
	return set, nil
}

// SecretSets lists an environment's secret sets: names and keys, never values.
func (s *Service) SecretSets(ctx context.Context, envID string) ([]SecretSet, error) {
	sets, err := s.store.ListSecretSets(ctx, envID)
	for i := range sets {
		sets[i].Sealed = ""
	}
	return sets, err
}

// SecretValues are the values of environment envID's secret set name, decrypted for one
// use (a runbook's tofu step on the environment's machines). They never leave the hub
// but in the message that uses them.
func (s *Service) SecretValues(ctx context.Context, envID, name string) (map[string]string, error) {
	set, err := s.store.GetSecretSet(ctx, envID, name)
	if err != nil {
		return nil, err
	}
	return s.openSet(set)
}

// DeleteSecretSet deletes an environment's secret set.
func (s *Service) DeleteSecretSet(ctx context.Context, envRef, name string) error {
	e, err := s.Environment(ctx, "", envRef)
	if err != nil {
		return err
	}
	ok, err := s.store.DeleteSecretSet(ctx, e.ID, strings.TrimSpace(name))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s has no secret set %s", ErrNotFound, e.Name, name)
	}
	s.broadcastEnvironment(ctx, e)
	return nil
}

// openSet decrypts a secret set's values.
func (s *Service) openSet(set SecretSet) (map[string]string, error) {
	if s.secrets == nil {
		return nil, errors.New("this hub has no secret key")
	}
	pt, err := s.secrets.Open(set.ID, set.Sealed)
	if err != nil {
		return nil, fmt.Errorf("secret set %s: %w", set.Name, err)
	}
	values := map[string]string{}
	if pt != "" {
		if err := json.Unmarshal([]byte(pt), &values); err != nil {
			return nil, fmt.Errorf("secret set %s does not hold key/value pairs", set.Name)
		}
	}
	return values, nil
}

// --- releases ---------------------------------------------------------------------

// Release returns a release by id or sid.
func (s *Service) Release(ctx context.Context, ref string) (Release, error) {
	id, err := s.store.ResolveRelease(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Release{}, err
	}
	return s.store.GetRelease(ctx, id)
}

// Releases returns a project's releases, newest first.
func (s *Service) Releases(ctx context.Context, projectID string, limit int) ([]Release, error) {
	return s.store.ListReleases(ctx, projectID, limit)
}

// Heads returns a project's repo heads (what the next release is built from).
func (s *Service) Heads(ctx context.Context, projectID string) ([]Head, error) {
	return s.store.ListHeads(ctx, projectID)
}

// --- deploys ----------------------------------------------------------------------

// Deploy returns a deploy, with its targets, by id or sid.
func (s *Service) Deploy(ctx context.Context, ref string) (Deploy, error) {
	id, err := s.store.ResolveDeploy(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Deploy{}, err
	}
	return s.store.GetDeploy(ctx, id)
}

// Deploys returns deploys without their targets, newest first.
func (s *Service) Deploys(ctx context.Context, f DeployFilter) ([]Deploy, error) {
	return s.store.ListDeploys(ctx, f)
}

// CurrentRelease is the release an environment runs: the release of its latest deploy
// that succeeded ("" none).
func (s *Service) CurrentRelease(ctx context.Context, envID string) (string, error) {
	ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: envID, States: []protocol.DeployState{protocol.DeploySucceeded}, Limit: 1})
	if err != nil || len(ds) == 0 {
		return "", err
	}
	return ds[0].ReleaseID, nil
}

// previousRelease is the release an environment ran before its current one ("" none).
func (s *Service) previousRelease(ctx context.Context, envID string) (string, error) {
	ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: envID, States: []protocol.DeployState{protocol.DeploySucceeded}, Limit: 50})
	if err != nil || len(ds) == 0 {
		return "", err
	}
	for _, d := range ds[1:] {
		if d.ReleaseID != ds[0].ReleaseID {
			return d.ReleaseID, nil
		}
	}
	return "", nil
}

// Promote asks for a deploy of the release the environment before env (in promotion
// order) runs into env (id, sid, or name within projectRef). It does not approve it.
func (s *Service) Promote(ctx context.Context, projectRef, envRef, requester string) (Deploy, error) {
	e, err := s.Environment(ctx, projectRef, envRef)
	if err != nil {
		return Deploy{}, err
	}
	envs, err := s.store.ListEnvironments(ctx, e.ProjectID)
	if err != nil {
		return Deploy{}, err
	}
	i := slices.IndexFunc(envs, func(o Environment) bool { return o.ID == e.ID })
	if i <= 0 {
		return Deploy{}, fmt.Errorf("%w: %s is the project's first environment; new releases reach it by themselves", ErrInvalid, e.Name)
	}
	from := envs[i-1]
	relID, err := s.CurrentRelease(ctx, from.ID)
	if err != nil {
		return Deploy{}, err
	}
	if relID == "" {
		return Deploy{}, fmt.Errorf("%w: %s runs no release yet", ErrInvalid, from.Name)
	}
	cur, err := s.CurrentRelease(ctx, e.ID)
	if err != nil {
		return Deploy{}, err
	}
	if cur == relID {
		return Deploy{}, fmt.Errorf("%w: %s already runs the release %s runs", ErrInvalid, e.Name, from.Name)
	}
	rel, err := s.store.GetRelease(ctx, relID)
	if err != nil {
		return Deploy{}, err
	}
	return s.request(ctx, rel, e, TriggerPromote, requester, "")
}

// Rollback asks for a deploy of the release env ran before its current one. It does not
// approve it.
func (s *Service) Rollback(ctx context.Context, projectRef, envRef, requester string) (Deploy, error) {
	e, err := s.Environment(ctx, projectRef, envRef)
	if err != nil {
		return Deploy{}, err
	}
	prev, err := s.previousRelease(ctx, e.ID)
	if err != nil {
		return Deploy{}, err
	}
	if prev == "" {
		return Deploy{}, fmt.Errorf("%w: %s has no earlier release to go back to", ErrInvalid, e.Name)
	}
	rel, err := s.store.GetRelease(ctx, prev)
	if err != nil {
		return Deploy{}, err
	}
	return s.request(ctx, rel, e, TriggerRollback, requester, "")
}

// RollbackDeploy rolls back a deploy that succeeded and is what its environment runs:
// it asks for a deploy of the release the environment ran before it, with no approval
// (an incident in the deploy's watch window asks: docs/design/factory.md, "Checks and
// incidents"; a person approves no more than they would a health gate's rollback). The
// deploys that would promote the release on from there and have not started are
// canceled: a release rolled back is not promoted. With key set, asking twice returns
// the first rollback.
func (s *Service) RollbackDeploy(ctx context.Context, ref, requester, key string) (Deploy, error) {
	d, err := s.Deploy(ctx, ref)
	if err != nil {
		return d, err
	}
	if key != "" {
		if prev, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: d.EnvironmentID, Limit: 20}); err == nil {
			for _, x := range prev {
				if x.Key == key {
					return s.store.GetDeploy(ctx, x.ID)
				}
			}
		}
	}
	if d.State != protocol.DeploySucceeded {
		return d, fmt.Errorf("%w: deploy %s is %s; only a deploy that succeeded is rolled back", ErrConflict, d.SID, d.State)
	}
	cur, err := s.CurrentRelease(ctx, d.EnvironmentID)
	if err != nil {
		return d, err
	}
	e, err := s.store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return d, err
	}
	if cur != d.ReleaseID {
		return d, fmt.Errorf("%w: %s runs another release than deploy %s's now", ErrConflict, e.Name, d.SID)
	}
	if d.PreviousReleaseID == "" {
		return d, fmt.Errorf("%w: %s ran no release before deploy %s, so there is nothing to roll back to", ErrInvalid, e.Name, d.SID)
	}
	prev, err := s.store.GetRelease(ctx, d.PreviousReleaseID)
	if err != nil {
		return d, err
	}
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		return d, err
	}
	// The promotions of the release from here that have not started go.
	if waiting, err := s.store.ListDeploys(ctx, DeployFilter{ReleaseID: d.ReleaseID,
		States: []protocol.DeployState{protocol.DeployAwaitingApproval, protocol.DeployQueued}}); err == nil {
		for _, w := range waiting {
			if w.Key != "promote:"+d.ID {
				continue
			}
			full, err := s.store.GetDeploy(ctx, w.ID)
			if err != nil || slices.ContainsFunc(full.Targets, func(t Target) bool { return t.State != protocol.DeployQueued }) {
				continue // a target already started
			}
			s.finish(ctx, full, Canceled{Reason: fmt.Sprintf("release %s was rolled back in %s", rel.SID, e.Name)})
		}
	}
	rb, err := s.requestDeploy(ctx, prev, e, TriggerRollback, requester, key, false)
	if err == nil {
		s.logger.Info("deploy rolled back", "deploy", d.SID, "release", rel.SID, "env", e.Name, "to", prev.SID, "rollback", rb.SID, "requester", requester)
	}
	return rb, err
}

// request asks for a deploy of rel into e, which waits for a person's approval where e
// requires it. Deploys of e still waiting (for approval or a machine) are superseded.
// With key set, asking twice returns the first deploy.
func (s *Service) request(ctx context.Context, rel Release, e Environment, trigger Trigger, requester, key string) (Deploy, error) {
	return s.requestDeploy(ctx, rel, e, trigger, requester, key, e.RequiresApproval)
}

// requestDeploy is request, waiting for approval only when approval says so (a rollback
// an incident asks for needs none, like a health gate's).
func (s *Service) requestDeploy(ctx context.Context, rel Release, e Environment, trigger Trigger, requester, key string, approval bool) (Deploy, error) {
	if rel.ProjectID != e.ProjectID {
		return Deploy{}, fmt.Errorf("%w: release %s is not of the environment's project", ErrInvalid, rel.SID)
	}
	if key != "" {
		if prev, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, ReleaseID: rel.ID}); err == nil {
			for _, d := range prev {
				if d.Key == key {
					return d, nil
				}
			}
		}
	}
	s.supersede(ctx, e, rel)
	d := Deploy{ProjectID: e.ProjectID, ReleaseID: rel.ID, EnvironmentID: e.ID, State: protocol.DeployQueued,
		Trigger: trigger, Key: key, Requester: cmp.Or(requester, RequesterSyre)}
	ap := s.applierOf(e)
	var targets []string
	if approval {
		d.State = protocol.DeployAwaitingApproval
	} else {
		targets = ap.Targets(e)
	}
	d, created, err := s.store.CreateDeploy(ctx, d, targets, func(d Deploy) []Event {
		return []Event{DeployRequested{DeployID: d.ID, DeploySID: d.SID, ProjectID: d.ProjectID, EnvironmentID: e.ID,
			Environment: e.Name, ReleaseID: rel.ID, ReleaseSID: rel.SID, State: d.State, Trigger: trigger, Requester: d.Requester}}
	})
	if err != nil {
		return d, err
	}
	if !created {
		return d, nil
	}
	s.kick()
	s.logger.Info("deploy requested", "deploy", d.SID, "release", rel.SID, "env", e.Name, "state", d.State, "trigger", trigger, "requester", d.Requester)
	switch {
	case ap.Refusal(rel) != "":
		// Nobody is asked to approve what cannot be applied here.
		s.finish(ctx, d, Failed{Error: ap.Refusal(rel)})
	case d.State == protocol.DeployQueued:
		ap.Queued(ctx, d, e)
	default:
		s.broadcast(ctx, d.ID)
	}
	return s.store.GetDeploy(ctx, d.ID)
}

// supersede cancels e's deploys still waiting for approval or a machine: rel replaces
// them.
func (s *Service) supersede(ctx context.Context, e Environment, rel Release) {
	waiting, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, States: []protocol.DeployState{protocol.DeployAwaitingApproval, protocol.DeployQueued}})
	if err != nil {
		return
	}
	for _, d := range waiting {
		full, err := s.store.GetDeploy(ctx, d.ID)
		if err != nil || slices.ContainsFunc(full.Targets, func(t Target) bool { return t.State != protocol.DeployQueued }) {
			continue // a target already started
		}
		s.finish(ctx, full, Canceled{Reason: "superseded by release " + rel.SID})
	}
}

// Approve approves a deploy awaiting approval (REST only, from a person's session): it is
// queued for the environment's targets.
func (s *Service) Approve(ctx context.Context, ref, person string) (Deploy, error) {
	person = strings.TrimSpace(person)
	if person == "" {
		return Deploy{}, fmt.Errorf("%w: only a person approves a deploy", ErrInvalid)
	}
	d, err := s.Deploy(ctx, ref)
	if err != nil {
		return d, err
	}
	if d.State != protocol.DeployAwaitingApproval {
		return d, fmt.Errorf("%w: deploy %s is %s, not awaiting approval", ErrConflict, d.SID, d.State)
	}
	e, err := s.store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return d, err
	}
	ap := s.applierOf(e)
	s.mu.Lock()
	ok, err := s.store.ApproveDeploy(ctx, decisionOn(d, e, VerdictApproved, person), ap.Targets(e))
	s.mu.Unlock()
	if err != nil {
		return d, err
	}
	if !ok {
		return d, fmt.Errorf("%w: deploy %s was decided already", ErrConflict, d.SID)
	}
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		rel.SID = d.ReleaseID // named by id in the log and the audit entry
	}
	s.logger.Info("deploy approved", "deploy", d.SID, "release", rel.SID, "env", e.Name, "by", person)
	if s.audit != nil {
		s.audit.Record(ctx, "deploy.approve", fmt.Sprintf("Approved deploy %s of release %s to %s", d.SID, rel.SID, e.Name),
			map[string]any{"deploy_id": d.ID, "release_id": d.ReleaseID, "environment_id": e.ID})
	}
	if cur, err := s.store.GetDeploy(ctx, d.ID); err == nil {
		d = cur
	}
	ap.Queued(ctx, d, e)
	return s.store.GetDeploy(ctx, d.ID)
}

// Deny turns down a deploy awaiting approval (REST only, from a person's session).
func (s *Service) Deny(ctx context.Context, ref, person, note string) (Deploy, error) {
	d, err := s.Deploy(ctx, ref)
	if err != nil {
		return d, err
	}
	if d.State != protocol.DeployAwaitingApproval {
		return d, fmt.Errorf("%w: deploy %s is %s, not awaiting approval", ErrConflict, d.SID, d.State)
	}
	person = strings.TrimSpace(person)
	if person == "" {
		return Deploy{}, fmt.Errorf("%w: only a person denies a deploy", ErrInvalid)
	}
	why := "denied by " + person
	if note = strings.TrimSpace(note); note != "" {
		why += ": " + note
	}
	e, err := s.store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return d, err
	}
	ev, rel := s.finishedEvent(ctx, d, Canceled{Reason: why}, e)
	s.mu.Lock()
	ok, err := s.store.DenyDeploy(ctx, decisionOn(d, e, VerdictDenied, person), why, ev)
	s.mu.Unlock()
	if err != nil {
		return d, err
	}
	if !ok {
		return d, fmt.Errorf("%w: deploy %s was decided already", ErrConflict, d.SID)
	}
	s.ended(ctx, d, rel, e, ev)
	if s.audit != nil {
		s.audit.Record(ctx, "deploy.deny", fmt.Sprintf("Denied deploy %s", d.SID), map[string]any{"deploy_id": d.ID, "note": note})
	}
	return s.store.GetDeploy(ctx, d.ID)
}

// decisionOn is person's decision on d (in e), made now: available since d was asked for.
func decisionOn(d Deploy, e Environment, v Verdict, person string) Decision {
	return Decision{DeployID: d.ID, ProjectID: d.ProjectID, EnvironmentID: e.ID, EnvironmentKind: e.Kind, Verdict: v, Person: person,
		AvailableAt: d.CreatedAt, DecidedAt: time.Now().UTC()}
}

// DecisionSummary summarizes people's decisions on deploys that waited for approval in
// the window before now (a project's, or every project's for projectID "").
func (s *Service) DecisionSummary(ctx context.Context, projectID string, window time.Duration) (decision.Summary, error) {
	since := time.Now().UTC().Add(-window)
	ds, err := s.store.ListDecisions(ctx, DecisionFilter{ProjectID: projectID, Since: since})
	if err != nil {
		return decision.Summary{}, err
	}
	samples := make([]decision.Sample, 0, len(ds))
	for _, d := range ds {
		// A deploy is decided once: every decision is a first look.
		samples = append(samples, decision.Sample{Waited: d.DecidedAt.Sub(d.AvailableAt), Approved: d.Verdict == VerdictApproved, FirstLook: true})
	}
	return decision.Summarize(since, samples), nil
}

// Decisions returns people's decisions on deploys, newest first.
func (s *Service) Decisions(ctx context.Context, f DecisionFilter) ([]Decision, error) {
	return s.store.ListDecisions(ctx, f)
}

// finishedEvent is the DeployFinished d ends with on o (in e), and d's release. The event
// names the environment and release for its readers; a lookup that fails leaves the
// names out, never the event.
func (s *Service) finishedEvent(ctx context.Context, d Deploy, o Outcome, e Environment) (DeployFinished, Release) {
	state, msg := outcomeState(o)
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		s.logger.Warn("read a deploy's release failed", "deploy", d.SID, "err", err)
	}
	return DeployFinished{DeployID: d.ID, DeploySID: d.SID, ProjectID: d.ProjectID, EnvironmentID: d.EnvironmentID,
		Environment: e.Name, EnvironmentKind: e.Kind, ReleaseID: d.ReleaseID, ReleaseSID: rel.SID, Trigger: d.Trigger,
		State: state, Error: msg, FinishedAt: time.Now().UTC()}, rel
}

// finish ends a deploy (once) with its DeployFinished event and tells browsers.
func (s *Service) finish(ctx context.Context, d Deploy, o Outcome) {
	e, err := s.store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		s.logger.Warn("read a deploy's environment failed", "deploy", d.SID, "err", err)
	}
	ev, rel := s.finishedEvent(ctx, d, o, e)
	ended, err := s.store.FinishDeploy(ctx, d.ID, ev.State, ev.Error, ev.FinishedAt, ev)
	if err != nil {
		s.logger.Warn("finish deploy failed", "deploy", d.SID, "err", err)
		return
	}
	if ended {
		s.ended(ctx, d, rel, e, ev)
	}
}

// ended follows a deploy's end: the bus, the log, browsers, the scheduler.
func (s *Service) ended(ctx context.Context, d Deploy, rel Release, e Environment, ev DeployFinished) {
	s.kick()
	s.logger.Info("deploy ended", "deploy", d.SID, "release", rel.SID, "env", e.Name, "state", ev.State, "err", ev.Error)
	s.broadcast(ctx, d.ID)
	s.fleet.Kick()
}

// broadcast tells browsers about a deploy.
func (s *Service) broadcast(ctx context.Context, deployID string) {
	if s.updates == nil {
		return
	}
	d, err := s.store.GetDeploy(ctx, deployID)
	if err != nil {
		return
	}
	s.updates.Broadcast(protocol.FleetKindDeploy, s.View(ctx, d))
}

// broadcastEnvironment tells browsers about an environment.
func (s *Service) broadcastEnvironment(ctx context.Context, e Environment) {
	if s.updates == nil {
		return
	}
	if cur, err := s.store.GetEnvironment(ctx, e.ID); err == nil {
		e = cur
	}
	s.updates.Broadcast(protocol.FleetKindEnvironment, s.EnvironmentView(ctx, e))
}
