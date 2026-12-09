package deploy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// The applier (docs/design/factory.md, "The applier"): it lays a release out in its own
// directory, runs its services as systemd user units through the environment's current
// link, gates them on their health and returns to the release that ran before when the
// gate fails, with no one asked. Like the self-update (internal/selfupdate) it swaps,
// confirms and rolls back; unlike it, what it swaps is a link, so the previous release
// is still on disk and a rollback is a switch and a restart. Every step that changes what
// runs is written to the environment's state file first, so a syred that stops midway
// puts the previous release back when it starts again (Recover), or the next apply or
// rollback of that environment does.

// Downloader fetches a blob from the hub's blob store into dst, digest-verified
// (internal/worker/blob.Downloader.Download).
type Downloader func(ctx context.Context, scope, digest, dst string) (int64, error)

// Config sets up an Applier.
type Config struct {
	// Root is where environments live (<syred state dir>/deploys).
	Root string
	// UnitDir is where unit files are written ("": the user's systemd unit directory).
	UnitDir string
	// Runner runs systemctl, loginctl and journalctl (nil: this machine's).
	Runner Runner
	// Download fetches an artifact from the hub.
	Download Downloader
	// Report sends a deploy.result; Status a deploy.status (both spooled).
	Report func(protocol.DeployResult)
	Status func(protocol.DeployStatus)
	// NoHealthGrace is how long a service without a health check must stay up before it
	// passes the gate (0: the deploy file's default start grace).
	NoHealthGrace time.Duration
	// Changed is told when an operation ended, so what runs here may have changed (the
	// checks look again at once; nil: nobody is told).
	Changed func()
	// Containers finds the container runtime and compose command compose services run
	// with (nil: DetectContainers). It is asked once, when a compose service is applied.
	Containers func(ctx context.Context) (Containers, error)
	// Credential asks the hub for a credential to pull an external image a deploy pins
	// (nil: such images pull anonymously).
	Credential func(ctx context.Context, deployID, reference string) (protocol.DeployCredential, error)
	// Registries sends the requests to external registries (nil: a client of its own).
	Registries *http.Client
	Logger     *slog.Logger
}

// Applier applies deploys on this machine.
type Applier struct {
	root, unitDir string
	run           Runner
	http          *http.Client
	download      Downloader
	report        func(protocol.DeployResult)
	status        func(protocol.DeployStatus)
	changed       func()
	noHealthGrace time.Duration
	logger        *slog.Logger
	now           func() time.Time
	// refusal is why this machine applies no deploy ("" it does: Linux).
	refusal string
	// user is who the units run as (loginctl's lingering is per user); home is its home
	// (passwd), where the user's units, and so the container runtime's storage, are.
	user, home string

	mu    sync.Mutex
	locks map[string]*sync.Mutex // per environment directory
	// oomAdj is what units ask for as OOMScoreAdjust, once known (oomScoreAdj). Each
	// lookup has its own mutex, held while it runs its subprocesses, so taking an
	// environment's lock never waits on one.
	oomMu  sync.Mutex
	oomAdj *int
	// detect finds the container runtime; found is what it found (containers).
	detect  func(ctx context.Context) (Containers, error)
	foundMu sync.Mutex
	found   *Containers
	// credential and registries pull external images (Config).
	credential func(ctx context.Context, deployID, reference string) (protocol.DeployCredential, error)
	registries *http.Client
}

// oomScoreAdj is the OOMScoreAdjust a deployed unit asks for: DeployedOOMAdj, or the
// user manager's own score when that is higher (a unit cannot have less; managerOOMAdj
// reads it). Asked once.
func (a *Applier) oomScoreAdj(ctx context.Context) int {
	a.oomMu.Lock()
	defer a.oomMu.Unlock()
	if a.oomAdj == nil {
		v := DeployedOOMAdj
		if m, ok := managerOOMAdj(ctx, a.run); ok {
			v = max(v, m)
		}
		a.oomAdj = &v
	}
	return *a.oomAdj
}

// NewApplier returns an applier.
func NewApplier(cfg Config) *Applier {
	a := &Applier{
		root: cfg.Root, unitDir: cfg.UnitDir, run: cfg.Runner, download: cfg.Download, report: cfg.Report, status: cfg.Status,
		changed: cfg.Changed, noHealthGrace: cfg.NoHealthGrace, logger: cfg.Logger, now: time.Now, refusal: platformRefusal(),
		locks: map[string]*sync.Mutex{}, detect: cfg.Containers, credential: cfg.Credential, registries: cfg.Registries,
		// Health URLs are the machine's own services: never through a proxy, never kept open.
		http: &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}},
	}
	if a.unitDir == "" {
		a.unitDir = defaultUnitDir()
	}
	if a.run == nil {
		a.run = NewRunner()
	}
	if a.noHealthGrace <= 0 {
		a.noHealthGrace = spec.DefaultStartGrace
	}
	if a.logger == nil {
		a.logger = slog.Default()
	}
	if a.report == nil {
		a.report = func(protocol.DeployResult) {}
	}
	if a.status == nil {
		a.status = func(protocol.DeployStatus) {}
	}
	if a.changed == nil {
		a.changed = func() {}
	}
	if a.detect == nil {
		a.detect = DetectContainers
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		a.user, a.home = u.Username, u.HomeDir
	} else {
		a.user = strconv.Itoa(os.Getuid())
	}
	return a
}

// lock serializes operations on one environment.
func (a *Applier) lock(e envDir) func() {
	a.mu.Lock()
	l := a.locks[e.key()]
	if l == nil {
		l = &sync.Mutex{}
		a.locks[e.key()] = l
	}
	a.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (a *Applier) sendStatus(deployID string, state protocol.DeployState, note string) {
	a.status(protocol.DeployStatus{DeployID: deployID, State: state, Note: note, At: a.now().UTC()})
}

// save writes the state, logging a failure: the operation goes on (what runs is what
// matters), and the next save tries again.
func (a *Applier) save(e envDir, st State) {
	if err := saveState(e, st); err != nil {
		a.logger.Error("deploy: writing the environment's state failed", "dir", e.dir, "err", err)
	}
}

// finish records an operation's outcome, reports it, and ends the operation. The
// outcome is written before it is sent and the operation cleared after, so a syred that
// stops in between sends it again (the hub takes a result once).
func (a *Applier) finish(e envDir, st *State, res protocol.DeployResult, rec Record) {
	res.FinishedAt = a.now().UTC()
	rec.At = res.FinishedAt
	st.record(rec)
	if st.Op != nil {
		st.Op.Phase, st.Op.Result = PhaseDone, &res
	}
	a.save(e, *st)
	a.report(res)
	st.Op = nil
	a.save(e, *st)
	pruned, rels, err := prune(e, *st)
	if err != nil {
		a.logger.Warn("deploy: removing old releases failed", "dir", e.dir, "err", err)
	}
	if hasComposeIn(pruned) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		a.untagImages(ctx, pruned, rels)
		cancel()
	}
	a.changed()
}

// Apply applies p and reports its outcome (deploy.result). It returns without one when
// ctx ends first (syred is stopping): the state file keeps the operation, and Recover
// reports it once syred is back.
func (a *Applier) Apply(ctx context.Context, p protocol.DeployApply) {
	started := a.now().UTC()
	secrets := secretValues(p)
	fail := func(err error) {
		a.report(protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployFailed, Error: redact.Values(err.Error(), secrets),
			StartedAt: started, FinishedAt: a.now().UTC()})
	}
	if a.refusal != "" {
		fail(errors.New(a.refusal))
		return
	}
	e, err := validateApply(a.root, p)
	if err != nil {
		fail(err)
		return
	}
	unlock := a.lock(e)
	defer unlock()
	st, err := a.repair(ctx, e)
	if err != nil {
		if ctx.Err() == nil {
			fail(err)
		}
		return
	}
	st.Project, st.Environment = p.Project, p.Environment

	// The release runs here already, gated and up, with these secrets: nothing to do.
	if st.Current == p.ReleaseDir && st.Health != "" && st.Health != protocol.HealthFailed &&
		secretsLaidOut(e, p) && a.allActive(ctx, st.Units) {
		res := protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeploySucceeded, Health: st.Health, Services: st.Services, StartedAt: started}
		a.finish(e, &st, res, Record{DeployID: p.DeployID, Release: p.ReleaseDir, Before: st.Previous, State: protocol.DeploySucceeded})
		a.logger.Info("deploy: the release already runs here", "deploy", p.DeploySID, "release", p.ReleaseSID)
		return
	}
	if err := a.preflight(ctx); err != nil {
		if ctx.Err() == nil {
			fail(err)
		}
		return
	}

	// What a failure returns to: what runs now; for a release that runs already (its
	// units went down since), the one before it. With nothing running here, the hub's
	// previous release when it is still laid out (the state file was lost).
	from, fromPrev := st.Current, st.Previous
	if from == p.ReleaseDir {
		from, fromPrev = st.Previous, ""
	}
	if from == "" && p.Previous != nil && validSegment(p.Previous.ReleaseDir) && hasManifest(e, p.Previous.ReleaseDir) {
		from = p.Previous.ReleaseDir
	}
	st.Op = &Op{Kind: OpApply, DeployID: p.DeployID, Release: p.ReleaseDir, From: from, FromPrevious: fromPrev, Phase: PhaseFetching, StartedAt: started}
	a.save(e, st)
	a.sendStatus(p.DeployID, protocol.DeployApplying, "fetching the release")
	a.logger.Info("deploy: applying", "deploy", p.DeploySID, "release", p.ReleaseSID, "project", p.Project, "env", p.Environment, "from", from)

	m, err := a.layOut(ctx, e, p)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		a.finish(e, &st, protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployFailed,
			Error: redact.Values("laying out the release: "+err.Error(), secrets), StartedAt: started},
			Record{DeployID: p.DeployID, Release: p.ReleaseDir, Before: st.Current, State: protocol.DeployFailed})
		return
	}

	st.Op.Phase = PhaseSwitching
	a.save(e, st)
	a.sendStatus(p.DeployID, protocol.DeployApplying, "starting the services")
	switchedAt := a.now()
	if err := a.activate(ctx, e, &st, p.ReleaseDir, &m); err != nil {
		if ctx.Err() != nil {
			return
		}
		res := protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployFailed, StartedAt: started}
		res.Error, res.RolledBack = a.returnTo(ctx, e, &st, from, fromPrev, "starting the release: "+err.Error())
		res.Error = redact.Values(res.Error, secrets)
		a.finish(e, &st, res, Record{DeployID: p.DeployID, Release: p.ReleaseDir, Before: from, State: protocol.DeployFailed})
		return
	}
	if from != "" && from != p.ReleaseDir {
		st.Previous = from
	}
	st.Health, st.Services = "", nil
	st.Op.Phase = PhaseGating
	a.save(e, st)
	a.sendStatus(p.DeployID, protocol.DeployHealthCheck, "waiting for the services' health")

	out, err := a.gate(ctx, e, m.Services, switchedAt)
	if err != nil {
		return // syred is stopping: Recover finishes it
	}
	if out.passed() {
		st.Health, st.Services = out.Health, out.Services
		a.finish(e, &st, protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeploySucceeded, Health: out.Health,
			Services: out.Services, StartedAt: started},
			Record{DeployID: p.DeployID, Release: p.ReleaseDir, Before: from, State: protocol.DeploySucceeded})
		a.logger.Info("deploy: succeeded", "deploy", p.DeploySID, "release", p.ReleaseSID, "health", out.Health)
		return
	}

	// The gate failed: back to what ran before, with no one asked.
	tail := a.logTail(ctx, UnitName(e.project, e.environment, out.Failed), switchedAt, secrets)
	res := protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployRolledBack, Health: protocol.HealthFailed,
		Services: out.Services, LogTail: tail, StartedAt: started}
	res.Error, res.RolledBack = a.returnTo(ctx, e, &st, from, fromPrev, out.Error)
	res.Error = redact.Values(res.Error, secrets)
	if from == "" || !res.RolledBack {
		// A first release here is stopped, not rolled back to anything; a rollback that
		// did not take leaves the machine in no known release.
		res.State = protocol.DeployFailed
	}
	a.finish(e, &st, res, Record{DeployID: p.DeployID, Release: p.ReleaseDir, Before: from, State: res.State})
	a.logger.Warn("deploy: the health gate failed", "deploy", p.DeploySID, "release", p.ReleaseSID, "service", out.Failed,
		"back_on", from, "rolled_back", res.RolledBack)
}

// returnTo puts release from back (none: stops the environment's services) after a
// failed apply and returns the error to report and whether it took.
func (a *Applier) returnTo(ctx context.Context, e envDir, st *State, from, fromPrev, why string) (string, bool) {
	err := a.activate(ctx, e, st, from, nil)
	st.Previous, st.Health, st.Services = fromPrev, "", nil
	if err != nil {
		back := "returning to the previous release"
		if from == "" {
			back = "stopping the release"
		}
		return why + "; " + back + " failed too: " + err.Error(), false
	}
	return why, true
}

// Rollback returns the environment of deploy deployID to the release it ran before that
// deploy (deploy.rollback) and reports it. It is idempotent: an environment that already
// runs that release answers rolled_back again.
func (a *Applier) Rollback(ctx context.Context, d protocol.DeployRollback) {
	started := a.now().UTC()
	fail := func(msg string) {
		a.report(protocol.DeployResult{DeployID: d.DeployID, State: protocol.DeployFailed, Error: msg, StartedAt: started, FinishedAt: a.now().UTC()})
	}
	e, ok, err := a.findDeploy(d.DeployID)
	if err != nil {
		fail("reading what this machine runs: " + err.Error())
		return
	}
	if !ok {
		fail("this machine has no record of the deploy; nothing changed")
		return
	}
	unlock := a.lock(e)
	defer unlock()
	st, err := a.repair(ctx, e)
	if err != nil {
		if ctx.Err() == nil {
			fail(err.Error())
		}
		return
	}
	rec, ok := st.find(d.DeployID)
	if !ok {
		fail("this machine has no record of the deploy; nothing changed")
		return
	}
	res := protocol.DeployResult{DeployID: d.DeployID, State: protocol.DeployRolledBack, RolledBack: true, StartedAt: started}
	switch st.Current {
	case rec.Before:
		// Back already (its gate failed here, or this rollback ran before).
		a.finish(e, &st, res, Record{DeployID: rec.DeployID, Release: rec.Release, Before: rec.Before, State: protocol.DeployRolledBack})
		return
	case rec.Release:
	default:
		fail(fmt.Sprintf("this machine runs release %s now, neither the deploy's (%s) nor the one before it; nothing changed", cmpNone(st.Current), rec.Release))
		return
	}
	if err := a.preflight(ctx); err != nil {
		if ctx.Err() == nil {
			fail(err.Error())
		}
		return
	}
	st.Op = &Op{Kind: OpRollback, DeployID: d.DeployID, Release: rec.Before, From: st.Current, FromPrevious: st.Previous, Phase: PhaseSwitching, StartedAt: started}
	a.save(e, st)
	a.logger.Info("deploy: rolling back", "deploy_id", d.DeployID, "from", st.Current, "to", rec.Before, "reason", d.Reason)
	err = a.activate(ctx, e, &st, rec.Before, nil)
	if ctx.Err() != nil {
		return
	}
	st.Previous, st.Health, st.Services = rec.Release, "", nil
	if err != nil {
		res.State, res.RolledBack, res.Error = protocol.DeployFailed, false, "returning to the previous release failed: "+err.Error()
	}
	a.finish(e, &st, res, Record{DeployID: rec.DeployID, Release: rec.Release, Before: rec.Before, State: res.State})
}

func cmpNone(rel string) string {
	if rel == "" {
		return "(none)"
	}
	return rel
}

// findDeploy finds the environment that recorded deployID.
func (a *Applier) findDeploy(deployID string) (envDir, bool, error) {
	envs, err := environments(a.root)
	if err != nil {
		return envDir{}, false, err
	}
	for _, e := range envs {
		st, err := loadState(e)
		if err != nil {
			continue
		}
		if _, ok := st.find(deployID); ok {
			return e, true, nil
		}
		if st.Op != nil && st.Op.DeployID == deployID {
			return e, true, nil
		}
	}
	return envDir{}, false, nil
}

// Interrupted lists the deploys an operation was left in progress for (syred stopped
// midway): worker.hello reports them as active until Recover finished them.
func (a *Applier) Interrupted() []string {
	envs, err := environments(a.root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range envs {
		if st, err := loadState(e); err == nil && st.Op != nil {
			out = append(out, st.Op.DeployID)
		}
	}
	return out
}

// Recover finishes every operation a stopped syred left in progress: an apply puts the
// release that ran before back and reports the deploy failed; a rollback is done again;
// an outcome that was decided is sent again.
func (a *Applier) Recover(ctx context.Context) {
	envs, err := environments(a.root)
	if err != nil {
		a.logger.Error("deploy: listing deployed environments failed", "root", a.root, "err", err)
		return
	}
	for _, e := range envs {
		unlock := a.lock(e)
		if _, err := a.repair(ctx, e); err != nil && ctx.Err() == nil {
			a.logger.Error("deploy: repairing an interrupted deploy failed", "dir", e.dir, "err", err)
		}
		unlock()
	}
}

// repair loads an environment's state and finishes the operation a stopped syred left
// in it. Callers hold the environment's lock.
func (a *Applier) repair(ctx context.Context, e envDir) (State, error) {
	st, err := loadState(e)
	if err != nil || st.Op == nil {
		return st, err
	}
	op := *st.Op
	a.logger.Warn("deploy: finishing an operation syred left in progress", "dir", e.dir, "kind", op.Kind, "deploy_id", op.DeployID, "phase", op.Phase)
	res := protocol.DeployResult{DeployID: op.DeployID, StartedAt: op.StartedAt}
	rec := Record{DeployID: op.DeployID, Release: op.Release, Before: op.From}
	switch op.Phase {
	case PhaseDone:
		if op.Result != nil {
			a.report(*op.Result)
		}
		st.Op = nil
		a.save(e, st)
		return st, nil
	case PhaseFetching:
		if op.Kind == OpApply {
			res.State, res.Error = protocol.DeployFailed, "syred stopped while fetching the release; nothing changed here"
			rec.Before, rec.State = st.Current, protocol.DeployFailed
			a.finish(e, &st, res, rec)
			return st, nil
		}
	case PhaseSwitching, PhaseGating:
	}
	if err := a.preflight(ctx); err != nil {
		return st, err
	}
	switch op.Kind {
	case OpApply:
		res.State = protocol.DeployFailed
		res.Error, res.RolledBack = a.returnTo(ctx, e, &st, op.From, op.FromPrevious, "syred stopped while applying the release")
		if ctx.Err() != nil {
			return st, ctx.Err()
		}
		rec.State = protocol.DeployFailed
	case OpRollback:
		res.State, res.RolledBack = protocol.DeployRolledBack, true
		rec.Release, rec.Before = op.From, op.Release
		if err := a.activate(ctx, e, &st, op.Release, nil); err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			res.State, res.RolledBack, res.Error = protocol.DeployFailed, false, "returning to the previous release failed: "+err.Error()
		}
		st.Previous, st.Health, st.Services = op.From, "", nil
		rec.State = res.State
	}
	a.finish(e, &st, res, rec)
	return st, nil
}

// preflight checks that this machine can run services as user units that outlive its
// user's sessions: a systemd user manager, and lingering for the user (enabled when it
// is off and the user may; never with sudo).
func (a *Applier) preflight(ctx context.Context) error {
	if a.refusal != "" {
		return errors.New(a.refusal)
	}
	if a.unitDir == "" {
		return errors.New("cannot find the user's systemd unit directory (set HOME or XDG_CONFIG_HOME)")
	}
	if _, err := a.run.Run(ctx, "systemctl", "--user", "show-environment"); err != nil {
		return fmt.Errorf("no systemd user manager for %s: deployed services run as its user units (%w)", a.user, err)
	}
	linger := func() bool {
		out, err := a.run.Run(ctx, "loginctl", "show-user", a.user, "--property=Linger", "--value")
		return err == nil && strings.TrimSpace(string(out)) == "yes"
	}
	if linger() {
		return nil
	}
	_, err := a.run.Run(ctx, "loginctl", "enable-linger", a.user)
	if err == nil && linger() {
		a.logger.Info("deploy: enabled lingering, so deployed services outlive this user's sessions", "user", a.user)
		return nil
	}
	why := "it stayed off"
	if err != nil {
		why = err.Error()
	}
	return fmt.Errorf("lingering is off for %s, so its services would stop when it logs out, and `loginctl enable-linger %s` was refused (%s): run `sudo loginctl enable-linger %s` once on this machine",
		a.user, a.user, why, a.user)
}

// validateApply checks a deploy.apply before anything is touched and returns its
// environment's directory.
func validateApply(root string, p protocol.DeployApply) (envDir, error) {
	if p.DeployID == "" {
		return envDir{}, errors.New("deploy.apply without a deploy id")
	}
	if !validSegment(p.ReleaseDir) {
		return envDir{}, fmt.Errorf("release directory %q is not a plain name", p.ReleaseDir)
	}
	// The release's sid goes into its units' Environment= line (unitFile).
	if !releaseSID.MatchString(p.ReleaseSID) {
		return envDir{}, fmt.Errorf("release sid %q is not a plain id", p.ReleaseSID)
	}
	if p.Previous != nil && p.Previous.ReleaseDir != "" && !validSegment(p.Previous.ReleaseDir) {
		return envDir{}, fmt.Errorf("previous release directory %q is not a plain name", p.Previous.ReleaseDir)
	}
	e, err := environmentDir(root, p.Project, p.Environment)
	if err != nil {
		return envDir{}, err
	}
	if len(p.Services) == 0 {
		return envDir{}, errors.New("the release has no service")
	}
	var errs []error
	seen := map[string]bool{}
	for _, sv := range p.Services {
		where := "service " + sv.Name
		if !spec.ValidName(sv.Name) || seen[sv.Name] {
			errs = append(errs, fmt.Errorf("%s: not a valid, unique service name", where))
			continue
		}
		seen[sv.Name] = true
		switch sv.Kind {
		case protocol.ServiceBinary:
			if !validSegment(sv.Artifact.Name) {
				errs = append(errs, fmt.Errorf("%s: artifact %q is not a file name", where, sv.Artifact.Name))
			}
			if _, err := blob.ParseDigest(sv.Artifact.Digest); err != nil {
				errs = append(errs, fmt.Errorf("%s: artifact digest: %w", where, err))
			}
			if !strings.Contains(sv.Run, spec.BinToken) {
				errs = append(errs, fmt.Errorf("%s: run does not start the artifact (%s)", where, spec.BinToken))
			}
		case protocol.ServiceCompose:
			errs = append(errs, validateCompose(where, sv)...)
		case protocol.ServiceImage:
			errs = append(errs, fmt.Errorf("%s: an image service is deployed by a gitops environment's commit, not by syred", where))
		case protocol.ServiceStatic:
			errs = append(errs, fmt.Errorf("%s: syred does not deploy %s services yet", where, sv.Kind))
		default:
			errs = append(errs, fmt.Errorf("%s: unknown kind %q", where, sv.Kind))
		}
		if h := sv.Health; h != nil {
			if u, err := url.Parse(h.HTTP); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				errs = append(errs, fmt.Errorf("%s: health URL %q is not http(s)", where, h.HTTP))
			}
		}
		for _, k := range sv.Secrets.Keys() {
			if !envKey.MatchString(k) {
				errs = append(errs, fmt.Errorf("%s: secret key %q is not an environment variable name", where, k))
			}
		}
	}
	return e, errors.Join(errs...)
}

// releaseSID is a release's short id: nothing a unit file line would read as a
// separator, a quote, an escape, a specifier or a new line.
var releaseSID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// hasManifest reports whether release rel is laid out completely in e.
func hasManifest(e envDir, rel string) bool {
	_, err := os.Stat(filepath.Join(e.release(rel), manifestFile))
	return err == nil
}

// secretsLaidOut reports whether every service of p's release directory has p's secret
// set in its secrets file (and none when p gives it none): a release re-applied with
// changed secrets must be laid out and restarted, not taken as running already.
func secretsLaidOut(e envDir, p protocol.DeployApply) bool {
	for _, sv := range p.Services {
		raw, err := os.ReadFile(filepath.Join(e.release(p.ReleaseDir), sv.Name, secretsFile))
		if sv.SecretSet == "" && len(sv.Secrets) == 0 {
			if !errors.Is(err, fs.ErrNotExist) {
				return false
			}
			continue
		}
		want, werr := envFile(sv.Secrets)
		if err != nil || werr != nil || string(raw) != want {
			return false
		}
	}
	return true
}

// layOut puts p's release in its directory: each service's artifact (fetched unless a
// file with its digest is there), executable, and its secrets file, then the manifest.
func (a *Applier) layOut(ctx context.Context, e envDir, p protocol.DeployApply) (Manifest, error) {
	dir := e.release(p.ReleaseDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Manifest{}, err
	}
	// A release directory is touched when it is laid out: pruning keeps the newest.
	now := a.now()
	if err := os.Chtimes(dir, now, now); err != nil {
		return Manifest{}, err
	}
	var c Containers
	if hasCompose(p.Services) {
		var err error
		if c, err = a.containers(ctx); err != nil {
			return Manifest{}, err
		}
	}
	for _, sv := range p.Services {
		sdir := filepath.Join(dir, sv.Name)
		if err := os.MkdirAll(sdir, 0o700); err != nil {
			return Manifest{}, err
		}
		switch sv.Kind {
		case protocol.ServiceCompose:
			for _, im := range sv.Images {
				a.sendStatus(p.DeployID, protocol.DeployApplying, "loading image "+im.Name)
				if err := a.ensureImage(ctx, e, p.DeployID, p.ReleaseDir, im, c); err != nil {
					return Manifest{}, err
				}
			}
			if err := atomicfile.Write(filepath.Join(sdir, composeFile), []byte(sv.Compose), 0o600); err != nil {
				return Manifest{}, err
			}
		case protocol.ServiceBinary, protocol.ServiceStatic, protocol.ServiceImage:
			bin := filepath.Join(sdir, sv.Artifact.Name)
			if !hasBlob(bin, sv.Artifact.Digest) {
				a.sendStatus(p.DeployID, protocol.DeployApplying, "fetching "+sv.Artifact.Name)
				if _, err := a.download(ctx, p.DeployID, sv.Artifact.Digest, bin); err != nil {
					return Manifest{}, fmt.Errorf("fetching %s: %w", sv.Artifact.Name, err)
				}
			}
			if err := os.Chmod(bin, 0o755); err != nil {
				return Manifest{}, err
			}
		}
		if sv.SecretSet != "" || len(sv.Secrets) > 0 {
			if err := writeSecrets(sdir, sv.Secrets); err != nil {
				return Manifest{}, fmt.Errorf("writing %s's secrets: %w", sv.Name, err)
			}
		} else if err := os.Remove(filepath.Join(sdir, secretsFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Manifest{}, err
		}
	}
	m := Manifest{ReleaseID: p.ReleaseID, ReleaseSID: p.ReleaseSID, Project: p.Project, Environment: p.Environment, Services: p.Services}
	if err := writeManifest(e, p.ReleaseDir, m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// hasBlob reports whether path holds the bytes of digest.
func hasBlob(path, digest string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() {
		if err := f.Close(); err != nil {
			slog.Debug("deploy: closing an artifact failed", "path", path, "err", err)
		}
	}()
	d, _, err := blob.DigestReader(f)
	return err == nil && string(d) == digest
}

// activate makes release rel (with manifest m, read when nil; "" for none) what the
// environment runs: units of services it no longer has are stopped, disabled and
// removed; its services' units are written; the current link is switched; systemd
// reloads; each unit is enabled and restarted. It records the switch in st (the caller
// saves it). Every step runs whatever failed before it, so a second activate repairs a
// half-done one.
func (a *Applier) activate(ctx context.Context, e envDir, st *State, rel string, m *Manifest) error {
	var man Manifest
	if rel != "" {
		if m != nil {
			man = *m
		} else {
			var err error
			if man, err = readManifest(e, rel); err != nil {
				return fmt.Errorf("release %s is not on this machine any more: %w", rel, err)
			}
		}
	}
	units := unitNames(e, man)
	var c Containers
	if hasCompose(man.Services) {
		var err error
		if c, err = a.containers(ctx); err != nil {
			return err
		}
	}
	// Compose projects come down with the file that started them, before the link moves.
	a.stopCompose(ctx, e, st)
	var errs []error
	systemctl := func(args ...string) error {
		_, err := a.run.Run(ctx, "systemctl", append([]string{"--user"}, args...)...)
		return err
	}
	for _, u := range st.Units {
		if slices.Contains(units, u) {
			continue
		}
		if err := systemctl("disable", "--now", u); err != nil {
			a.logger.Warn("deploy: stopping a unit failed", "unit", u, "err", err)
		}
		if err := os.Remove(filepath.Join(a.unitDir, u)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := os.MkdirAll(a.unitDir, 0o755); err != nil {
		return err
	}
	for _, sv := range man.Services {
		u := UnitName(e.project, e.environment, sv.Name)
		text := unitFile(e, sv, man.ReleaseSID, a.oomScoreAdj(ctx))
		if sv.Kind == protocol.ServiceCompose {
			text = composeUnit(e, sv, man.ReleaseSID, a.oomScoreAdj(ctx), c)
		}
		if err := atomicfile.Write(filepath.Join(a.unitDir, u), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := switchCurrent(e, rel); err != nil {
		return err
	}
	st.Current, st.Units, st.Since = rel, units, a.now().UTC()
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	for _, u := range units {
		if err := systemctl("enable", u); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := systemctl("restart", u); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// allActive reports whether every unit is active (false for none).
func (a *Applier) allActive(ctx context.Context, units []string) bool {
	if len(units) == 0 {
		return false
	}
	for _, u := range units {
		if a.unitState(ctx, u) != "active" {
			return false
		}
	}
	return true
}
