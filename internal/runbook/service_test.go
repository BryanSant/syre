package runbook_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/runbook/runbooksql"
	"github.com/BryanSant/syre/internal/store/sqlite"
	wrunbook "github.com/BryanSant/syre/internal/worker/runbook"
)

// The runbook domain against fakes of everything outside it (the legacy core's projects
// and machines, the deploy domain's environments, the fleet), over its own SQLite store.

type sentMsg struct {
	machine, msgType string
	payload          any
}

type fakeFleet struct {
	mu       sync.Mutex
	queues   []fleet.Queue
	handlers map[string]fleet.Handler
	watchers map[string]fleet.Watcher
	sent     []sentMsg
}

func (f *fakeFleet) AddQueue(q fleet.Queue) { f.queues = append(f.queues, q) }
func (f *fakeFleet) Kick()                  {}
func (f *fakeFleet) Send(machine, msgType string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMsg{machine, msgType, payload})
	return nil
}
func (f *fakeFleet) Reply(context.Context, fleet.Link, string, any) error { return nil }
func (f *fakeFleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }
func (f *fakeFleet) Handle(msgType string, h fleet.Handler)               { f.handlers[msgType] = h }
func (f *fakeFleet) HandleFrame(byte, fleet.FrameHandler)                 {}
func (f *fakeFleet) Watch(kind string, w fleet.Watcher)                   { f.watchers[kind] = w }
func (f *fakeFleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	return fleet.Machine{ID: id, Name: "box-" + id}, true
}

func (f *fakeFleet) deliver(t *testing.T, machine, msgType string, payload any) {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	f.handlers[msgType](context.Background(), fleet.Link{Machine: machine, Seq: 1}, env)
}

func (f *fakeFleet) take(msgType string) []sentMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, rest []sentMsg
	for _, m := range f.sent {
		if m.msgType == msgType {
			out = append(out, m)
		} else {
			rest = append(rest, m)
		}
	}
	f.sent = rest
	return out
}

// placer places every ask on the machine it requires.
type placer struct{ asks []fleet.Ask }

func (p *placer) Place(_ context.Context, ask fleet.Ask, start func(fleet.Placement) bool) bool {
	p.asks = append(p.asks, ask)
	return start(fleet.Placement{Machine: fleet.Machine{ID: ask.Requires.Machine}})
}

type fakeProjects struct{}

func (fakeProjects) Project(_ context.Context, id string) (runbook.Project, error) {
	if id != "proj-1" {
		return runbook.Project{}, fmt.Errorf("%w: project %s", runbook.ErrNotFound, id)
	}
	return runbook.Project{ID: id, Name: "Factory"}, nil
}
func (p fakeProjects) FindProject(ctx context.Context, ref string) (runbook.Project, error) {
	if ref == "Factory" {
		ref = "proj-1"
	}
	return p.Project(ctx, ref)
}
func (fakeProjects) FindRepo(_ context.Context, _, ref string) (runbook.Repo, error) {
	if ref == "infra" || ref == "repo-infra" {
		return runbook.Repo{ID: "repo-infra", Name: "infra"}, nil
	}
	return runbook.Repo{}, fmt.Errorf("%w: repo %s", runbook.ErrNotFound, ref)
}

type fakeEnvs map[string]runbook.Environment

func (e fakeEnvs) Environment(_ context.Context, _, ref string) (runbook.Environment, error) {
	for _, env := range e {
		if env.ID == ref || env.Name == ref {
			return env, nil
		}
	}
	return runbook.Environment{}, fmt.Errorf("%w: environment %s", runbook.ErrNotFound, ref)
}

// SecretValues: every environment has the secret set "infra" with a cloud token.
func (e fakeEnvs) SecretValues(_ context.Context, envID, name string) (map[string]string, error) {
	if name != "infra" {
		return nil, fmt.Errorf("%w: secret set %s", runbook.ErrNotFound, name)
	}
	return map[string]string{"CLOUD_TOKEN": "tok-" + envID}, nil
}

// fakeMachines: m-stage and m-prod are Ubuntu 24.04 targets, m-deb Debian 12, m-dev a
// prover (Podman) when provers is set.
type fakeMachines struct{ provers bool }

func (fakeMachines) Machine(_ context.Context, id string) (runbook.Machine, error) {
	switch id {
	case "m-stage", "m-prod":
		return runbook.Machine{ID: id, Name: id, OS: "linux", Arch: "amd64", Distro: "ubuntu", Version: "24.04"}, nil
	case "m-deb":
		return runbook.Machine{ID: id, Name: id, OS: "linux", Arch: "amd64", Distro: "debian", Version: "12"}, nil
	case "m-mystery":
		return runbook.Machine{ID: id, Name: id, OS: "linux", Arch: "amd64"}, nil
	}
	return runbook.Machine{}, fmt.Errorf("%w: machine %s", runbook.ErrNotFound, id)
}

func (f fakeMachines) Provers(context.Context) ([]runbook.Machine, error) {
	if !f.provers {
		return nil, nil
	}
	return []runbook.Machine{{ID: "m-dev", Name: "dev", OS: "linux", Arch: "amd64", ProofBackends: []string{"podman"}}}, nil
}

type world struct {
	svc   *runbook.Service
	fleet *fakeFleet
	bus   *events.Bus
	envs  fakeEnvs
	mu    sync.Mutex
	got   []runbook.ApplicationFinished
	asked []runbook.ApplicationRequested
}

func newWorld(t *testing.T, provers bool) *world {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	bus := events.New(ob, nil)
	ff := &fakeFleet{handlers: map[string]fleet.Handler{}, watchers: map[string]fleet.Watcher{}}
	w := &world{fleet: ff, bus: bus, envs: fakeEnvs{
		"staging":    {ID: "env-stage", Name: "staging", ProjectID: "proj-1", Targets: []string{"m-stage"}},
		"production": {ID: "env-prod", Name: "production", ProjectID: "proj-1", Production: true, RequiresApproval: true, Targets: []string{"m-prod"}},
	}}
	w.svc = runbook.New(runbook.Deps{Store: runbooksql.New(db.DB(), ob), Projects: fakeProjects{}, Environments: w.envs,
		Machines: fakeMachines{provers: provers}, Fleet: ff, Events: bus})
	events.On(bus, "runbook.record-revision", w.svc.OnRunFinished)
	events.On(bus, "test.finished", func(_ context.Context, _ events.Meta, ev runbook.ApplicationFinished) error {
		w.mu.Lock()
		w.got = append(w.got, ev)
		w.mu.Unlock()
		return nil
	})
	events.On(bus, "test.requested", func(_ context.Context, _ events.Meta, ev runbook.ApplicationRequested) error {
		w.mu.Lock()
		w.asked = append(w.asked, ev)
		w.mu.Unlock()
		return nil
	})
	return w
}

func (w *world) flush(t *testing.T) {
	t.Helper()
	for range 3 {
		if err := w.bus.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (w *world) schedule(t *testing.T) *placer {
	t.Helper()
	p := &placer{}
	for _, q := range w.fleet.queues {
		q.Schedule(context.Background(), p)
	}
	return p
}

const hostFile = `
[[step]]
name = "packages"
check = "command -v caddy"
apply = ".syre/host/packages.sh"

[[step]]
name = "firewall"
check = "ufw status | grep -q active"
apply = ".syre/host/firewall.sh"
privileged = true
`

const plainHost = `
[[step]]
name = "dotfiles"
check = "test -f ~/.profile.d/syre"
apply = ".syre/host/dotfiles.sh"
`

// land publishes a passed default-branch run of infra at sha carrying a runbook.
func (w *world) land(t *testing.T, sha, host string, scripts map[string]string) {
	t.Helper()
	if err := w.bus.Publish(context.Background(), pipeline.RunFinished{RunID: "run-" + sha, RunSID: "pl" + sha, ProjectID: "proj-1",
		RepoID: "repo-infra", Repo: "infra", Ref: "main", SHA: sha, DefaultBranch: true, State: protocol.PipelinePassed,
		HostFile: host, HostScripts: scripts}); err != nil {
		t.Fatal(err)
	}
	w.flush(t)
}

func scripts(firewall string) map[string]string {
	return map[string]string{".syre/host/packages.sh": "apt-get install -y caddy\n", ".syre/host/firewall.sh": firewall}
}

// prove answers the proof the domain sent with state.
func (w *world) prove(t *testing.T, state protocol.ProofState, msg string) protocol.RunbookProve {
	t.Helper()
	w.schedule(t)
	sent := w.fleet.take(protocol.MsgRunbookProve)
	if len(sent) != 1 || sent[0].machine != "m-dev" {
		t.Fatalf("prove sent = %+v", sent)
	}
	p := sent[0].payload.(protocol.RunbookProve)
	w.fleet.deliver(t, "m-dev", protocol.MsgRunbookProof, protocol.RunbookProof{ProofID: p.ProofID, State: state, Backend: "podman", Error: msg,
		First: []protocol.RunbookStepReport{{Name: "packages", Outcome: protocol.RunbookStepApplied}}})
	w.flush(t)
	return p
}

// applyOn answers the runbook.apply sent to machine with outcome.
func (w *world) applyOn(t *testing.T, machine string, outcome protocol.RunbookOutcome) protocol.RunbookApply {
	t.Helper()
	p := w.schedule(t)
	sent := w.fleet.take(protocol.MsgRunbookApply)
	if len(sent) != 1 || sent[0].machine != machine {
		t.Fatalf("apply sent = %+v (asks %+v)", sent, p.asks)
	}
	if ask := p.asks[len(p.asks)-1]; ask.Work != protocol.WorkDeploy || ask.Requires.Machine != machine {
		t.Fatalf("apply ask = %+v", ask)
	}
	ap := sent[0].payload.(protocol.RunbookApply)
	w.fleet.deliver(t, machine, protocol.MsgRunbookStep, protocol.RunbookStepReport{ApplicationID: ap.ApplicationID, Index: 0, Name: ap.Steps[0].Name,
		Outcome: protocol.RunbookStepRunning})
	res := protocol.RunbookResult{ApplicationID: ap.ApplicationID, Outcome: outcome}
	for i, s := range ap.Steps {
		res.Steps = append(res.Steps, protocol.RunbookStepReport{Index: i, Name: s.Name, Outcome: protocol.RunbookStepApplied})
	}
	if outcome == protocol.RunbookFailed {
		res.Error = "step packages failed: the script exited 100"
	}
	w.fleet.deliver(t, machine, protocol.MsgRunbookResult, res)
	w.flush(t)
	return ap
}

func TestRevisionsAreRecordedFromReviewedCommits(t *testing.T) {
	w := newWorld(t, true)
	ctx := context.Background()
	// Not the default branch, a failed run: nothing.
	for _, ev := range []pipeline.RunFinished{
		{RunID: "r1", ProjectID: "proj-1", RepoID: "repo-infra", Repo: "infra", SHA: "aaa", State: protocol.PipelinePassed, HostFile: hostFile, HostScripts: scripts("ufw enable\n")},
		{RunID: "r2", ProjectID: "proj-1", RepoID: "repo-infra", Repo: "infra", SHA: "bbb", DefaultBranch: true, State: protocol.PipelineFailed, HostFile: hostFile, HostScripts: scripts("ufw enable\n")},
	} {
		if err := w.bus.Publish(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	w.flush(t)
	if list, err := w.svc.Runbooks(ctx, "Factory"); err != nil || len(list) != 0 {
		t.Fatalf("runbooks = %+v, %v", list, err)
	}
	// A missing script: recorded with a problem, and not applicable.
	w.land(t, "ccc", hostFile, map[string]string{".syre/host/packages.sh": "x"})
	list, err := w.svc.Runbooks(ctx, "Factory")
	if err != nil || len(list) != 1 || !strings.Contains(list[0].Revision.Problem, "firewall.sh is not in the commit") {
		t.Fatalf("runbooks = %+v, %v", list, err)
	}
	if _, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"}); !errors.Is(err, runbook.ErrInvalid) {
		t.Fatalf("apply a broken runbook: %v", err)
	}
	// A skipped run (no pipeline) of a later commit records it too; the digest pins every script.
	if err := w.bus.Publish(ctx, pipeline.RunFinished{RunID: "r4", ProjectID: "proj-1", RepoID: "repo-infra", Repo: "infra", SHA: "ddd",
		DefaultBranch: true, State: protocol.PipelineSkipped, HostFile: hostFile, HostScripts: scripts("ufw enable\n")}); err != nil {
		t.Fatal(err)
	}
	w.flush(t)
	list, _ = w.svc.Runbooks(ctx, "Factory")
	rev := list[0].Revision
	if rev.SHA != "ddd" || rev.Problem != "" || !rev.Privileged || len(rev.Scripts) != 2 || len(rev.Steps) != 2 || rev.Scripts[0].Content != "" {
		t.Fatalf("revision = %+v", rev)
	}
	if want := runbook.BuildRevision(hostFile, scripts("ufw enable\n")).Digest; rev.Digest != want ||
		runbook.BuildRevision(hostFile, scripts("ufw enable # changed\n")).Digest == want {
		t.Fatal("the digest does not pin the scripts")
	}
	if rev.Scripts[1].Digest != wrunbook.Digest([]byte("ufw enable\n")) {
		t.Fatalf("script digest = %s", rev.Scripts[1].Digest)
	}
}

func TestPrivilegedRunbookNeedsAGrantScopedToItsDigest(t *testing.T) {
	w := newWorld(t, true)
	ctx := context.Background()
	w.land(t, "a1", hostFile, scripts("ufw allow 443\nufw enable\n"))

	app, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if err != nil || app.State != runbook.StateProving || app.SID[:2] != "ap" {
		t.Fatalf("apply = %+v, %v", app, err)
	}
	// Asked again while live: the same application.
	again, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if err != nil || again.ID != app.ID {
		t.Fatalf("again = %+v, %v", again, err)
	}
	p := w.prove(t, protocol.ProofPassed, "")
	if p.Image != "docker.io/library/ubuntu:24.04" || p.Arch != "amd64" || len(p.Scripts) != 2 || p.Scripts[1].Content == "" {
		t.Fatalf("prove = %+v", p)
	}
	if err := wrunbook.VerifyScripts(p.Steps, p.Scripts); err != nil {
		t.Fatalf("the proof's scripts do not verify: %v", err)
	}
	app, _ = w.svc.Application(ctx, app.SID)
	if app.State != runbook.StateAwaitingApproval || !slices.Equal(app.Reasons, []runbook.Reason{runbook.ReasonPrivileged}) {
		t.Fatalf("after the proof = %+v", app)
	}
	if len(w.asked) != 1 {
		t.Fatalf("approval requested events = %+v", w.asked)
	}
	// The card of a first apply shows every file whole, and the proof.
	card, err := w.svc.Card(ctx, app.SID)
	if err != nil {
		t.Fatal(err)
	}
	if card.Against != nil || len(card.Files) != 3 || card.Files[0].Path != ".syre/host.toml" || card.Unproven != "" {
		t.Fatalf("card = %+v", card)
	}
	for _, f := range card.Files {
		if f.Change != runbook.ChangeAdded || f.Content == "" {
			t.Fatalf("first apply file = %+v", f)
		}
		if f.Path == ".syre/host/firewall.sh" && !f.Privileged {
			t.Fatalf("firewall.sh not marked privileged")
		}
	}
	if len(card.Application.Proofs) != 1 || card.Application.Proofs[0].State != protocol.ProofPassed {
		t.Fatalf("card proofs = %+v", card.Application.Proofs)
	}
	if _, err := w.svc.Approve(ctx, app.SID, ""); !errors.Is(err, runbook.ErrInvalid) {
		t.Fatalf("approve without a person: %v", err)
	}
	if _, err := w.svc.Approve(ctx, app.SID, "ann"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.svc.Approve(ctx, app.SID, "ann"); !errors.Is(err, runbook.ErrConflict) {
		t.Fatalf("approve twice: %v", err)
	}
	ap := w.applyOn(t, "m-stage", protocol.RunbookSucceeded)
	if ap.Digest != app.Digest || len(ap.Steps) != 2 || !ap.Steps[1].Privileged {
		t.Fatalf("apply = %+v", ap)
	}
	app, _ = w.svc.Application(ctx, app.SID)
	if app.State != runbook.StateSucceeded || app.Approver != "ann" || app.Targets[0].State != runbook.TargetSucceeded || len(app.Targets[0].Steps) != 2 {
		t.Fatalf("applied = %+v", app)
	}
	if len(w.got) != 1 || w.got[0].State != runbook.StateSucceeded {
		t.Fatalf("finished events = %+v", w.got)
	}

	// The same digest again in the same environment: the grant covers it.
	app2, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	if app2, _ = w.svc.Application(ctx, app2.SID); app2.State != runbook.StateQueued {
		t.Fatalf("granted digest = %+v (the passed proof is reused)", app2)
	}
	w.applyOn(t, "m-stage", protocol.RunbookSucceeded)

	// One changed byte of a script: a new digest, a new proof, a new approval; the card
	// shows the diff against what was applied.
	w.land(t, "a2", hostFile, scripts("ufw allow 443\nufw allow 22\nufw enable\n"))
	app3, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	w.prove(t, protocol.ProofPassed, "")
	if app3, _ = w.svc.Application(ctx, app3.SID); app3.State != runbook.StateAwaitingApproval {
		t.Fatalf("changed script = %+v", app3)
	}
	card, _ = w.svc.Card(ctx, app3.SID)
	if card.Against == nil || card.Against.SHA != "a1" {
		t.Fatalf("card against = %+v", card.Against)
	}
	changes := map[string]runbook.FileChange{}
	for _, f := range card.Files {
		changes[f.Path] = f
	}
	fw := changes[".syre/host/firewall.sh"]
	if fw.Change != runbook.ChangeChanged || !strings.Contains(fw.Diff, "+ufw allow 22") || fw.Content != "" {
		t.Fatalf("firewall change = %+v", fw)
	}
	if changes[".syre/host.toml"].Change != runbook.ChangeUnchanged || changes[".syre/host/packages.sh"].Change != runbook.ChangeUnchanged {
		t.Fatalf("unchanged files = %+v", changes)
	}

	// A grant is per environment: production needs its own (and its policy asks anyway).
	w.svc.Deny(ctx, app3.SID, "ann", "not now") //nolint:errcheck // checked below by state
	if app3, _ = w.svc.Application(ctx, app3.SID); app3.State != runbook.StateCanceled || !strings.Contains(app3.Error, "not now") {
		t.Fatalf("denied = %+v", app3)
	}
	prod, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "production", Requester: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	if prod, _ = w.svc.Application(ctx, prod.SID); prod.State != runbook.StateAwaitingApproval ||
		!slices.Equal(prod.Reasons, []runbook.Reason{runbook.ReasonPrivileged, runbook.ReasonEnvironment}) {
		t.Fatalf("production = %+v", prod)
	}
}

func TestPlainRunbookOnStagingNeedsNoApprovalButProductionFollowsItsPolicy(t *testing.T) {
	w := newWorld(t, true)
	ctx := context.Background()
	w.land(t, "b1", plainHost, map[string]string{".syre/host/dotfiles.sh": "mkdir -p ~/.profile.d && touch ~/.profile.d/syre\n"})
	app, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "orchestrator"})
	if err != nil {
		t.Fatal(err)
	}
	w.prove(t, protocol.ProofPassed, "")
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateQueued {
		t.Fatalf("staging = %+v", app)
	}
	w.applyOn(t, "m-stage", protocol.RunbookSucceeded)

	prod, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "production", Requester: "orchestrator"})
	if err != nil {
		t.Fatal(err)
	}
	if prod, _ = w.svc.Application(ctx, prod.SID); prod.State != runbook.StateAwaitingApproval || !slices.Equal(prod.Reasons, []runbook.Reason{runbook.ReasonEnvironment}) {
		t.Fatalf("production = %+v", prod)
	}
	// An environment that opts out of approval runs it.
	env := w.envs["production"]
	env.RequiresApproval = false
	w.envs["production"] = env
	w.svc.Deny(ctx, prod.SID, "ann", "") //nolint:errcheck // a new application follows
	prod, _ = w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "production", Requester: "orchestrator"})
	if prod, _ = w.svc.Application(ctx, prod.SID); prod.State != runbook.StateQueued {
		t.Fatalf("production without approval = %+v", prod)
	}
}

func TestProofIsRequiredAndNeverSkipped(t *testing.T) {
	ctx := context.Background()

	// No machine can make a guest: the proof is unavailable and a person decides, even on
	// staging for a plain runbook; the card says so.
	w := newWorld(t, false)
	w.land(t, "c1", plainHost, map[string]string{".syre/host/dotfiles.sh": "true\n"})
	app, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateAwaitingApproval || !slices.Equal(app.Reasons, []runbook.Reason{runbook.ReasonUnproven}) {
		t.Fatalf("unproven = %+v", app)
	}
	if w.schedule(t); len(w.fleet.take(protocol.MsgRunbookProve)) != 0 {
		t.Fatal("a proof was sent with no prover")
	}
	card, _ := w.svc.Card(ctx, app.SID)
	if !strings.Contains(card.Unproven, "no machine of the fleet can make a disposable guest") || card.Application.Proofs[0].State != protocol.ProofUnavailable {
		t.Fatalf("card = %+v", card)
	}

	// A target whose OS is unknown cannot be proven either.
	w = newWorld(t, true)
	w.envs["staging"] = runbook.Environment{ID: "env-stage", Name: "staging", ProjectID: "proj-1", Targets: []string{"m-mystery"}}
	w.land(t, "c2", plainHost, map[string]string{".syre/host/dotfiles.sh": "true\n"})
	app, _ = w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateAwaitingApproval {
		t.Fatalf("unknown OS = %+v", app)
	}
	card, _ = w.svc.Card(ctx, app.SID)
	if !strings.Contains(card.Unproven, "does not report its Linux distribution") {
		t.Fatalf("card = %+v", card.Unproven)
	}

	// A proof that fails fails the application; nothing is sent to a target.
	w = newWorld(t, true)
	w.envs["staging"] = runbook.Environment{ID: "env-stage", Name: "staging", ProjectID: "proj-1", Targets: []string{"m-stage", "m-deb"}}
	w.land(t, "c3", plainHost, map[string]string{".syre/host/dotfiles.sh": "true\n"})
	app, _ = w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	// Two targets of two OSes: two proofs.
	w.schedule(t)
	sent := w.fleet.take(protocol.MsgRunbookProve)
	if len(sent) != 2 {
		t.Fatalf("proofs sent = %d", len(sent))
	}
	images := []string{sent[0].payload.(protocol.RunbookProve).Image, sent[1].payload.(protocol.RunbookProve).Image}
	slices.Sort(images)
	if !slices.Equal(images, []string{"docker.io/library/debian:12", "docker.io/library/ubuntu:24.04"}) {
		t.Fatalf("images = %v", images)
	}
	for _, s := range sent {
		p := s.payload.(protocol.RunbookProve)
		state, msg := protocol.ProofPassed, ""
		if strings.Contains(p.Image, "debian") {
			state, msg = protocol.ProofFailed, "second pass: not idempotent"
		}
		w.fleet.deliver(t, "m-dev", protocol.MsgRunbookProof, protocol.RunbookProof{ProofID: p.ProofID, State: state, Error: msg})
	}
	w.flush(t)
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateFailed || !strings.Contains(app.Error, "debian:12") {
		t.Fatalf("failed proof = %+v", app)
	}
	if w.schedule(t); len(w.fleet.take(protocol.MsgRunbookApply)) != 0 {
		t.Fatal("applied after a failed proof")
	}
	// Asking again for the same digest fails at once (the failed proof stands).
	again, _ := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	if again, _ = w.svc.Application(ctx, again.SID); again.State != runbook.StateFailed {
		t.Fatalf("again = %+v", again)
	}

	// A refused proof is placed again; three refusals end it in error.
	w = newWorld(t, true)
	w.land(t, "c4", plainHost, map[string]string{".syre/host/dotfiles.sh": "true\n"})
	app, _ = w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	for range runbook.MaxRefusals {
		w.schedule(t)
		p := w.fleet.take(protocol.MsgRunbookProve)[0].payload.(protocol.RunbookProve)
		w.fleet.deliver(t, "m-dev", protocol.MsgRunbookProof, protocol.RunbookProof{ProofID: p.ProofID, State: protocol.ProofError, Refused: true, Error: "drained"})
	}
	w.flush(t)
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateFailed || !strings.Contains(app.Error, "refused it 3 times") {
		t.Fatalf("refused = %+v", app)
	}
}

func TestAFailedTargetFailsTheApplication(t *testing.T) {
	w := newWorld(t, true)
	ctx := context.Background()
	w.envs["staging"] = runbook.Environment{ID: "env-stage", Name: "staging", ProjectID: "proj-1", Targets: []string{"m-stage"}}
	w.land(t, "d1", plainHost, map[string]string{".syre/host/dotfiles.sh": "false\n"})
	app, _ := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	w.prove(t, protocol.ProofPassed, "")
	w.applyOn(t, "m-stage", protocol.RunbookFailed)
	app, _ = w.svc.Application(ctx, app.SID)
	if app.State != runbook.StateFailed || !strings.Contains(app.Error, "box-m-stage: step packages failed") {
		t.Fatalf("failed = %+v", app)
	}

	// A target its machine lost (syred restarted) fails when the machine catches up.
	app, _ = w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "staging", Requester: "ann"})
	w.schedule(t)
	if len(w.fleet.take(protocol.MsgRunbookApply)) != 1 {
		t.Fatal("not sent")
	}
	w.fleet.watchers[runbook.ActiveKind].Linked(ctx, fleet.Link{Machine: "m-stage", Seq: 2}, nil)
	w.fleet.watchers[runbook.ActiveKind].Current(ctx, fleet.Link{Machine: "m-stage", Seq: 2})
	if app, _ = w.svc.Application(ctx, app.SID); app.State != runbook.StateFailed || !strings.Contains(app.Error, "lost the runbook") {
		t.Fatalf("lost = %+v", app)
	}
}

func TestUnifiedDiff(t *testing.T) {
	d := runbook.UnifiedDiff("a.sh", "one\ntwo\nthree\n", "one\n2\nthree\nfour\n")
	want := "--- a/a.sh\n+++ b/a.sh\n@@ -1,3 +1,4 @@\n one\n-two\n+2\n three\n+four"
	if d != want {
		t.Fatalf("diff =\n%s\nwant\n%s", d, want)
	}
	if runbook.UnifiedDiff("a", "x", "x") != "" {
		t.Fatal("equal files have a diff")
	}
}

const tofuHost = `
[[step]]
name = "dns"
kind = "tofu"
dir = "infra/dns"
vars = { zone = "example.com" }
backend = { bucket = "tfstate" }
secrets = "infra"
`

// A runbook with a tofu step that needs a person first plans on its targets (the secret
// set's values go to the target in that message only); the card shows each target's plan;
// once approved, the apply runs. The revision pins the module's files.
func TestTofuStepsArePlannedBeforeApproval(t *testing.T) {
	w := newWorld(t, true)
	ctx := context.Background()
	files := map[string]string{"infra/dns/main.tf": "resource \"x\" \"y\" {}\n", "infra/dns/.terraform.lock.hcl": "# lock\n"}
	w.land(t, "aaa", tofuHost, files)
	list, err := w.svc.Runbooks(ctx, "Factory")
	if err != nil || len(list) != 1 || list[0].Revision.Problem != "" || len(list[0].Revision.Scripts) != 2 || list[0].Revision.Privileged {
		t.Fatalf("runbooks = %+v %v", list, err)
	}
	if st := list[0].Revision.Steps[0]; st.Kind != protocol.RunbookStepTofu || st.Tofu == nil || st.Tofu.Dir != "infra/dns" ||
		st.Tofu.Vars["zone"] != "example.com" || st.Tofu.Secrets != nil {
		t.Fatalf("tofu step %+v", st)
	}
	if rev := runbook.BuildRevision(tofuHost, map[string]string{"infra/dns/README.md": "x"}); !strings.Contains(rev.Problem, "no .tf file") {
		t.Fatalf("a module without .tf: %q", rev.Problem)
	}
	app, err := w.svc.Apply(ctx, runbook.Request{Project: "Factory", Repo: "infra", Environment: "production", Requester: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	pr := w.prove(t, protocol.ProofPassed, "")
	if pr.Steps[0].Tofu.Secrets != nil {
		t.Fatal("a proof carried secret values")
	}
	if app, _ = w.svc.Application(ctx, app.ID); app.State != runbook.StatePlanning {
		t.Fatalf("state %s, want planning", app.State)
	}
	// The plan pass: Plan set, the secret set's values in the message.
	w.schedule(t)
	sent := w.fleet.take(protocol.MsgRunbookApply)
	if len(sent) != 1 || sent[0].machine != "m-prod" {
		t.Fatalf("plan sent %+v", sent)
	}
	plan := sent[0].payload.(protocol.RunbookApply)
	if !plan.Plan || plan.Steps[0].Tofu.Secrets["CLOUD_TOKEN"] != "tok-env-prod" || len(plan.Scripts) != 2 {
		t.Fatalf("plan pass %+v", plan)
	}
	w.fleet.deliver(t, "m-prod", protocol.MsgRunbookResult, protocol.RunbookResult{ApplicationID: plan.ApplicationID, Outcome: protocol.RunbookSucceeded,
		Steps: []protocol.RunbookStepReport{{Index: 0, Name: "dns", Outcome: protocol.RunbookStepPlanned, Exit: 2,
			Plan: "Plan: 1 to add, 0 to change, 0 to destroy."}}})
	w.flush(t)
	app, _ = w.svc.Application(ctx, app.ID)
	if app.State != runbook.StateAwaitingApproval || app.Targets[0].State != runbook.TargetWaiting || len(app.Targets[0].Plan) != 1 {
		t.Fatalf("after the plan: %+v", app)
	}
	card, err := w.svc.Card(ctx, app.SID)
	if err != nil || len(card.Plans) != 1 || !strings.Contains(card.Plans[0].Steps[0].Plan, "1 to add") || card.Plans[0].Machine == "" {
		t.Fatalf("card plans %+v %v", card.Plans, err)
	}
	if len(w.asked) != 1 {
		t.Fatalf("approval requested %d times", len(w.asked))
	}
	if _, err := w.svc.Approve(ctx, app.SID, "bob"); err != nil {
		t.Fatal(err)
	}
	ap := w.applyOn(t, "m-prod", protocol.RunbookSucceeded)
	if ap.Plan || ap.Steps[0].Tofu.Secrets["CLOUD_TOKEN"] != "tok-env-prod" {
		t.Fatalf("apply %+v", ap)
	}
	app, _ = w.svc.Application(ctx, app.ID)
	if app.State != runbook.StateSucceeded || len(app.Targets[0].Plan) != 1 {
		t.Fatalf("after the apply: %+v", app)
	}
}
