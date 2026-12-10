package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/agentprofile"
	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/worker/agentpin"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/shellint"
)

// startSetup is one task start between beginStart and the task's registration: what
// each phase of finishStart made, and what the next phase reads. Everything setup
// creates (checkouts, the credential slot, the driver's temp files) belongs to the task
// once handOff ran; until then undo removes it.
type startSetup struct {
	r   *Runner
	req protocol.TaskStartPayload
	ps  *pendingStart
	ctx context.Context // setup context, bounded by GitSetupTimeout

	// admitStart
	permMode protocol.PermissionMode
	drv      drivers.AgentDriver

	// prepareCheckouts
	effectiveDir     string
	baseSHA          string
	checkouts        []protocol.TaskCheckout
	checkoutBaseSHAs map[string]string
	provisioned      *provisionedBindings

	// materializeCredentials
	credCleanup        func()
	acctEnv            []string
	cliExtraArgs       []string
	credSubscriptionID string
	credProvider       string
	credSlotDir        string

	// buildLaunch
	integ        *shellint.Integration
	spec         drivers.LaunchSpec
	cleanupFiles []string

	// prepareProcess
	taskCtx  context.Context
	cancel   func()
	deadline *taskDeadline
	env      []string
	gspec    *guard.LaunchSpec
	binary   string
	args     []string

	registered bool
}

// undo removes what setup created, unless the task owns it already (handOff). It may
// run more than once.
func (s *startSetup) undo() {
	if s.registered {
		return
	}
	if s.credCleanup != nil {
		s.credCleanup()
		s.credCleanup = nil
	}
	for _, f := range s.cleanupFiles {
		_ = os.Remove(f)
	}
	s.cleanupFiles = nil
	s.provisioned.undo(s.r.logger, s.req.TaskID)
}

// handOff gives what setup created to the registered task, so undo leaves it alone.
// The caller holds r.mu.
func (s *startSetup) handOff() { s.registered = true }

// finishStart is the slow part of a task start: admission, checkouts, credentials, the
// launch command, the process and its registration. Every failure sends the task's
// failed (or canceled) status before it returns.
func (r *Runner) finishStart(parentCtx context.Context, req protocol.TaskStartPayload, ps *pendingStart) error {
	defer ps.cancel()
	defer func() {
		r.mu.Lock()
		if r.starting[req.TaskID] == ps {
			delete(r.starting, req.TaskID)
		}
		r.mu.Unlock()
	}()
	s := &startSetup{r: r, req: req, ps: ps, ctx: ps.ctx}

	release, err := s.admitStart()
	if err != nil {
		return err
	}
	// Held until the task is registered (r.tasks) or failed, so an update that starts
	// meanwhile sees it.
	defer release()
	// Until handOff, this one deferred undo removes what setup created on every failure
	// path, before the failed status is sent (where a phase calls undo) or at return.
	defer s.undo()

	if err := s.prepareCheckouts(); err != nil {
		return err
	}
	if err := s.checkCanceled(); err != nil {
		return err
	}
	if err := s.materializeCredentials(); err != nil {
		return err
	}
	s.buildLaunch()
	if err := s.prepareProcess(parentCtx); err != nil {
		return err
	}
	proc, err := StartPty(s.taskCtx, PtyStartOptions{
		Binary: s.binary,
		Args:   s.args,
		Dir:    s.effectiveDir,
		Env:    s.env,
		Cols:   req.Cols,
		Rows:   req.Rows,
		Guard:  s.gspec,
	})
	if err != nil {
		s.failLaunch(fmt.Sprintf("failed to launch %s: %v", s.spec.Binary, err))
		return err
	}
	s.registerStarted(proc)
	return nil
}

// admitStart refuses a start this worker must not run (a full_access task or approval
// mode on a sandboxed worker, a launch the gate holds back, a driver not allowed or not
// known) and resolves the permission mode and the driver. The returned release lets the
// launch gate go; it is a no-op when there is no gate.
func (s *startSetup) admitStart() (release func(), err error) {
	r, req := s.r, s.req
	release = func() {}
	// Enforce permission downgrade: sandboxed worker refuses full_access escalation.
	s.permMode = req.PermissionMode
	if s.permMode == "" {
		if r.sandbox {
			s.permMode = protocol.PermissionSandboxed
		} else {
			s.permMode = protocol.PermissionFullAccess
		}
	}
	if r.sandbox && s.permMode == protocol.PermissionFullAccess {
		r.failTask(req.TaskID, "", "worker is in sandboxed mode and refuses full_access tasks")
		return nil, fmt.Errorf("sandboxed worker refuses full_access task %s", req.TaskID)
	}
	r.mu.RLock()
	gate := r.launchGate
	r.mu.RUnlock()
	if gate != nil && req.Agent != "" {
		rel, err := gate(req.Agent)
		if err != nil {
			r.failTask(req.TaskID, "", err.Error())
			return nil, err
		}
		release = rel
	}

	if r.sandbox && drivers.ApprovalModeFullAccess(req.Agent, req.ApprovalMode) {
		r.failTask(req.TaskID, "", fmt.Sprintf("worker is in sandboxed mode and refuses the full-access approval mode %q", req.ApprovalMode))
		release()
		return nil, fmt.Errorf("sandboxed worker refuses approval mode %q for task %s", req.ApprovalMode, req.TaskID)
	}

	if !r.AgentAllowed(req.Agent) {
		r.failTask(req.TaskID, "", "worker is in sandboxed mode and refuses the unrestricted shell driver (start syred with --sandbox-allow-shell to opt in)")
		release()
		return nil, fmt.Errorf("sandboxed worker refuses shell task %s", req.TaskID)
	}

	drv, ok := r.registry.Get(req.Agent)
	if !ok {
		r.failTask(req.TaskID, "", fmt.Sprintf("unknown agent driver %q", req.Agent))
		release()
		return nil, fmt.Errorf("unknown agent driver %q", req.Agent)
	}
	s.drv = drv
	return release, nil
}

// prepareCheckouts settles the task's directory: the provisioned checkouts of its repo
// bindings; else its workdir (created when asked), with a checkout of the workdir's repo
// when the task asks for one on a branch, or the repo's current commit as the base.
func (s *startSetup) prepareCheckouts() error {
	r, req := s.r, s.req
	var err error
	if len(req.Bindings) > 0 {
		dirName := cmp.Or(strings.TrimSpace(req.IssueSID), strings.TrimSpace(req.SID), req.TaskID)
		s.provisioned, err = provisionFn(s.ctx, r.allowedRoots, req.Workdir, dirName, strings.TrimSpace(req.IssueSID), req.Bindings, false, r.cloner, r.logger)
		if err != nil {
			r.failSetup(req, "", err)
			return err
		}
		s.effectiveDir = s.provisioned.workdir
		s.checkouts = s.provisioned.checkouts
		s.checkoutBaseSHAs = s.provisioned.checkoutBaseSHAs
		s.baseSHA = s.provisioned.baseSHA
		return nil
	}
	if req.CreateWorkdir {
		if err := gitutil.EnsureHomeWorkdir(req.Workdir, r.allowedRoots); err != nil {
			r.failTask(req.TaskID, "", fmt.Sprintf("could not create %s: %v", req.Workdir, err))
			return err
		}
	}
	s.effectiveDir, err = gitutil.ValidateWorkdir(req.Workdir, r.allowedRoots)
	if err != nil {
		r.failTask(req.TaskID, "", fmt.Sprintf("workdir validation failed: %v", err))
		return err
	}
	repoRoot, isGit := gitutil.IsGitRepo(s.ctx, s.effectiveDir)
	if !isGit {
		return nil
	}
	if req.Branch != "" && req.UseCheckout {
		// A checkout of the repo under the machine's work root
		// (<root>/.syre/checkouts/<sid>/<repo>), named after the short sid when known:
		// the directory is user-visible.
		b := protocol.TaskRepoBinding{RepoName: filepath.Base(filepath.FromSlash(repoRoot)), CheckoutPath: repoRoot, TargetBranch: req.Branch}
		s.provisioned, err = provisionFn(s.ctx, r.allowedRoots, "", cmp.Or(req.SID, req.TaskID), strings.TrimSpace(req.IssueSID), []protocol.TaskRepoBinding{b}, false, r.cloner, r.logger)
		if err != nil {
			r.failSetup(req, s.effectiveDir, err)
			return err
		}
		s.checkouts = s.provisioned.checkouts
		s.checkoutBaseSHAs = s.provisioned.checkoutBaseSHAs
		s.effectiveDir = s.provisioned.checkouts[0].Path
		s.baseSHA = s.provisioned.baseSHA
		return nil
	}
	head, err := gitutil.CurrentSHA(s.ctx, s.effectiveDir)
	if err != nil && !errors.Is(err, gitutil.ErrNoCommits) {
		r.failTask(req.TaskID, s.effectiveDir, fmt.Sprintf("read the base commit: %v", err))
		return err
	}
	s.baseSHA = head
	return nil
}

// checkCanceled ends the start when a cancel arrived during setup (canceled) or the
// setup context ran out (failed), undoing setup first.
func (s *startSetup) checkCanceled() error {
	r := s.r
	r.mu.Lock()
	canceled := s.ps.canceled
	r.mu.Unlock()
	if !canceled && s.ctx.Err() == nil {
		return nil
	}
	s.undo()
	status := protocol.TaskStatusCanceled
	reason := "task canceled during setup"
	if !canceled {
		status = protocol.TaskStatusFailed
		reason = fmt.Sprintf("task setup aborted: %v", s.ctx.Err())
	}
	code := -1
	r.emitStatus(protocol.TaskStatusPayload{TaskID: s.req.TaskID, Status: status, ExitCode: &code, Summary: reason})
	return fmt.Errorf("task %s: %s", s.req.TaskID, reason)
}

// materializeCredentials builds the task's credential slot when it carries a
// subscription lease or an agent setup: an ephemeral subscription lease plus Agent
// Profile slot builder (SYR-N1YZ4, SYR-8WRQY) materialize into an isolated 0700
// directory, removed on exit or early failure.
func (s *startSetup) materializeCredentials() error {
	r, req := s.r, s.req
	if req.CredentialLease == nil && req.AgentSetup == nil {
		return nil
	}
	provName := req.Agent
	var bundle *protocol.CredentialBundle
	if req.CredentialLease != nil {
		if p := strings.TrimSpace(req.CredentialLease.Provider); p != "" {
			provName = p
		}
		bundle = &protocol.CredentialBundle{
			Files:   req.CredentialLease.Files,
			EnvVars: req.CredentialLease.EnvVars,
		}
	}
	// The slot goes in this run's scratch directory: only this syred's identity sweeps
	// it (a killed run's at its next start), never another syred sharing the state
	// directory. The container runner mounts it read-write by its .syre-auth- name.
	slotDir, err := scratch.MkdirTemp(".syre-auth-" + req.TaskID + "-*")
	if err != nil {
		s.undo()
		r.failTask(req.TaskID, s.effectiveDir, fmt.Sprintf("prepare slot environment: %v", err))
		return err
	}
	buildReq := providers.SlotBuildRequest{
		Provider:      provName,
		SlotDir:       slotDir,
		CheckoutPath:  s.effectiveDir,
		PersistentDir: false,
		SetupMode:     protocol.SetupManaged,
		Bundle:        bundle,
		ProfileCache:  agentprofile.NewCache(filepath.Join(cmp.Or(defaultStateDir(), os.TempDir()), "agent-profiles")),
	}
	if req.AgentSetup != nil {
		if req.AgentSetup.Mode != "" {
			buildReq.SetupMode = req.AgentSetup.Mode
		}
		buildReq.Profile = req.AgentSetup.Profile
		buildReq.ContentHash = req.AgentSetup.ContentHash
		buildReq.IssueTags = req.AgentSetup.IssueTags
		buildReq.MCPSecrets = req.AgentSetup.MCPSecrets
	}
	leaseEnv, extraArgs, cleanup, pErr := providers.BuildSlot(buildReq)
	if pErr != nil {
		_ = os.RemoveAll(slotDir) // one left behind, the next syred's scratch.Own removes
		s.undo()
		r.failTask(req.TaskID, s.effectiveDir, fmt.Sprintf("prepare slot environment: %v", pErr))
		return pErr
	}
	s.credCleanup = func() {
		cleanup()
		_ = os.RemoveAll(slotDir) // a host_specific slot's cleanup does not: it made nothing there
	}
	s.acctEnv = leaseEnv
	s.cliExtraArgs = extraArgs
	if req.CredentialLease != nil {
		s.credSubscriptionID = req.CredentialLease.SubscriptionID
		s.credProvider = provName
		s.credSlotDir = slotDir
	}
	return nil
}

// buildLaunch builds the agent's command: shell integration for Syre terminals, the
// driver's command line, the slot's extra arguments and the agent pin's arguments and
// environment.
func (s *startSetup) buildLaunch() {
	r, req := s.r, s.req
	// Syre terminals (interactive shell tasks) get shell integration so the daemon
	// learns each command the user runs. Failing to prepare it only loses the events.
	if req.Agent == drivers.ShellDriverName && req.Mode != protocol.TaskModeOneshot {
		base := cmp.Or(defaultStateDir(), os.TempDir())
		if dir, err := shellint.Prepare(filepath.Join(base, "shell-integration")); err != nil {
			r.logger.Warn("shell integration unavailable", "task_id", req.TaskID, "err", err)
		} else {
			s.integ = &shellint.Integration{Dir: dir, Nonce: shellint.NewNonce()}
		}
	}

	spec := s.drv.BuildCommand(drivers.LaunchOptions{
		TaskID:           req.TaskID,
		Prompt:           req.Prompt,
		Workdir:          s.effectiveDir,
		Model:            req.Model,
		Mode:             req.Mode,
		PermissionMode:   s.permMode,
		Env:              s.acctEnv,
		AccountID:        req.AccountID,
		ApprovalMode:     req.ApprovalMode,
		Effort:           req.Effort,
		Shell:            req.Shell,
		UseGitBash:       req.UseGitBash,
		ShellIntegration: s.integ,
		MCPServers:       req.MCPServers,
	})
	s.cleanupFiles = spec.CleanupFiles
	if len(s.cliExtraArgs) > 0 {
		spec.Args = append(spec.Args, s.cliExtraArgs...)
	}
	// A pinned agent runs with its own self-updater off, so the pin holds.
	if pre := agentpin.LaunchArgs(req.Agent); len(pre) > 0 {
		spec.Args = append(pre, spec.Args...)
	}
	spec.Env = agentpin.WithLaunchEnv(req.Agent, spec.Env)
	s.spec = spec
}

// prepareProcess makes the task's context and deadline, its environment and guard
// spec, and, when the task names a container image, the container the agent runs in.
func (s *startSetup) prepareProcess(parentCtx context.Context) error {
	r, req, spec := s.r, s.req, s.spec
	// Exactly one task context. The timeout is a pausable deadline (it stops while the
	// user has the task suspended) that cancels the context with errTaskTimeout.
	taskCtx, cancelCause := context.WithCancelCause(parentCtx)
	s.taskCtx = taskCtx
	s.cancel = func() { cancelCause(context.Canceled) }
	if req.TimeoutSeconds > 0 {
		s.deadline = newTaskDeadline(time.Duration(req.TimeoutSeconds)*time.Second, func() { cancelCause(errTaskTimeout) })
	}

	env := append(append([]string(nil), spec.Env...), ManagedTaskEnv+"="+req.TaskID)
	for k, v := range drivers.ChildMCPEnv(req.MCPServers) {
		env = append(env, k+"="+v)
	}
	s.env = env
	s.gspec = &guard.LaunchSpec{Owner: req.TaskID, Kind: protocol.ShedSessionTask, Priority: guard.PriorityTask}
	if req.IssueSID != "" {
		s.gspec.Priority, s.gspec.Headless = guard.PriorityIssue, true
	}
	// hermetic_container: the project (or the machine's guardrail mode) names an image,
	// so the agent runs in a container built from it (SYR-4HJ5Q). Otherwise nothing
	// changes.
	s.binary, s.args = spec.Binary, spec.Args
	roots := make([]string, 0, len(s.checkouts))
	for _, wt := range s.checkouts {
		roots = append(roots, wt.Path)
	}
	cl, cerr := container.Default().Prepare(taskCtx, container.Request{
		Spec: req.Container, Agent: req.Agent, Owner: req.TaskID, Kind: protocol.ShedSessionTask,
		Binary: spec.Binary, Args: spec.Args, Dir: s.effectiveDir, Roots: roots, Env: env, TTY: true,
	})
	if cerr != nil {
		s.failLaunch(cerr.Error())
		return cerr
	}
	if cl != nil {
		s.binary, s.args = cl.Binary, cl.Args
		s.gspec.Container = cl.Ref
		r.logger.Info("task runs in a container", "task_id", req.TaskID, "image", cl.Image, "container", cl.Ref.Name, "runtime", cl.Ref.Runtime)
	}
	return nil
}

// failLaunch ends a start whose task context exists: it cancels the context, stops the
// deadline, undoes setup and sends the failed status with reason.
func (s *startSetup) failLaunch(reason string) {
	s.cancel()
	s.deadline.stop()
	s.undo()
	s.r.failTask(s.req.TaskID, s.effectiveDir, reason)
}

// registerStarted registers the started process as a running task (handing setup's
// resources to it), reports it running, honours a subscribe or cancel that arrived
// during setup, and starts its supervisor.
func (s *startSetup) registerStarted(proc PtyProcess) {
	r, req, spec := s.r, s.req, s.spec
	rt := &runningTask{
		done:               make(chan struct{}),
		id:                 req.TaskID,
		issueSID:           req.IssueSID,
		agent:              req.Agent,
		model:              req.Model,
		effectiveDir:       s.effectiveDir,
		checkouts:          s.checkouts,
		checkoutBaseSHAs:   s.checkoutBaseSHAs,
		baseSHA:            s.baseSHA,
		startedAt:          time.Now().UTC(),
		pty:                proc,
		ring:               NewRingBuffer(DefaultRingBufferSize),
		scroll:             r.openScrollback(req.TaskID),
		cancelFunc:         s.cancel,
		deadline:           s.deadline,
		cleanupFiles:       spec.CleanupFiles,
		credCleanup:        s.credCleanup,
		credSubscriptionID: s.credSubscriptionID,
		credProvider:       s.credProvider,
		credSlotDir:        s.credSlotDir,
		status:             protocol.TaskStatusRunning,
	}
	if spec.ShellIntegration && s.integ != nil {
		rt.shellParser = &shellint.Parser{}
		rt.shellTracker = shellint.NewTracker(req.TaskID, s.integ.Nonce, r.commands, r.callbacks.OnOperatorCommand)
		if runtime.GOOS == "windows" && shellint.Kind(spec.Binary) == "bash" {
			rt.shellTracker.SetTranslateMSYS(true)
		}
	}

	r.mu.Lock()
	r.tasks[req.TaskID] = rt
	delete(r.starting, req.TaskID)
	s.handOff()
	wantSubscribe := s.ps.subscribe
	canceledLate := s.ps.canceled
	r.mu.Unlock()

	r.emitStatus(protocol.TaskStatusPayload{
		TaskID:       req.TaskID,
		Status:       protocol.TaskStatusRunning,
		EffectiveDir: s.effectiveDir,
		Checkouts:    s.checkouts,
	})
	if wantSubscribe {
		r.SubscribePty(req.TaskID)
	}
	if canceledLate {
		// A cancel raced with the final registration step.
		_ = r.CancelTask(req.TaskID)
	}

	go r.superviseTask(s.taskCtx, rt, s.drv)
}
