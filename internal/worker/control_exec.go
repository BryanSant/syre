package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

const (
	execOutputCap          = 32 << 10 // 32 KiB per stream
	execKillGrace          = 2 * time.Second
	execMinCheckInterval   = 1 * time.Second // daemon lower bound; hub enforces 30s for user calls
	execDefaultMaxSilent   = 1
	execDefaultGraceMin    = 60 * time.Second
	execDefaultGraceMax    = 1 * time.Hour
	execCheckinTailMaxByte = 2048
)

// attachExecHandlers registers Tier 1 fleet_exec handlers on the daemon.
func (d *Daemon) attachExecHandlers() {
	d.handlers.Handle(protocol.MsgExecRun, d.recvExecRun)
	d.handlers.Handle(protocol.MsgExecCancel, d.recvExecCancel)
	d.handlers.Handle(protocol.MsgExecKeepalive, d.recvExecKeepalive)
	d.handlers.Handle(protocol.MsgExecStatus, d.recvExecStatus)
}

func (d *Daemon) recvExecRun(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecRunPayload](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.ExecRunPayload) {
		res := d.execs.Run(ctx, req, d.sendExecEvent)
		d.sendJSONWithID(protocol.MsgExecRunResult, reqID, res)
	}(env.ID, p)
}

func (d *Daemon) recvExecCancel(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecControlPayload](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.ExecControlPayload) {
		d.sendJSONWithID(protocol.MsgExecCancelResult, reqID, d.execs.Cancel(req.ExecID))
	}(env.ID, p)
}

func (d *Daemon) recvExecKeepalive(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecControlPayload](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.ExecControlPayload) {
		d.sendJSONWithID(protocol.MsgExecKeepaliveResult, reqID, d.execs.Keepalive(req.ExecID, req.ExtendSeconds))
	}(env.ID, p)
}

func (d *Daemon) recvExecStatus(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecControlPayload](env)
	if err != nil {
		return
	}
	go func(reqID string, req protocol.ExecControlPayload) {
		d.sendJSONWithID(protocol.MsgExecStatusResult, reqID, d.execs.Status(req.ExecID))
	}(env.ID, p)
}

func (d *Daemon) sendExecEvent(ev protocol.ExecEventPayload) {
	d.sendJSON(protocol.MsgExecEvent, ev)
}

// execSupervisor owns all active fleet_exec processes on this daemon and guarantees
// every process tree is bounded by either a strict timeout or an interval watchdog,
// and torn down cleanly on shutdown.
type execSupervisor struct {
	mu     sync.Mutex
	active map[string]*supervisedExec
}

type supervisedExec struct {
	id        string
	startedAt time.Time
	stdout    *activityTailWriter
	stderr    *activityTailWriter
	cancel    context.CancelFunc
	keepalive chan time.Duration // signals orchestrator keepalive with optional grace override

	mu        sync.Mutex
	status    protocol.ExecStatus
	exitCode  *int
	errText   string
	finished  bool
	doneCh    chan struct{}
	termCause atomic.Value // string reason when killed by watchdog/cancel
}

func (s *execSupervisor) ensureInit() {
	if s.active == nil {
		s.active = make(map[string]*supervisedExec)
	}
}

// CloseAll cancels and kills every active fleet_exec process tree on daemon shutdown.
func (s *execSupervisor) CloseAll() {
	s.mu.Lock()
	list := make([]*supervisedExec, 0, len(s.active))
	for _, ex := range s.active {
		list = append(list, ex)
	}
	s.mu.Unlock()

	for _, ex := range list {
		ex.termCause.CompareAndSwap(nil, string(protocol.ExecStatusCanceled))
		ex.cancel()
	}
	deadline := time.After(execKillGrace + time.Second)
	for _, ex := range list {
		select {
		case <-ex.doneCh:
		case <-deadline:
			return
		}
	}
}

// Run validates and executes req.
//   - Bounded sync mode (CheckIntervalSeconds == 0): runs under strict TimeoutSeconds and
//     returns the terminal ExecRunResult.
//   - Supervised async mode (CheckIntervalSeconds > 0): starts the command under a
//     local or orchestrator-check-in watchdog and returns Status=running immediately.
func (s *execSupervisor) Run(ctx context.Context, req protocol.ExecRunPayload, emit func(protocol.ExecEventPayload)) protocol.ExecRunResult {
	if strings.TrimSpace(req.Command) == "" {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusRejected,
			Error:  "command is required",
		}
	}
	if req.TimeoutSeconds <= 0 && req.CheckIntervalSeconds <= 0 {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusRejected,
			Error:  "strict guard required: set timeout_seconds or check_interval_seconds",
		}
	}
	if req.CheckIntervalSeconds > 0 {
		return s.startSupervised(ctx, req, emit)
	}
	return s.runBoundedSync(ctx, req)
}

func (s *execSupervisor) runBoundedSync(ctx context.Context, req protocol.ExecRunPayload) protocol.ExecRunResult {
	started := time.Now()
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd, stdout, stderr, err := buildExecCmd(req)
	if err != nil {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusFailed,
			Error:  err.Error(),
		}
	}
	if err := cmd.Start(); err != nil {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusFailed,
			Error:  fmt.Sprintf("start command: %v", err),
		}
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	var waitErr error
	var timedOut, canceled bool
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		canceled = !timedOut
		killExecTree(cmd, waitDone)
		waitErr = runCtx.Err()
	}

	res := buildExecResult(req.ExecID, started, stdout, stderr, waitErr, timedOut, canceled, false)
	return res
}

func (s *execSupervisor) startSupervised(ctx context.Context, req protocol.ExecRunPayload, emit func(protocol.ExecEventPayload)) protocol.ExecRunResult {
	interval := time.Duration(req.CheckIntervalSeconds) * time.Second
	if interval < execMinCheckInterval {
		interval = execMinCheckInterval
	}
	mode := req.CheckMode
	if mode == "" {
		mode = protocol.ExecCheckLocal
	}
	switch mode {
	case protocol.ExecCheckLocal, protocol.ExecCheckOrchestrator:
	default:
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusRejected,
			Error:  fmt.Sprintf("unknown check_mode %q", mode),
		}
	}
	maxSilent := req.MaxSilentIntervals
	if maxSilent <= 0 {
		maxSilent = execDefaultMaxSilent
	}
	grace := time.Duration(req.CheckinGraceSeconds) * time.Second
	if grace <= 0 {
		grace = max(interval, execDefaultGraceMin)
		if grace > execDefaultGraceMax {
			grace = execDefaultGraceMax
		}
	}

	cmd, stdout, stderr, err := buildExecCmd(req)
	if err != nil {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusFailed,
			Error:  err.Error(),
		}
	}
	if err := cmd.Start(); err != nil {
		return protocol.ExecRunResult{
			ExecID: req.ExecID,
			Status: protocol.ExecStatusFailed,
			Error:  fmt.Sprintf("start command: %v", err),
		}
	}

	var runCtx context.Context
	var cancel context.CancelFunc
	if req.TimeoutSeconds > 0 {
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}

	ex := &supervisedExec{
		id:        req.ExecID,
		startedAt: time.Now(),
		stdout:    stdout,
		stderr:    stderr,
		cancel:    cancel,
		keepalive: make(chan time.Duration, 4),
		status:    protocol.ExecStatusRunning,
		doneCh:    make(chan struct{}),
	}

	s.mu.Lock()
	s.ensureInit()
	s.active[req.ExecID] = ex
	s.mu.Unlock()

	go s.supervise(runCtx, ex, cmd, mode, interval, maxSilent, grace, emit)

	return protocol.ExecRunResult{
		ExecID: req.ExecID,
		Status: protocol.ExecStatusRunning,
	}
}

func (s *execSupervisor) supervise(
	runCtx context.Context,
	ex *supervisedExec,
	cmd *exec.Cmd,
	mode protocol.ExecCheckMode,
	interval time.Duration,
	maxSilent int,
	grace time.Duration,
	emit func(protocol.ExecEventPayload),
) {
	defer close(ex.doneCh)
	defer ex.cancel()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var deadman *time.Timer
	var deadmanCh <-chan time.Time
	stopDeadman := func() {
		if deadman != nil {
			deadman.Stop()
			deadman = nil
			deadmanCh = nil
		}
	}
	defer stopDeadman()

	lastBytes := ex.totalBytes()
	silentCount := 0

	var waitErr error
	var timedOut, canceled, hungKilled bool
	var killReason string

loop:
	for {
		select {
		case waitErr = <-waitDone:
			break loop

		case <-runCtx.Done():
			if cause, _ := ex.termCause.Load().(string); cause == string(protocol.ExecStatusCanceled) {
				canceled = true
			} else if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				timedOut = true
				killReason = "overall timeout exceeded"
			} else {
				canceled = true
			}
			killExecTree(cmd, waitDone)
			waitErr = runCtx.Err()
			break loop

		case ext := <-ex.keepalive:
			// Orchestrator explicitly confirmed the command should keep running.
			stopDeadman()
			silentCount = 0
			lastBytes = ex.totalBytes()
			if ext > 0 {
				grace = ext
			}

		case <-deadmanCh:
			// Dead-man's switch fired: Orchestrator did not keepalive in time.
			timedOut = true
			killReason = "orchestrator check-in deadline expired without keepalive"
			killExecTree(cmd, waitDone)
			break loop

		case <-ticker.C:
			curBytes := ex.totalBytes()
			if curBytes > lastBytes {
				lastBytes = curBytes
				silentCount = 0
			} else {
				silentCount++
			}

			switch mode {
			case protocol.ExecCheckLocal:
				if silentCount >= maxSilent {
					hungKilled = true
					killReason = fmt.Sprintf("no output for %d check interval(s) (%s)", silentCount, interval*time.Duration(silentCount))
					killExecTree(cmd, waitDone)
					break loop
				}
			case protocol.ExecCheckOrchestrator:
				if emit != nil {
					emit(protocol.ExecEventPayload{
						ExecID:               ex.id,
						Kind:                 protocol.ExecEventCheckin,
						Status:               protocol.ExecStatusRunning,
						ElapsedSeconds:       int64(time.Since(ex.startedAt).Seconds()),
						LastOutputAgeSeconds: ex.lastOutputAgeSeconds(),
						SilentIntervals:      silentCount,
						OutputTail:           ex.combinedTail(execCheckinTailMaxByte),
					})
				}
				if deadman == nil {
					deadman = time.NewTimer(grace)
					deadmanCh = deadman.C
				}
			}
		}
	}

	res := buildExecResult(ex.id, ex.startedAt, ex.stdout, ex.stderr, waitErr, timedOut, canceled, hungKilled)
	if killReason != "" && res.Error == "" {
		res.Error = killReason
	}

	ex.mu.Lock()
	ex.status = res.Status
	ex.exitCode = res.ExitCode
	ex.errText = res.Error
	ex.finished = true
	ex.mu.Unlock()

	if emit != nil {
		emit(protocol.ExecEventPayload{
			ExecID:               ex.id,
			Kind:                 protocol.ExecEventFinished,
			Status:               res.Status,
			ExitCode:             res.ExitCode,
			ElapsedSeconds:       int64(time.Since(ex.startedAt).Seconds()),
			LastOutputAgeSeconds: ex.lastOutputAgeSeconds(),
			SilentIntervals:      silentCount,
			OutputTail:           ex.combinedTail(execCheckinTailMaxByte),
			Error:                res.Error,
		})
	}
}

// Cancel terminates an active supervised execution and its entire process tree.
func (s *execSupervisor) Cancel(execID string) protocol.ExecControlResult {
	s.mu.Lock()
	ex := s.active[execID]
	s.mu.Unlock()
	if ex == nil {
		return protocol.ExecControlResult{ExecID: execID, OK: false, Error: "exec not found"}
	}
	ex.termCause.CompareAndSwap(nil, string(protocol.ExecStatusCanceled))
	ex.cancel()
	select {
	case <-ex.doneCh:
	case <-time.After(execKillGrace + time.Second):
	}
	ex.mu.Lock()
	st := ex.status
	ex.mu.Unlock()
	return protocol.ExecControlResult{ExecID: execID, OK: true, Status: st}
}

// Keepalive disarms the orchestrator dead-man's switch for an active supervised exec.
func (s *execSupervisor) Keepalive(execID string, extendSeconds int) protocol.ExecControlResult {
	s.mu.Lock()
	ex := s.active[execID]
	s.mu.Unlock()
	if ex == nil {
		return protocol.ExecControlResult{ExecID: execID, OK: false, Error: "exec not found"}
	}
	ex.mu.Lock()
	done := ex.finished
	st := ex.status
	ex.mu.Unlock()
	if done {
		return protocol.ExecControlResult{ExecID: execID, OK: false, Status: st, Error: "exec already finished"}
	}
	var ext time.Duration
	if extendSeconds > 0 {
		ext = time.Duration(extendSeconds) * time.Second
	}
	select {
	case ex.keepalive <- ext:
	default:
	}
	return protocol.ExecControlResult{ExecID: execID, OK: true, Status: protocol.ExecStatusRunning}
}

// Status returns the live or terminal snapshot of a supervised execution.
func (s *execSupervisor) Status(execID string) protocol.ExecRunResult {
	s.mu.Lock()
	ex := s.active[execID]
	s.mu.Unlock()
	if ex == nil {
		return protocol.ExecRunResult{ExecID: execID, Status: protocol.ExecStatusRejected, Error: "exec not found"}
	}
	ex.mu.Lock()
	st := ex.status
	exitCode := ex.exitCode
	errText := ex.errText
	ex.mu.Unlock()
	return protocol.ExecRunResult{
		ExecID:               ex.id,
		Status:               st,
		ExitCode:             exitCode,
		DurationMS:           time.Since(ex.startedAt).Milliseconds(),
		LastOutputAgeSeconds: ex.lastOutputAgeSeconds(),
		StdoutTail:           redact.Secrets(string(ex.stdout.Bytes())),
		StderrTail:           redact.Secrets(string(ex.stderr.Bytes())),
		Truncated:            ex.stdout.Truncated() || ex.stderr.Truncated(),
		Error:                errText,
	}
}

func (ex *supervisedExec) totalBytes() int64 {
	return ex.stdout.TotalBytes() + ex.stderr.TotalBytes()
}

func (ex *supervisedExec) lastOutputAgeSeconds() int64 {
	t := max(ex.stdout.LastWriteNano(), ex.stderr.LastWriteNano())
	if t == 0 {
		return int64(time.Since(ex.startedAt).Seconds())
	}
	return int64(time.Since(time.Unix(0, t)).Seconds())
}

func (ex *supervisedExec) combinedTail(maxBytes int) string {
	out := redact.Secrets(string(ex.stdout.Bytes()))
	errOut := redact.Secrets(string(ex.stderr.Bytes()))
	combined := out
	if errOut != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += "[stderr] " + errOut
	}
	if len(combined) > maxBytes {
		combined = combined[len(combined)-maxBytes:]
	}
	return strings.TrimSpace(combined)
}

func buildExecCmd(req protocol.ExecRunPayload) (*exec.Cmd, *activityTailWriter, *activityTailWriter, error) {
	dir := strings.TrimSpace(req.Dir)
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir = home
		}
	}
	binary, args := execShellCommand(req.Shell, req.Command)
	env := shellenv.Environ()
	if len(req.Env) > 0 {
		env = append(append([]string(nil), env...), req.Env...)
	}
	cmd, _, err := launch.Command(nil, binary, args, dir, env)
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Dir = dir
	cmd.Env = env
	launch.SetGroup(cmd)
	cmd.WaitDelay = execKillGrace
	stdout := newActivityTailWriter(execOutputCap)
	stderr := newActivityTailWriter(execOutputCap)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd, stdout, stderr, nil
}

func execShellCommand(requestedShell, command string) (string, []string) {
	sh := strings.ToLower(strings.TrimSpace(requestedShell))
	if runtime.GOOS == "windows" {
		switch sh {
		case "pwsh", "powershell":
			return windowsPowerShell(), []string{"-NoProfile", "-NonInteractive", "-Command", command}
		case "cmd":
			return "cmd.exe", []string{"/C", command}
		case "git-bash", "bash", "sh":
			if p, ok := drivers.DetectGitBash(); ok && p != "" {
				return p, []string{"-c", command}
			}
		}
		if p, ok := drivers.DetectGitBash(); ok && p != "" {
			return p, []string{"-c", command}
		}
		return windowsPowerShell(), []string{"-NoProfile", "-NonInteractive", "-Command", command}
	}
	switch sh {
	case "bash", "zsh", "fish":
		if p, err := exec.LookPath(sh); err == nil && p != "" {
			return p, []string{"-c", command}
		}
	}
	return "sh", []string{"-c", command}
}

func windowsPowerShell() string {
	if p, err := exec.LookPath("pwsh.exe"); err == nil && p != "" {
		return p
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil && p != "" {
		return p
	}
	return "powershell.exe"
}

func killExecTree(cmd *exec.Cmd, waitDone <-chan error) {
	tree := launch.TreeOf(cmd)
	launch.KillGroup(cmd, false)
	select {
	case err := <-waitDone:
		_ = err
	case <-time.After(execKillGrace):
		launch.KillGroup(cmd, true)
		tree.Kill()
		select {
		case err := <-waitDone:
			_ = err
		case <-time.After(execKillGrace):
		}
	}
	// Ensure no orphaned grandchildren survived in the process tree.
	tree.Kill()
	_ = tree.Wait(500 * time.Millisecond)
}

func buildExecResult(
	execID string,
	started time.Time,
	stdout, stderr *activityTailWriter,
	waitErr error,
	timedOut, canceled, hungKilled bool,
) protocol.ExecRunResult {
	res := protocol.ExecRunResult{
		ExecID:               execID,
		DurationMS:           time.Since(started).Milliseconds(),
		StdoutTail:           redact.Secrets(string(stdout.Bytes())),
		StderrTail:           redact.Secrets(string(stderr.Bytes())),
		Truncated:            stdout.Truncated() || stderr.Truncated(),
		LastOutputAgeSeconds: 0,
	}
	switch {
	case hungKilled:
		res.Status = protocol.ExecStatusHungKilled
		res.Error = "killed by watchdog: no output progress"
	case timedOut:
		res.Status = protocol.ExecStatusTimedOut
		res.Error = "command timed out and process tree was killed"
	case canceled:
		res.Status = protocol.ExecStatusCanceled
		res.Error = "command canceled"
	case waitErr == nil:
		code := 0
		res.Status = protocol.ExecStatusCompleted
		res.ExitCode = &code
	default:
		res.Status = protocol.ExecStatusFailed
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code := exitErr.ExitCode()
			res.ExitCode = &code
		} else {
			res.Error = waitErr.Error()
		}
	}
	return res
}

// activityTailWriter wraps launch.TailBuffer while recording atomic byte count and
// last-write timestamp so watchdogs can detect output progress without locking.
type activityTailWriter struct {
	buf       *launch.TailBuffer
	capBytes  int64
	total     atomic.Int64
	lastWrite atomic.Int64
}

func newActivityTailWriter(maxBytes int) *activityTailWriter {
	return &activityTailWriter{
		buf:      launch.NewTailBuffer(maxBytes),
		capBytes: int64(maxBytes),
	}
}

func (w *activityTailWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if n > 0 {
		w.total.Add(int64(n))
		w.lastWrite.Store(time.Now().UnixNano())
	}
	return n, err
}

func (w *activityTailWriter) Bytes() []byte        { return []byte(w.buf.String()) }
func (w *activityTailWriter) TotalBytes() int64    { return w.total.Load() }
func (w *activityTailWriter) LastWriteNano() int64 { return w.lastWrite.Load() }
func (w *activityTailWriter) Truncated() bool      { return w.total.Load() > w.capBytes }
