package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

// Fleet commands (protocol/exec.go): shell commands the hub asks syred to run itself.
// Each runs in its own process group under a wall-clock limit and an optional idle limit,
// and its whole process tree is killed at either, on cancel, and when syred stops.
const (
	// execKillGrace is how long a command gets to exit after the polite kill before the
	// hard one.
	execKillGrace = 2 * time.Second
	// execMaxRunning bounds the commands running at once on this machine.
	execMaxRunning = 32
	// execKeepEnded and execKeepFor bound the ended commands kept for exec.status.
	execKeepEnded = 200
	execKeepFor   = time.Hour
	// execIdleTick bounds how late the idle limit is noticed.
	execIdleTick = 5 * time.Second
	// execEventCommandRunes clips the command an exec.event names.
	execEventCommandRunes = 80
)

// attachExecHandlers registers the fleet command requests.
func (d *Daemon) attachExecHandlers() {
	d.handlers.Handle(protocol.MsgExecRun, d.recvExecRun)
	d.handlers.Handle(protocol.MsgExecCancel, d.recvExecCancel)
	d.handlers.Handle(protocol.MsgExecStatus, d.recvExecStatus)
}

func (d *Daemon) recvExecRun(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecRunPayload](env)
	if err != nil {
		return
	}
	// The reply waits for the command (WaitSeconds): never on the read loop.
	go func() {
		d.sendJSONWithID(protocol.MsgExecRunResult, env.ID, d.execs.Run(p, d.sendExecEvent))
	}()
}

func (d *Daemon) recvExecCancel(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecControlPayload](env)
	if err != nil {
		return
	}
	go func() {
		d.sendJSONWithID(protocol.MsgExecCancelResult, env.ID, d.execs.Cancel(p))
	}()
}

func (d *Daemon) recvExecStatus(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExecControlPayload](env)
	if err != nil {
		return
	}
	d.sendJSONWithID(protocol.MsgExecStatusResult, env.ID, d.execs.Status(p))
}

// sendExecEvent reports a command's end; the message is spooled (daemon_spool.go), so it
// reaches the hub after a reconnect too.
func (d *Daemon) sendExecEvent(ev protocol.ExecEventPayload) {
	if !ev.Status.Ended() {
		d.sendJSON(protocol.MsgExecCheckin, ev)
		return
	}
	d.sendJSON(protocol.MsgExecEvent, ev)
}

// execEnd is why a command was killed ("" when it exited by itself).
type execEnd string

const (
	execEndNone     execEnd = ""
	execEndTimeout  execEnd = "timeout"
	execEndIdle     execEnd = "idle"
	execEndCanceled execEnd = "canceled"
	execEndShutdown execEnd = "shutdown"
)

// execSupervisor owns this machine's fleet commands. The zero value is ready.
type execSupervisor struct {
	mu   sync.Mutex
	runs map[string]*execRun
	// second is the length of a check interval's second (time.Second when 0; tests
	// shorten it).
	second time.Duration
}

// execRun is one command: running, or ended and kept for exec.status.
type execRun struct {
	id      string
	req     protocol.ExecRunPayload
	started time.Time
	stdout  *execOutput
	stderr  *execOutput
	kill    chan execEnd // buffered: a kill request never blocks
	done    chan struct{}

	mu       sync.Mutex
	ended    bool
	endedAt  time.Time
	status   protocol.ExecStatus
	exitCode *int
	errText  string
	duration time.Duration
	// detached: exec.run was answered as running, so the end is reported by exec.event.
	detached bool
}

// Run starts req's command and waits up to req.WaitSeconds for it. One that ended is
// answered with its result; one still running is answered as running, and emit gets its
// end.
func (s *execSupervisor) Run(req protocol.ExecRunPayload, emit func(protocol.ExecEventPayload)) protocol.ExecRunResult {
	reject := func(why string) protocol.ExecRunResult {
		return protocol.ExecRunResult{ExecID: req.ExecID, Status: protocol.ExecStatusRejected, Error: why}
	}
	switch {
	case req.ExecID == "":
		return reject("exec_id is required")
	case strings.TrimSpace(req.Command) == "":
		return reject("command is required")
	}
	if why := protocol.ExecLimitsError(req.TimeoutSeconds, req.IdleTimeoutSeconds, req.CheckIntervalSeconds); why != "" {
		return reject(why)
	}

	s.mu.Lock()
	s.pruneLocked(time.Now())
	if _, dup := s.runs[req.ExecID]; dup {
		s.mu.Unlock()
		return reject("exec_id is already in use")
	}
	if s.runningLocked() >= execMaxRunning {
		s.mu.Unlock()
		return reject(fmt.Sprintf("%d commands are already running on this machine", execMaxRunning))
	}
	cmd, stdout, stderr, err := buildExecCmd(req)
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		s.mu.Unlock()
		return protocol.ExecRunResult{ExecID: req.ExecID, Status: protocol.ExecStatusFailed, Error: "start command: " + err.Error()}
	}
	r := &execRun{
		id: req.ExecID, req: req, started: time.Now(), stdout: stdout, stderr: stderr,
		kill: make(chan execEnd, 4), done: make(chan struct{}), status: protocol.ExecStatusRunning,
	}
	if s.runs == nil {
		s.runs = map[string]*execRun{}
	}
	s.runs[r.id] = r
	s.mu.Unlock()

	go r.supervise(cmd, emit, cmp.Or(s.second, time.Second))

	wait := time.NewTimer(time.Duration(max(req.WaitSeconds, 0)) * time.Second)
	defer wait.Stop()
	select {
	case <-r.done:
	case <-wait.C:
	}
	r.mu.Lock()
	if !r.ended {
		r.detached = true
	}
	r.mu.Unlock()
	return r.result(req.OutputBytes)
}

// supervise waits for the command, kills its tree at a limit or on request, records the
// end, and reports it when the run request was already answered.
func (r *execRun) supervise(cmd *exec.Cmd, emit func(protocol.ExecEventPayload), second time.Duration) {
	waitDone := make(chan error, 1)
	reaped := make(chan struct{})
	go func() { waitDone <- cmd.Wait(); close(reaped) }()

	// No wall-clock limit (a command with check-ins may have none): a nil channel.
	var limitC <-chan time.Time
	if r.req.TimeoutSeconds > 0 {
		limit := time.NewTimer(time.Duration(r.req.TimeoutSeconds) * time.Second)
		defer limit.Stop()
		limitC = limit.C
	}
	var checkC <-chan time.Time
	if r.req.CheckIntervalSeconds > 0 {
		t := time.NewTicker(time.Duration(r.req.CheckIntervalSeconds) * second)
		defer t.Stop()
		checkC = t.C
	}
	var idleC <-chan time.Time
	idle := time.Duration(r.req.IdleTimeoutSeconds) * time.Second
	if idle > 0 {
		t := time.NewTicker(min(execIdleTick, max(idle/4, 50*time.Millisecond)))
		defer t.Stop()
		idleC = t.C
	}

	var waitErr error
	end := execEndNone
loop:
	for {
		select {
		case waitErr = <-waitDone:
			break loop
		case <-limitC:
			end = execEndTimeout
		case end = <-r.kill:
		case <-checkC:
			// A check-in: the command goes on whatever comes of it.
			if emit != nil {
				emit(r.event())
			}
			continue
		case <-idleC:
			if r.idleFor() < idle {
				continue
			}
			end = execEndIdle
		}
		killExecTree(cmd, reaped)
		break loop
	}

	r.mu.Lock()
	r.ended, r.endedAt, r.duration = true, time.Now(), time.Since(r.started)
	r.status, r.exitCode, r.errText = execOutcome(end, waitErr, r.req)
	detached := r.detached
	r.mu.Unlock()
	close(r.done)

	// A cancel is answered to whoever asked for it: no event (and so no pulse) repeats it.
	if detached && end != execEndCanceled && emit != nil {
		emit(r.event())
	}
}

// execOutcome is the status, exit code and reason of a command that ended with waitErr,
// killed for end.
func execOutcome(end execEnd, waitErr error, req protocol.ExecRunPayload) (protocol.ExecStatus, *int, string) {
	switch end {
	case execEndTimeout:
		return protocol.ExecStatusTimedOut, nil, fmt.Sprintf("killed at its %ds limit", req.TimeoutSeconds)
	case execEndIdle:
		return protocol.ExecStatusStalled, nil, fmt.Sprintf("killed: no output for %ds", req.IdleTimeoutSeconds)
	case execEndCanceled:
		return protocol.ExecStatusCanceled, nil, "canceled"
	case execEndShutdown:
		return protocol.ExecStatusCanceled, nil, "killed: syred stopped on this machine"
	case execEndNone:
	}
	if waitErr == nil {
		code := 0
		return protocol.ExecStatusCompleted, &code, ""
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code := exitErr.ExitCode()
		return protocol.ExecStatusFailed, &code, ""
	}
	return protocol.ExecStatusFailed, nil, waitErr.Error()
}

// idleFor is how long the command has written nothing.
func (r *execRun) idleFor() time.Duration {
	last := max(r.stdout.lastWrite.Load(), r.stderr.lastWrite.Load())
	if last == 0 {
		return time.Since(r.started)
	}
	return time.Since(time.Unix(0, last))
}

// result is the command's state now, with at most outputBytes of each stream's tail.
func (r *execRun) result(outputBytes int) protocol.ExecRunResult {
	if outputBytes <= 0 {
		outputBytes = protocol.ExecDefaultOutputBytes
	}
	outputBytes = min(outputBytes, protocol.ExecMaxOutputBytes)
	stdout, cutOut := r.stdout.tail(outputBytes)
	stderr, cutErr := r.stderr.tail(outputBytes)
	res := protocol.ExecRunResult{ExecID: r.id, Stdout: stdout, Stderr: stderr, Truncated: cutOut || cutErr}
	r.mu.Lock()
	defer r.mu.Unlock()
	res.Status, res.ExitCode, res.Error = r.status, r.exitCode, r.errText
	if r.ended {
		res.DurationMS = r.duration.Milliseconds()
	} else {
		res.DurationMS = time.Since(r.started).Milliseconds()
		res.IdleSeconds = int64(r.idleFor().Seconds())
	}
	return res
}

// event reports the ended command: what it was, how it ended, and the end of what it
// wrote (stderr when it did not complete and wrote any, else stdout).
func (r *execRun) event() protocol.ExecEventPayload {
	r.mu.Lock()
	ev := protocol.ExecEventPayload{
		ExecID: r.id, OriginChatID: r.req.OriginChatID, Status: r.status, ExitCode: r.exitCode,
		DurationMS: r.duration.Milliseconds(), Error: r.errText,
		Command: textutil.EllipsizeRunes(textutil.FirstLine(strings.TrimSpace(r.req.Command)), execEventCommandRunes),
	}
	ended := r.ended
	failed := ended && r.status != protocol.ExecStatusCompleted
	if ended {
		ev.EndedAt = r.endedAt.UTC()
	} else {
		ev.DurationMS = time.Since(r.started).Milliseconds()
	}
	r.mu.Unlock()
	if !ended {
		ev.IdleSeconds = int64(r.idleFor() / time.Second)
	}
	if failed {
		ev.OutputTail, _ = r.stderr.tail(protocol.ExecEventOutputBytes)
	}
	if ev.OutputTail == "" {
		ev.OutputTail, _ = r.stdout.tail(protocol.ExecEventOutputBytes)
	}
	return ev
}

// Status answers exec.status: the command's state and output so far.
func (s *execSupervisor) Status(p protocol.ExecControlPayload) protocol.ExecRunResult {
	r := s.get(p.ExecID)
	if r == nil {
		return execUnknown(p.ExecID)
	}
	return r.result(p.OutputBytes)
}

// Cancel answers exec.cancel: kills a running command's tree and returns how it ended; an
// ended one is returned as it ended.
func (s *execSupervisor) Cancel(p protocol.ExecControlPayload) protocol.ExecRunResult {
	r := s.get(p.ExecID)
	if r == nil {
		return execUnknown(p.ExecID)
	}
	r.requestKill(execEndCanceled)
	select {
	case <-r.done:
	case <-time.After(3*execKillGrace + time.Second):
	}
	return r.result(p.OutputBytes)
}

// CloseAll kills every running command's tree: syred is stopping. Their ends are
// reported (and spooled) like any other.
func (s *execSupervisor) CloseAll() {
	s.mu.Lock()
	var running []*execRun
	for _, r := range s.runs {
		running = append(running, r)
	}
	s.mu.Unlock()
	for _, r := range running {
		// Its end is reported whether or not the run request was answered yet.
		r.mu.Lock()
		if !r.ended {
			r.detached = true
		}
		r.mu.Unlock()
		r.requestKill(execEndShutdown)
	}
	deadline := time.After(3*execKillGrace + time.Second)
	for _, r := range running {
		select {
		case <-r.done:
		case <-deadline:
			return
		}
	}
}

func (r *execRun) requestKill(why execEnd) {
	select {
	case r.kill <- why:
	default: // a kill is already asked for
	}
}

func (s *execSupervisor) get(id string) *execRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[id]
}

func (s *execSupervisor) runningLocked() int {
	n := 0
	for _, r := range s.runs {
		r.mu.Lock()
		if !r.ended {
			n++
		}
		r.mu.Unlock()
	}
	return n
}

// pruneLocked forgets commands that ended more than execKeepFor ago, and the oldest
// ended ones beyond execKeepEnded.
func (s *execSupervisor) pruneLocked(now time.Time) {
	type ended struct {
		id string
		at time.Time
	}
	var done []ended
	for id, r := range s.runs {
		r.mu.Lock()
		if r.ended {
			done = append(done, ended{id, r.endedAt})
		}
		r.mu.Unlock()
	}
	sort.Slice(done, func(i, j int) bool { return done[i].at.After(done[j].at) })
	for i, e := range done {
		if i >= execKeepEnded || now.Sub(e.at) > execKeepFor {
			delete(s.runs, e.id)
		}
	}
}

func execUnknown(id string) protocol.ExecRunResult {
	return protocol.ExecRunResult{ExecID: id, Status: protocol.ExecStatusUnknown,
		Error: "this machine has no record of the command: syred restarted since, or it ended over an hour ago"}
}

// buildExecCmd prepares req's command in its own process group: in req.Dir (the home
// folder when empty), with req.Env laid over syred's environment.
func buildExecCmd(req protocol.ExecRunPayload) (*exec.Cmd, *execOutput, *execOutput, error) {
	dir := strings.TrimSpace(req.Dir)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("no home folder to run in: %w", err)
		}
		dir = home
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, nil, nil, fmt.Errorf("dir %q is not a folder on this machine", dir)
	}
	binary, args, err := execShellCommand(req.Shell, req.Command)
	if err != nil {
		return nil, nil, nil, err
	}
	cmd, _, err := launch.Command(nil, binary, args, dir, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Dir = dir
	cmd.Env = shellenv.Overlay(shellenv.Environ(), req.Env)
	launch.SetGroup(cmd)
	cmd.WaitDelay = execKillGrace
	stdout, stderr := newExecOutput(), newExecOutput()
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd, stdout, stderr, nil
}

// execShellCommand is the shell invocation for command: the shell asked for, else the
// machine's default (sh; on Windows Git Bash when installed, else PowerShell). A shell
// asked for by name that this machine lacks is an error, not a silent substitute: the
// command was written for that shell.
func execShellCommand(requested, command string) (string, []string, error) {
	sh := strings.ToLower(strings.TrimSpace(requested))
	if runtime.GOOS == "windows" {
		switch sh {
		case "pwsh", "powershell":
			return windowsPowerShell(), []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		case "cmd":
			return "cmd.exe", []string{"/C", command}, nil
		case "", "bash", "sh", "git-bash":
			if p, ok := drivers.DetectGitBash(); ok && p != "" {
				return p, []string{"-c", command}, nil
			}
			if sh != "" {
				return "", nil, errors.New("this Windows machine has no Git Bash; use shell=pwsh or shell=cmd")
			}
			return windowsPowerShell(), []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		}
		return "", nil, fmt.Errorf("unknown shell %q for Windows (pwsh, cmd, bash)", requested)
	}
	switch sh {
	case "", "sh":
		return "sh", []string{"-c", command}, nil
	case "bash", "zsh", "fish":
		p, err := exec.LookPath(sh)
		if err != nil {
			return "", nil, fmt.Errorf("this machine has no %s", sh)
		}
		return p, []string{"-c", command}, nil
	}
	return "", nil, fmt.Errorf("unknown shell %q (sh, bash, zsh, fish)", requested)
}

func windowsPowerShell() string {
	for _, name := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return "powershell.exe"
}

// killExecTree kills cmd's process group, politely and then hard, and what is left of its
// tree, and waits for cmd to be reaped.
func killExecTree(cmd *exec.Cmd, reaped <-chan struct{}) {
	tree := launch.TreeOf(cmd)
	launch.KillGroup(cmd, false)
	select {
	case <-reaped:
	case <-time.After(execKillGrace):
		launch.KillGroup(cmd, true)
		tree.Kill()
		select {
		case <-reaped:
		case <-time.After(execKillGrace):
		}
	}
	// A grandchild that left the group must not outlive the command.
	tree.Kill()
	_ = tree.Wait(500 * time.Millisecond)
}

// execOutput keeps the end of one output stream (the last ExecMaxOutputBytes), how much
// was written in all, and when it was last written.
type execOutput struct {
	buf       *launch.TailBuffer
	total     atomic.Int64
	lastWrite atomic.Int64 // unix nanoseconds; 0 = never
}

func newExecOutput() *execOutput {
	return &execOutput{buf: launch.NewTailBuffer(protocol.ExecMaxOutputBytes)}
}

func (w *execOutput) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if n > 0 {
		w.total.Add(int64(n))
		w.lastWrite.Store(time.Now().UnixNano())
	}
	return n, err
}

// tail returns the last n bytes written, secrets redacted, cut at a line start when it
// can be and never inside a character; cut reports that more was written before it.
func (w *execOutput) tail(n int) (text string, cut bool) {
	s := w.buf.String()
	cut = w.total.Load() > int64(len(s))
	if len(s) > n {
		s, cut = s[len(s)-n:], true
		if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 && i < n/4 {
			s = s[i+1:]
		}
	}
	return redact.Secrets(strings.ToValidUTF8(s, "")), cut
}
