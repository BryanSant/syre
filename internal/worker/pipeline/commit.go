package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	deployspec "github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
	runbookspec "github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/launch"
)

// A pipeline run at a commit (docs/design/factory.md, "Pipeline runs"): syred resolves
// the commit in a checkout of the repo (fetching it when needed), reads the pipeline at
// that commit (or takes the hub-stored one), checks the machine meets its requires, makes
// a detached checkout at the commit (a local clone: docs/design/checkouts.md), runs every
// step in needs order, uploads a passed run's artifacts (artifacts.go) and removes the
// checkout. Each step is reported as it is planned, starts and ends; the result carries
// every step's outcome, a digest and the artifacts.

// gitTimeout bounds resolving and fetching the commit and making the checkout.
const gitTimeout = 10 * time.Minute

// Machine is what this machine offers a pipeline's requires.
type Machine struct {
	ID, Name, HostGroup string
	OS, Arch            string
	RAMMB               uint64
	// GPU: a GPU for compute work (not a small integrated one).
	GPU   bool
	Tools map[string]string
	// Container is the container runtime that builds images (nil: none; Linux only).
	Container *protocol.ContainerRuntime
}

// Unmet says which of requires machine m does not meet ("" when it meets them all).
func Unmet(r fleet.Requires, m Machine) string {
	var miss []string
	if v := strings.TrimSpace(r.Machine); v != "" && !strings.EqualFold(v, m.Name) && !strings.EqualFold(v, m.ID) && !strings.EqualFold(v, m.HostGroup) {
		miss = append(miss, "machine "+v)
	}
	if v := strings.TrimSpace(r.OS); v != "" && normalizeOS(v) != normalizeOS(m.OS) {
		miss = append(miss, "os "+v)
	}
	if v := strings.TrimSpace(r.Arch); v != "" && !strings.EqualFold(v, m.Arch) {
		miss = append(miss, "arch "+v)
	}
	if r.GPU && !m.GPU {
		miss = append(miss, "a GPU")
	}
	if r.MinRAMGB > 0 && m.RAMMB < uint64(r.MinRAMGB)*1024 {
		miss = append(miss, fmt.Sprintf("%d GB of RAM", r.MinRAMGB))
	}
	for _, t := range r.Tools {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		found := false
		for name := range m.Tools {
			if strings.EqualFold(name, t) {
				found = true
				break
			}
		}
		if !found {
			miss = append(miss, "tool "+t)
		}
	}
	if r.Container && m.Container == nil {
		miss = append(miss, "a container runtime (Podman or Docker on Linux) to build the pipeline's images")
	}
	if len(miss) == 0 {
		return ""
	}
	return "this machine does not have " + strings.Join(miss, ", ")
}

func normalizeOS(s string) string {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "mac", "macos", "osx":
		return "darwin"
	case "win", "win32":
		return "windows"
	}
	return s
}

// RequiresOf converts a pipeline's requires for the protocol.
func RequiresOf(h fleet.Requires) *protocol.PipelineRequires {
	r := protocol.PipelineRequires{Machine: h.Machine, OS: h.OS, Arch: h.Arch, GPU: h.GPU, MinRAMGB: h.MinRAMGB, Tools: slices.Clone(h.Tools),
		Container: h.Container}
	return &r
}

// CommitRun is one pipeline run at a commit as this machine runs it.
type CommitRun struct {
	Run protocol.PipelineRun
	// RepoRoot is the checkout (or clone) of the repo the run's checkout is cloned from.
	RepoRoot string
	// Workdir is the run's own directory (<workdir root>/.syre/pipelines/<run sid>); the
	// checkout is Workdir/<repo name>. It is removed when the run ends.
	Workdir string
	Machine Machine
	// Guard runs the steps as managed sessions (guardrails, the project's container).
	Guard *launch.Spec
	// Upload puts a passed run's artifacts (hashed) into the hub's blob store; it returns
	// once the hub confirmed every one. It runs before the checkout is removed.
	Upload func(ctx context.Context, arts []Artifact) error
}

// RunAtCommit runs cr and reports each step as it is planned, starts and ends. A
// canceled ctx stops the run (state canceled). It never panics on a bad repo or
// pipeline: those end the run in error, a commit without a pipeline is skipped, and a
// machine that does not meet the pipeline's requires refuses it.
func RunAtCommit(ctx context.Context, cr CommitRun, report func(protocol.PipelineStepReport)) protocol.PipelineResult {
	run := cr.Run
	started := time.Now().UTC()
	res := protocol.PipelineResult{RunID: run.RunID, SHA: run.SHA, StartedAt: started}
	end := func(state, msg string) protocol.PipelineResult {
		res.State, res.Error, res.FinishedAt = state, msg, time.Now().UTC()
		if state == protocol.PipelineError && ctx.Err() != nil {
			res.State, res.Error = protocol.PipelineCanceled, ""
		}
		return res
	}

	gctx, gcancel := context.WithTimeout(ctx, gitTimeout)
	defer gcancel()
	sha, err := gitutil.ResolveCommit(gctx, cr.RepoRoot, run.Ref, run.SHA)
	if err != nil {
		return end(protocol.PipelineError, err.Error())
	}
	res.SHA = sha
	res.DeployFile = commitDeployFile(gctx, cr.RepoRoot, sha)
	res.HostFile, res.HostScripts = commitRunbook(gctx, cr.RepoRoot, sha)

	p, found, src, err := readPipeline(gctx, cr.RepoRoot, sha, run.Pipeline)
	if err != nil {
		return end(protocol.PipelineError, fmt.Sprintf("%s: %v", src, err))
	}
	if !found {
		return end(protocol.PipelineSkipped, fmt.Sprintf("no %s at %s", spec.Path, gitutil.ShortSHA(sha)))
	}
	req := p.Requires()
	res.Requires = RequiresOf(req)
	if why := Unmet(req, cr.Machine); why != "" {
		return end(protocol.PipelineRefused, why)
	}

	res.ComposeFiles = commitComposeFiles(gctx, cr.RepoRoot, sha, res.DeployFile)

	var images *imageBuild
	if len(p.Images) > 0 {
		images = &imageBuild{rt: *cr.Machine.Container, dir: filepath.Join(cr.Workdir, "images"), runSID: run.RunSID}
	}
	steps := planCommitSteps(run, sha, p, images, report)
	res.Steps = steps

	co, err := gitutil.CreateCheckout(gctx, gitutil.CheckoutSpec{Source: cr.RepoRoot, Path: filepath.Join(cr.Workdir, run.RepoName), Commit: sha})
	if err != nil {
		_ = os.RemoveAll(cr.Workdir)
		return end(protocol.PipelineError, err.Error())
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = gitutil.RemoveCheckout(cctx, co.Path, false) // the run's directory goes next whatever is left in it
		_ = os.RemoveAll(cr.Workdir)
	}()

	x := &commitExec{cr: cr, p: p, images: images, steps: steps, report: report, dir: co.Path,
		timeout: time.Duration(run.TimeoutS) * time.Second, env: commitEnv(run, sha), arts: &artifactSet{checkout: co.Path}}
	result, err := x.runSteps(ctx)
	if err != nil {
		return end(protocol.PipelineError, err.Error())
	}
	x.skipUnfinished()
	switch {
	case result.Canceled:
		return end(protocol.PipelineCanceled, "")
	case result.Shed != nil:
		return end(protocol.PipelineError, "the machine shed the run under memory pressure; it says nothing about the code")
	}
	x.finishUnreported(result)
	res.Digest = commitDigest(cr, sha, result)
	if result.Failure() != nil {
		return end(protocol.PipelineFailed, "")
	}
	if err := x.publish(ctx, &res); err != nil {
		return end(protocol.PipelineError, err.Error())
	}
	return end(protocol.PipelinePassed, "")
}

// planCommitSteps reports every step of p (its steps, then its image builds) as pending
// and answers the reports, with room for the image builds kept in one backing array.
func planCommitSteps(run protocol.PipelineRun, sha string, p spec.Pipeline, images *imageBuild, report func(protocol.PipelineStepReport)) []protocol.PipelineStepReport {
	steps := make([]protocol.PipelineStepReport, len(p.Steps), len(p.Steps)+len(p.Images))
	for i, s := range p.Steps {
		steps[i] = protocol.PipelineStepReport{RunID: run.RunID, SHA: sha, Index: i, Name: s.Name, Run: s.Run, Release: s.Release, State: protocol.StepPending}
		report(steps[i])
	}
	for _, im := range p.Images {
		i := len(steps)
		steps = append(steps, protocol.PipelineStepReport{RunID: run.RunID, SHA: sha, Index: i, Name: spec.ImageStepName(im.Name),
			Run: images.command(im), Release: true, State: protocol.StepPending})
		report(steps[i])
	}
	return steps
}

// commitEnv is the environment every step of a commit run gets.
func commitEnv(run protocol.PipelineRun, sha string) []string {
	env := []string{"SYRE_PIPELINE_RUN=" + run.RunSID, "SYRE_COMMIT=" + sha}
	if run.Ref != "" {
		env = append(env, "SYRE_REF="+run.Ref)
	}
	return env
}

// commitExec is the state a commit run's phases share once its checkout exists: steps
// is the reports planCommitSteps made (res.Steps shares its backing array).
type commitExec struct {
	cr      CommitRun
	p       spec.Pipeline
	images  *imageBuild
	steps   []protocol.PipelineStepReport
	report  func(protocol.PipelineStepReport)
	dir     string
	env     []string
	timeout time.Duration
	arts    *artifactSet
}

// options reports the steps run from offset on as they start and end.
func (x *commitExec) options(guard *launch.Spec, offset int) Options {
	return Options{
		Guard: guard,
		OnStart: func(i int) {
			x.steps[offset+i].State, x.steps[offset+i].StartedAt = protocol.StepRunning, time.Now().UTC()
			x.report(x.steps[offset+i])
		},
		OnDone: func(i int, sr StepResult) {
			finishStep(&x.steps[offset+i], sr)
			x.report(x.steps[offset+i])
		},
	}
}

// runSteps runs the pipeline's steps in the checkout, then (when they all passed) its
// image builds on the host. An error is the images' directory that could not be made.
func (x *commitExec) runSteps(ctx context.Context) (Result, error) {
	toRun := make([]Step, len(x.p.Steps))
	for i, s := range x.p.Steps {
		toRun[i] = Step{Name: s.Name, Run: s.Run, Dir: x.dir, Env: x.env, Timeout: x.timeout}
		if len(s.Artifacts) > 0 {
			toRun[i].Check = func() error { return x.arts.collect(s.Name, s.Artifacts) }
		}
	}
	result := Run(ctx, toRun, x.options(x.cr.Guard, 0))
	if x.images != nil && !result.Canceled && result.Shed == nil && result.Failure() == nil {
		if err := os.MkdirAll(x.images.dir, 0o700); err != nil {
			return result, err
		}
		// The builds run on the host, never in the project's container: the runtime is the
		// host's.
		var guard *launch.Spec
		if x.cr.Guard != nil {
			g := *x.cr.Guard
			g.Container = nil
			guard = &g
		}
		build := make([]Step, len(x.p.Images))
		for i, im := range x.p.Images {
			build[i] = Step{Name: spec.ImageStepName(im.Name), Run: x.images.command(im), Dir: x.dir, Env: x.env, Timeout: x.timeout,
				Check: func() error { return x.images.unpack(ctx, im.Name) }}
		}
		more := Run(ctx, build, x.options(guard, len(x.p.Steps)))
		result.Steps = append(result.Steps, more.Steps...)
		result.Canceled, result.Shed = more.Canceled, more.Shed
	}
	return result, nil
}

// skipUnfinished marks every step still pending or running skipped.
func (x *commitExec) skipUnfinished() {
	for i := range x.steps {
		if x.steps[i].State == protocol.StepPending || x.steps[i].State == protocol.StepRunning {
			x.steps[i].State = protocol.StepSkipped
			if !x.steps[i].StartedAt.IsZero() {
				x.steps[i].FinishedAt = time.Now().UTC()
			}
		}
	}
}

// finishUnreported finishes the steps in result not reported as done: a step that could
// not start for a run-wide deadline is in result but was not reported as done.
func (x *commitExec) finishUnreported(result Result) {
	for i, sr := range result.Steps {
		if x.steps[i].State != protocol.StepPassed && x.steps[i].State != protocol.StepFailed {
			finishStep(&x.steps[i], sr)
		}
	}
}

// publish uploads a passed run's artifacts, then its built images, adding each to res
// once uploaded.
func (x *commitExec) publish(ctx context.Context, res *protocol.PipelineResult) error {
	if len(x.arts.list) > 0 {
		if err := uploadArtifacts(ctx, x.cr.Upload, x.arts.list); err != nil {
			return err
		}
		for _, a := range x.arts.list {
			res.Artifacts = append(res.Artifacts, a.Protocol())
		}
	}
	if x.images != nil {
		if err := uploadImages(ctx, x.cr.Upload, x.images.built); err != nil {
			return err
		}
		for _, im := range x.images.built {
			res.Images = append(res.Images, im.Protocol())
		}
	}
	return nil
}

// commitComposeFiles reads the compose files the commit's deploy file names (its compose
// services' compose = "…"), from the commit itself like the deploy file: the hub pins them
// in a release. A file missing at the commit is left out (the hub says so); a deploy file
// that does not parse names none (the hub reports that).
func commitComposeFiles(ctx context.Context, repoRoot, sha, deployFile string) map[string]string {
	if deployFile == "" {
		return nil
	}
	f, err := deployspec.Parse([]byte(deployFile))
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, sv := range f.Services {
		if sv.Compose == "" || out[sv.Compose] != "" || len(out) >= protocol.ComposeFilesMax {
			continue
		}
		data, found, err := gitutil.ShowFile(ctx, repoRoot, sha, sv.Compose)
		if err != nil || !found {
			continue
		}
		if len(data) > protocol.DeployFileMax+1 {
			data = data[:protocol.DeployFileMax+1]
		}
		out[sv.Compose] = string(data)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// uploadArtifacts hashes a passed run's artifacts and puts them in the hub's blob store.
func uploadArtifacts(ctx context.Context, upload func(context.Context, []Artifact) error, arts []Artifact) error {
	if upload == nil {
		return errors.New("the run has artifacts but this machine has no way to upload them")
	}
	for i := range arts {
		if err := arts[i].Hash(); err != nil {
			return fmt.Errorf("artifact %s: %w", arts[i].Path, err)
		}
	}
	if err := upload(ctx, arts); err != nil {
		return fmt.Errorf("uploading the artifacts to the hub failed: %w", err)
	}
	return nil
}

// readPipeline reads a repo's pipeline: the hub-stored one, else the file at commit sha
// (a run's commit, a gate's base commit). src names where it came from.
func readPipeline(ctx context.Context, repoRoot, sha, hubStored string) (spec.Pipeline, bool, string, error) {
	if strings.TrimSpace(hubStored) != "" {
		p, err := spec.Parse([]byte(hubStored))
		return p, err == nil, "the hub's pipeline for the repo", err
	}
	src := fmt.Sprintf("%s at %s", spec.Path, gitutil.ShortSHA(sha))
	data, found, err := gitutil.ShowFile(ctx, repoRoot, sha, spec.Path)
	if err != nil || !found {
		return spec.Pipeline{}, false, src, err
	}
	p, err := spec.Parse(data)
	return p, err == nil, src, err
}

// commitDeployFile is the repo's deploy file at the commit, read from the commit itself
// ("" when it has none): the hub builds a release from exactly the file of the commit the
// run built. A file over protocol.DeployFileMax is cut one byte past it, so the hub
// refuses it as too large.
func commitDeployFile(ctx context.Context, repoRoot, sha string) string {
	data, found, err := gitutil.ShowFile(ctx, repoRoot, sha, deployspec.Path)
	if err != nil || !found {
		return ""
	}
	if len(data) > protocol.DeployFileMax+1 {
		data = data[:protocol.DeployFileMax+1]
	}
	return string(data)
}

// commitRunbook is the repo's runbook at the commit and the scripts its steps name, read
// from the commit itself like the deploy file ("" and nil when it has none). A runbook
// that does not parse is sent without scripts (the hub says why); a file over
// protocol.HostFileMax is cut one byte past it, so the hub refuses it as too large.
func commitRunbook(ctx context.Context, repoRoot, sha string) (string, map[string]string) {
	data, found, err := gitutil.ShowFile(ctx, repoRoot, sha, runbookspec.Path)
	if err != nil || !found {
		return "", nil
	}
	if len(data) > protocol.HostFileMax+1 {
		return string(data[:protocol.HostFileMax+1]), nil
	}
	rb, err := runbookspec.Parse(data)
	if err != nil {
		return string(data), nil
	}
	scripts := map[string]string{}
	total := 0
	add := func(p string) bool {
		// One past the bounds, so the hub says the runbook is too large.
		if len(scripts) > protocol.HostScriptsMax || total > protocol.HostScriptsBytesMax {
			return false
		}
		body, found, err := gitutil.ShowFile(ctx, repoRoot, sha, p)
		if err != nil || !found {
			return true
		}
		if len(body) > protocol.HostFileMax+1 {
			body = body[:protocol.HostFileMax+1]
		}
		scripts[p] = string(body)
		total += len(body)
		return true
	}
	for _, p := range rb.Scripts() {
		if !add(p) {
			break
		}
	}
	// A tofu step's module: every file under its directory (the hub says which are too
	// many or too large).
	for _, dir := range rb.Dirs() {
		files, err := gitutil.ListFiles(ctx, repoRoot, sha, dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if !add(f) {
				break
			}
		}
	}
	return string(data), scripts
}

func finishStep(r *protocol.PipelineStepReport, sr StepResult) {
	r.State = protocol.StepPassed
	if !sr.OK() {
		r.State = protocol.StepFailed
	}
	r.Exit, r.DurationMS = sr.Exit, sr.Duration.Milliseconds()
	r.FinishedAt = time.Now().UTC()
	if r.StartedAt.IsZero() {
		r.StartedAt = r.FinishedAt.Add(-sr.Duration)
	}
	r.Tail = textutil.LogTail(string(sr.Output), protocol.PipelineTailMax)
}

// commitDigest is the run's digest: the failing step's command, exit, failing tests and
// output tail, or the commands that passed.
func commitDigest(cr CommitRun, sha string, r Result) *protocol.RunDigest {
	var dur time.Duration
	for _, s := range r.Steps {
		dur += s.Duration
	}
	in := digest.Input{
		TaskStatus: protocol.TaskStatusCompleted,
		Machine:    cmp.Or(cr.Machine.Name, cr.Machine.ID),
		Duration:   dur,
		Verify:     r.Digest(),
	}
	run := cr.Run
	where := run.RepoName + " at " + gitutil.ShortSHA(sha)
	if run.Ref != "" {
		where += " (" + run.Ref + ")"
	}
	fail := r.Failure()
	if fail == nil {
		in.Summary = fmt.Sprintf("Pipeline run %s of %s passed %d steps.", run.RunSID, where, len(r.Steps))
		d := digest.Build(in)
		return &d
	}
	in.TaskStatus = protocol.TaskStatusFailed
	in.ExitCode, in.TimedOut = fail.Exit, fail.TimedOut
	in.FailureCategory = protocol.ErrKindVerify
	in.Output = fail.Output
	how := fmt.Sprintf("exit %d", fail.Exit)
	switch {
	case fail.TimedOut:
		how = "timed out"
	case fail.Problem != "":
		how = fail.Problem
	}
	in.Summary = fmt.Sprintf("Pipeline run %s of %s: step %s failed (%s).", run.RunSID, where, fail.Name, how)
	d := digest.Build(in)
	if d.Failure != nil && len(fail.Tests) > 0 {
		d.Failure.Tests = fail.Tests
	}
	return &d
}
