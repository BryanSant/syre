package runbook

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
)

// Project is a project as the domain needs it (the legacy core's).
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
	// FindRepo finds a repo of the project by id, sid or name.
	FindRepo(ctx context.Context, projectID, ref string) (Repo, error)
}

// Environment is an environment as the domain needs it: the deploy domain's (Settings →
// Environments), with its approval policy and target machines.
type Environment struct {
	ID               string
	SID              string
	ProjectID        string
	Name             string
	Production       bool
	RequiresApproval bool
	Targets          []string
}

// Environments finds a project's environment by id, sid or name (the deploy domain's
// Service), and opens one of its secret sets (a tofu step's). Errors wrap ErrNotFound.
type Environments interface {
	Environment(ctx context.Context, projectID, ref string) (Environment, error)
	// SecretValues are the values of envID's secret set name, decrypted for one apply.
	SecretValues(ctx context.Context, envID, name string) (map[string]string, error)
}

// Machine is a machine as proofs need it: its OS (os-release ID and VERSION_ID on Linux)
// and the backends it can make disposable guests with.
type Machine struct {
	ID            string
	Name          string
	OS            string
	Arch          string
	Distro        string
	Version       string
	ProofBackends []string
}

// Machines reads the fleet's machines (the legacy core's).
type Machines interface {
	// Machine returns a machine by id (ErrNotFound: none).
	Machine(ctx context.Context, id string) (Machine, error)
	// Provers lists the machines that report a proof backend.
	Provers(ctx context.Context) ([]Machine, error)
}

// Updates tells browsers about the domain's records (a fleet.update of kind "runbook").
type Updates interface {
	Broadcast(kind string, item any)
}

// Deps is what a Service is built from.
type Deps struct {
	Store        Store
	Projects     Projects
	Environments Environments
	Machines     Machines
	Fleet        fleet.Dispatcher
	Updates      Updates
	// Events is kicked after a change put an event in the outbox.
	Events *events.Bus
	Logger *slog.Logger
}

// Service is the runbook domain's contract: the REST handler (runbookhttp), the
// controller's MCP surface and other domains call these methods only.
type Service struct {
	store    Store
	projects Projects
	envs     Environments
	machines Machines
	fleet    fleet.Dispatcher
	updates  Updates
	bus      *events.Bus
	logger   *slog.Logger

	// mu serializes changes to applications and proofs (results arriving at once).
	mu sync.Mutex
	// active are the applications and proofs each machine runs (its hello, or sent
	// since), by kind.
	amu    sync.Mutex
	active map[string]map[string]map[string]bool
}

// Active kinds in worker.hello: applications and proofs a machine runs.
const (
	ActiveKind      = "runbook"
	ProofActiveKind = "runbook_proof"
)

// UpdateKind is the fleet.update kind of an application or a proof.
const UpdateKind = "runbook"

// New builds the Service and attaches it to d.Fleet: its queue places proofs and
// targets, it handles runbook.step, runbook.result and runbook.proof, and it watches
// machines link and catch up.
func New(d Deps) *Service {
	s := &Service{store: d.Store, projects: d.Projects, envs: d.Environments, machines: d.Machines, fleet: d.Fleet,
		updates: d.Updates, bus: d.Events, logger: cmp.Or(d.Logger, slog.Default()), active: map[string]map[string]map[string]bool{}}
	d.Fleet.AddQueue(s)
	d.Fleet.Handle(protocol.MsgRunbookStep, s.onStep)
	d.Fleet.Handle(protocol.MsgRunbookResult, s.onResult)
	d.Fleet.Handle(protocol.MsgRunbookProof, s.onProof)
	d.Fleet.Watch(ActiveKind, fleet.Watcher{Linked: s.linked(ActiveKind), Current: s.currentTargets})
	d.Fleet.Watch(ProofActiveKind, fleet.Watcher{Linked: s.linked(ProofActiveKind), Current: s.currentProofs})
	return s
}

func (s *Service) kick() {
	if s.bus != nil {
		s.bus.Kick()
	}
}

// --- revisions --------------------------------------------------------------------

// RunbookDigest pins a runbook: sha256 over its file's digest and each script's path and
// digest, in path order.
func RunbookDigest(hostFile string, scripts []Script) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\n", spec.Path, digestOf(hostFile))
	sorted := slices.Clone(scripts)
	slices.SortFunc(sorted, func(a, b Script) int { return strings.Compare(a.Path, b.Path) })
	for _, sc := range sorted {
		fmt.Fprintf(h, "%s\x00%s\n", sc.Path, sc.Digest)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// OnRunFinished records a repo's runbook at a commit of its default branch whose run
// passed, or had no pipeline to run (a runbook-only repo): reviewed and merged code.
// Idempotent: a repo's revision at a commit is recorded once.
func (s *Service) OnRunFinished(ctx context.Context, _ events.Meta, ev pipeline.RunFinished) error {
	if !ev.DefaultBranch || ev.SHA == "" || strings.TrimSpace(ev.HostFile) == "" {
		return nil
	}
	switch ev.State {
	case protocol.PipelinePassed, protocol.PipelineSkipped:
	default:
		return nil
	}
	rev := BuildRevision(ev.HostFile, ev.HostScripts)
	rev.ProjectID, rev.RepoID, rev.Repo, rev.SHA, rev.RunID, rev.RunSID = ev.ProjectID, ev.RepoID, ev.Repo, ev.SHA, ev.RunID, ev.RunSID
	got, created, err := s.store.PutRevision(ctx, rev)
	if err != nil {
		return err
	}
	if created {
		s.logger.Info("runbook revision recorded", "repo", ev.Repo, "sha", ev.SHA, "digest", got.Digest, "problem", got.Problem)
		s.updates.Broadcast(UpdateKind, map[string]any{"revision": got})
	}
	return nil
}

// BuildRevision parses a runbook and pins its scripts (path → text, as read at the
// commit). A runbook that cannot be applied has its Problem set.
func BuildRevision(hostFile string, texts map[string]string) Revision {
	rev := Revision{HostFile: hostFile}
	var problems []string
	rb, err := spec.Parse([]byte(hostFile))
	if err != nil {
		problems = append(problems, strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	for _, p := range rb.Scripts() {
		text, ok := texts[p]
		switch {
		case !ok:
			problems = append(problems, "script "+p+" is not in the commit")
			continue
		case len(text) > spec.MaxSize:
			problems = append(problems, fmt.Sprintf("script %s is larger than %d bytes", p, spec.MaxSize))
			continue
		}
		rev.Scripts = append(rev.Scripts, Script{Path: p, Digest: digestOf(text), Size: len(text), Content: text})
	}
	// A tofu step's module is every file under its directory at the commit, pinned like
	// the scripts.
	for _, dir := range rb.Dirs() {
		var files []string
		for p := range texts {
			if spec.InDir(p, dir) && !slices.ContainsFunc(rev.Scripts, func(sc Script) bool { return sc.Path == p }) {
				files = append(files, p)
			}
		}
		slices.Sort(files)
		if !slices.ContainsFunc(files, func(p string) bool { return strings.HasSuffix(p, ".tf") || strings.HasSuffix(p, ".tf.json") }) {
			problems = append(problems, "tofu module "+dir+" has no .tf file at the commit")
		}
		for _, p := range files {
			text := texts[p]
			if len(text) > spec.MaxSize {
				problems = append(problems, fmt.Sprintf("tofu file %s is larger than %d bytes", p, spec.MaxSize))
				continue
			}
			rev.Scripts = append(rev.Scripts, Script{Path: p, Digest: digestOf(text), Size: len(text), Content: text})
		}
	}
	total := 0
	for _, t := range texts {
		total += len(t)
	}
	if len(texts) > protocol.HostScriptsMax || total > protocol.HostScriptsBytesMax {
		problems = append(problems, fmt.Sprintf("the runbook's scripts and tofu files are more than a revision holds (%d files, %d bytes)",
			protocol.HostScriptsMax, protocol.HostScriptsBytesMax))
	}
	for _, st := range rb.Steps {
		ps := protocol.RunbookStep{Name: st.Name, Kind: protocol.RunbookStepScript, Check: st.Check, Apply: st.Apply, Privileged: st.Privileged,
			TimeoutMS: st.Timeout.Milliseconds(), Requires: protocol.RunbookRequires{OS: st.Requires.OS, Arch: st.Requires.Arch,
				Distro: st.Requires.Distro, Version: st.Requires.Version}}
		switch st.Kind {
		case spec.KindTofu:
			ps.Kind = protocol.RunbookStepTofu
			ps.Tofu = &protocol.RunbookTofu{Dir: st.Dir, Vars: st.Vars, Backend: st.Backend, SecretSet: st.Secrets}
		case spec.KindScript:
		}
		rev.Steps = append(rev.Steps, ps)
	}
	rev.Privileged = rb.Privileged()
	rev.Digest = RunbookDigest(hostFile, rev.Scripts)
	if len(problems) > 0 {
		rev.Problem = strings.Join(problems, "; ")
		rev.Steps = nil
	}
	return rev
}

// --- applications -------------------------------------------------------------------

// Request asks for a repo's latest runbook in an environment.
type Request struct {
	Project     string `json:"project"`
	Repo        string `json:"repo"`
	Environment string `json:"environment"`
	Requester   string `json:"-"`
	// Key makes asking idempotent ("" a new application unless one of the same runbook
	// is still live in the environment).
	Key string `json:"-"`
}

// Apply asks for a repo's latest runbook revision in an environment. A live application
// of the same digest there is returned instead of a second one.
func (s *Service) Apply(ctx context.Context, r Request) (Application, error) {
	proj, err := s.projects.FindProject(ctx, strings.TrimSpace(r.Project))
	if err != nil {
		return Application{}, err
	}
	repo, err := s.projects.FindRepo(ctx, proj.ID, strings.TrimSpace(r.Repo))
	if err != nil {
		return Application{}, err
	}
	env, err := s.envs.Environment(ctx, proj.ID, strings.TrimSpace(r.Environment))
	if err != nil {
		return Application{}, err
	}
	rev, err := s.store.LatestRevision(ctx, repo.ID)
	if errors.Is(err, ErrNotFound) {
		return Application{}, fmt.Errorf("%w: %s has no runbook on its default branch yet (.syre/host.toml at a commit whose pipeline run passed)", ErrInvalid, repo.Name)
	}
	if err != nil {
		return Application{}, err
	}
	if rev.Problem != "" {
		return Application{}, fmt.Errorf("%w: %s's runbook at %s cannot be applied: %s", ErrInvalid, repo.Name, shortSHA(rev.SHA), rev.Problem)
	}
	if len(env.Targets) == 0 {
		return Application{}, fmt.Errorf("%w: %s has no target machines (Settings → Environments)", ErrInvalid, env.Name)
	}
	live, err := s.store.ListApplications(ctx, ApplicationFilter{EnvironmentID: env.ID, RepoID: repo.ID,
		States: []State{StateProving, StatePlanning, StateAwaitingApproval, StateQueued, StateApplying}})
	if err != nil {
		return Application{}, err
	}
	for _, a := range live {
		if a.Digest == rev.Digest {
			return s.store.GetApplication(ctx, a.ID)
		}
	}
	app := Application{ProjectID: proj.ID, RepoID: repo.ID, RevisionID: rev.ID, Digest: rev.Digest, EnvironmentID: env.ID,
		State: StateProving, Requester: cmp.Or(r.Requester, "unknown"), Key: r.Key}
	for _, m := range env.Targets {
		t := Target{MachineID: m, State: TargetWaiting}
		if mc, err := s.machines.Machine(ctx, m); err == nil {
			t.Image, t.Arch = guest.ImageFor(mc.Distro, mc.Version), mc.Arch
		}
		app.Targets = append(app.Targets, t)
	}
	app, created, err := s.store.CreateApplication(ctx, app)
	if err != nil {
		return Application{}, err
	}
	if created {
		s.logger.Info("runbook application requested", "application", app.SID, "repo", repo.Name, "env", env.Name, "requester", app.Requester)
		s.mu.Lock()
		s.ensureProofs(ctx, app, rev)
		s.advance(ctx, app.ID)
		s.mu.Unlock()
		s.fleet.Kick()
	}
	return s.store.GetApplication(ctx, app.ID)
}

// proofKey is one OS a revision must be proven on.
type proofKey struct{ image, arch string }

// ensureProofs makes sure each of app's target OS images has a proof of its digest that
// is passed, live, or failed (a failed proof of the same digest fails again: a fix is a
// new digest). Errors and unavailable proofs are tried again. Callers hold s.mu.
func (s *Service) ensureProofs(ctx context.Context, app Application, rev Revision) {
	var provers []Machine
	proversRead := false
	for _, k := range targetImages(app) {
		p, err := s.store.LatestProof(ctx, app.Digest, k.image, k.arch)
		if err == nil {
			switch p.State {
			case protocol.ProofPassed, protocol.ProofFailed, protocol.ProofQueued, protocol.ProofRunning:
				continue
			case protocol.ProofError, protocol.ProofUnavailable:
			}
		}
		np := Proof{ProjectID: app.ProjectID, RepoID: app.RepoID, RevisionID: rev.ID, Digest: app.Digest, Image: k.image, Arch: k.arch,
			State: protocol.ProofQueued}
		if k.image == "" {
			np.State, np.Error = protocol.ProofUnavailable, "a target does not report its Linux distribution (os-release ID and VERSION_ID), so no guest of its OS can be made"
		} else {
			if !proversRead {
				provers, _ = s.machines.Provers(ctx) // none known: unavailable below
				proversRead = true
			}
			if !slices.ContainsFunc(provers, func(m Machine) bool { return k.arch == "" || m.Arch == k.arch }) {
				np.State, np.Error = protocol.ProofUnavailable, "no machine of the fleet can make a disposable guest"+archNote(k.arch)+
					" (Podman or Docker on Linux or macOS, WSL on Windows)"
			}
		}
		np, err = s.store.CreateProof(ctx, np)
		if err != nil {
			s.logger.Warn("record a runbook proof failed", "application", app.SID, "image", k.image, "err", err)
			continue
		}
		if np.State.Final() {
			now := time.Now().UTC()
			if _, err := s.store.FinishProof(ctx, np, now); err != nil {
				s.logger.Warn("record an unavailable proof failed", "proof", np.SID, "err", err)
			}
		}
		s.broadcastProof(ctx, np.ID)
	}
}

func archNote(arch string) string {
	if arch == "" {
		return ""
	}
	return " for " + arch
}

// targetImages are the distinct OS images of app's targets, in target order.
func targetImages(app Application) []proofKey {
	var out []proofKey
	for _, t := range app.Targets {
		k := proofKey{t.Image, t.Arch}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// advance moves a proving application on once its proofs ended: failed when one failed,
// else to a person (when it needs one: first to its targets' plan when it has tofu
// steps) or the queue; and a planning application, once every target planned, to a
// person. Callers hold s.mu.
func (s *Service) advance(ctx context.Context, id string) {
	app, err := s.store.GetApplication(ctx, id)
	if err != nil || (app.State != StateProving && app.State != StatePlanning) {
		return
	}
	unproven := false
	for _, k := range targetImages(app) {
		p, err := s.store.LatestProof(ctx, app.Digest, k.image, k.arch)
		if err != nil {
			return // not recorded yet: the next proof result moves it
		}
		switch p.State {
		case protocol.ProofQueued, protocol.ProofRunning:
			return
		case protocol.ProofPassed:
		case protocol.ProofUnavailable:
			unproven = true
		case protocol.ProofFailed, protocol.ProofError:
			what := "failed"
			if p.State == protocol.ProofError {
				what = "could not run"
			}
			s.finish(ctx, app, StateFailed, fmt.Sprintf("the proof on a fresh %s guest %s (%s): %s", imageLabel(p.Image), what, p.SID, p.Error))
			return
		}
	}
	rev, err := s.store.GetRevision(ctx, app.RevisionID)
	if err != nil {
		return
	}
	env, err := s.envs.Environment(ctx, app.ProjectID, app.EnvironmentID)
	if err != nil {
		s.finish(ctx, app, StateFailed, "its environment is gone")
		return
	}
	var reasons []Reason
	_, gerr := s.store.GetGrant(ctx, env.ID, app.RepoID, app.Digest)
	planned := app.State == StatePlanning
	granted := gerr == nil
	if rev.Privileged && !granted {
		reasons = append(reasons, ReasonPrivileged)
	}
	if env.RequiresApproval && !granted {
		reasons = append(reasons, ReasonEnvironment)
	}
	if unproven {
		reasons = append(reasons, ReasonUnproven)
	}
	switch {
	case len(reasons) > 0 && HasTofu(rev) && !planned:
		// A person approves a tofu step having seen its plan: the targets plan first.
		if ok, err := s.store.SetApplicationState(ctx, app.ID, []State{StateProving}, StatePlanning, reasons, TargetQueued); err != nil || !ok {
			return
		}
		s.logger.Info("runbook application plans before it asks for approval", "application", app.SID, "reasons", reasons)
		s.fleet.Kick()
	case len(reasons) > 0:
		ev := ApplicationRequested{ApplicationID: app.ID, ApplicationSID: app.SID, ProjectID: app.ProjectID, RepoID: app.RepoID,
			EnvironmentID: app.EnvironmentID, Reasons: reasons}
		if ok, err := s.store.SetApplicationState(ctx, app.ID, []State{StateProving, StatePlanning}, StateAwaitingApproval, reasons, TargetWaiting, ev); err != nil || !ok {
			return
		}
		s.kick()
		s.logger.Info("runbook application awaits approval", "application", app.SID, "reasons", reasons)
	default:
		if ok, err := s.store.SetApplicationState(ctx, app.ID, []State{StateProving}, StateQueued, nil, TargetQueued); err != nil || !ok {
			return
		}
		s.fleet.Kick()
	}
	s.broadcast(ctx, app.ID)
}

func imageLabel(image string) string {
	if image == "" {
		return "(unknown OS)"
	}
	return strings.TrimPrefix(image, "docker.io/library/")
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// Approve approves an application that awaits a person, as person, and grants its
// environment the runbook's digest. MCP credentials never reach the REST route that calls
// it; no MCP action does.
func (s *Service) Approve(ctx context.Context, ref, person string) (Application, error) {
	if strings.TrimSpace(person) == "" {
		return Application{}, fmt.Errorf("%w: only a person approves a runbook", ErrInvalid)
	}
	app, err := s.Application(ctx, ref)
	if err != nil {
		return Application{}, err
	}
	rev, err := s.store.GetRevision(ctx, app.RevisionID)
	if err != nil {
		return Application{}, err
	}
	g := Grant{EnvironmentID: app.EnvironmentID, RepoID: app.RepoID, Digest: app.Digest, Privileged: rev.Privileged, Approver: person,
		ApplicationID: app.ID, ApprovedAt: time.Now().UTC()}
	for _, sc := range rev.Scripts {
		g.Scripts = append(g.Scripts, Script{Path: sc.Path, Digest: sc.Digest, Size: sc.Size})
	}
	s.mu.Lock()
	ok, err := s.store.ApproveApplication(ctx, app.ID, g)
	s.mu.Unlock()
	if err != nil {
		return Application{}, err
	}
	if !ok {
		return Application{}, fmt.Errorf("%w: %s is %s, not awaiting approval", ErrConflict, app.SID, app.State)
	}
	s.logger.Info("runbook application approved", "application", app.SID, "by", person)
	s.broadcast(ctx, app.ID)
	s.fleet.Kick()
	return s.store.GetApplication(ctx, app.ID)
}

// Deny turns down an application that awaits a person.
func (s *Service) Deny(ctx context.Context, ref, person, note string) (Application, error) {
	if strings.TrimSpace(person) == "" {
		return Application{}, fmt.Errorf("%w: only a person denies a runbook", ErrInvalid)
	}
	app, err := s.Application(ctx, ref)
	if err != nil {
		return Application{}, err
	}
	if app.State != StateAwaitingApproval {
		return Application{}, fmt.Errorf("%w: %s is %s, not awaiting approval", ErrConflict, app.SID, app.State)
	}
	msg := "denied by " + person
	if n := strings.TrimSpace(note); n != "" {
		msg += ": " + n
	}
	s.mu.Lock()
	s.finish(ctx, app, StateCanceled, msg)
	s.mu.Unlock()
	return s.store.GetApplication(ctx, app.ID)
}

// finish ends an application and publishes ApplicationFinished. Callers hold s.mu.
func (s *Service) finish(ctx context.Context, app Application, state State, msg string) {
	now := time.Now().UTC()
	ev := ApplicationFinished{ApplicationID: app.ID, ApplicationSID: app.SID, ProjectID: app.ProjectID, RepoID: app.RepoID,
		EnvironmentID: app.EnvironmentID, State: state, Error: msg, FinishedAt: now}
	ok, err := s.store.FinishApplication(ctx, app.ID, state, msg, now, ev)
	if err != nil {
		s.logger.Warn("end a runbook application failed", "application", app.SID, "err", err)
		return
	}
	if !ok {
		return
	}
	s.kick()
	s.logger.Info("runbook application ended", "application", app.SID, "state", state, "err", msg)
	s.broadcast(ctx, app.ID)
}

// Application returns the application ref names (id or sid).
func (s *Service) Application(ctx context.Context, ref string) (Application, error) {
	id, err := s.store.ResolveApplication(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Application{}, err
	}
	return s.store.GetApplication(ctx, id)
}

// Applications lists applications, newest first.
func (s *Service) Applications(ctx context.Context, f ApplicationFilter) ([]Application, error) {
	return s.store.ListApplications(ctx, f)
}

// Proof returns the proof ref names (id or sid).
func (s *Service) Proof(ctx context.Context, ref string) (Proof, error) {
	id, err := s.store.ResolveProof(ctx, strings.TrimSpace(ref))
	if err != nil {
		return Proof{}, err
	}
	return s.store.GetProof(ctx, id)
}

// FindProject resolves the project a request names (id, sid or name).
func (s *Service) FindProject(ctx context.Context, ref string) (Project, error) {
	return s.projects.FindProject(ctx, strings.TrimSpace(ref))
}

// LastApplied returns the revision of a project's repo (id, sid or name) last applied
// with success to its environment (id, sid or name), and the environment: what a
// maintenance drift check runs the checks of again. ErrNotFound when none was.
func (s *Service) LastApplied(ctx context.Context, projectID, repoRef, envRef string) (Revision, Environment, error) {
	repo, err := s.projects.FindRepo(ctx, projectID, strings.TrimSpace(repoRef))
	if err != nil {
		return Revision{}, Environment{}, err
	}
	env, err := s.envs.Environment(ctx, projectID, strings.TrimSpace(envRef))
	if err != nil {
		return Revision{}, Environment{}, err
	}
	rev, err := s.store.LastApplied(ctx, env.ID, repo.ID)
	if err != nil {
		return Revision{}, env, fmt.Errorf("%s's runbook was never applied with success in %s: %w", repo.Name, env.Name, err)
	}
	return rev, env, nil
}

// OnRepoDeleted forgets a deleted repo's runbook records.
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	return s.store.DeleteRepo(ctx, ev.RepoID)
}

// OnProjectDeleted forgets a deleted project's runbook records.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	return s.store.DeleteProject(ctx, ev.ProjectID)
}
