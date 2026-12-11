package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/procs"
	"github.com/BryanSant/syre/internal/worker/redact"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

// Fleet commands (protocol/exec.go): shell commands the hub asks syred to run itself.
// Each runs in its own process group under a host process of its own (exec_host.go),
// which kills the command's whole process tree at its wall-clock limit, at its optional
// idle limit and on cancel. syred stopping ends none of them.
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
	// execStatePoll is how often syred reads a running command's record, and
	// execAlivePoll how often it checks that the command's host still lives.
	execStatePoll = 100 * time.Millisecond
	execAlivePoll = time.Second
	// execHostStartGrace is how long a host may take to record that it started the command.
	execHostStartGrace = 20 * time.Second
	// execProcStartSlack is how far a process's start time may be from the start its
	// record names and still be taken for the record's process (killExecProcess).
	execProcStartSlack = 30 * time.Second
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
		d.sendJSONWithID(protocol.MsgExecRunResult, env.ID, d.execs.Run(p))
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

// sendExecEvent reports a command's end, or a check-in of one that runs; the end is
// spooled (daemon_spool.go), so it reaches the hub after a reconnect too.
func (d *Daemon) sendExecEvent(ev protocol.ExecEventPayload) {
	if !ev.Status.Ended() {
		d.sendJSON(protocol.MsgExecCheckin, ev)
		return
	}
	d.sendJSON(protocol.MsgExecEvent, ev)
}

// execSupervisor is syred's side of this machine's fleet commands. It owns none of
// them: each runs under a host process of its own (exec_host.go) that outlives syred.
// The supervisor starts hosts, and watches the commands' directories: it answers
// exec.run, exec.status and exec.cancel from their files, sends the check-ins, and
// reports each end once. A syred that starts adopts the commands it finds (Adopt).
type execSupervisor struct {
	// dir holds one directory per command ("" when syred has no state folder).
	dir    string
	emit   func(protocol.ExecEventPayload)
	logger *slog.Logger
	// second is the length of a check interval's second (time.Second when 0; tests
	// shorten it).
	second time.Duration
	// host builds the command that hosts the run of a directory (nil: this binary's
	// exec-host command; tests run the test binary).
	host func(runDir string) (*exec.Cmd, error)
	// scope starts each host in a systemd user scope of its own: syred runs as a
	// systemd unit, and stopping a unit kills every process of the unit's control group.
	scope bool

	mu   sync.Mutex
	runs map[string]*execRun
	// stopped is closed when syred stops watching (StopWatching).
	stopped  chan struct{}
	stopOnce sync.Once
}

// newExecSupervisor watches the commands under dir and reports with emit.
func newExecSupervisor(dir string, emit func(protocol.ExecEventPayload), logger *slog.Logger) *execSupervisor {
	if logger == nil {
		logger = slog.Default()
	}
	return &execSupervisor{dir: dir, emit: emit, logger: logger, runs: map[string]*execRun{}, stopped: make(chan struct{})}
}

// execRun is one command as syred sees it: running under its host, or ended and kept for
// exec.status.
type execRun struct {
	s   *execSupervisor
	id  string
	dir string
	req protocol.ExecRunPayload
	// spawned is when this syred started the host (adopted runs: when it found them).
	spawned time.Time
	// exited is closed when the host this syred started has exited (nil for an adopted
	// run, whose host is another process's child).
	exited chan struct{}
	done   chan struct{} // closed when the end is known

	mu sync.Mutex
	// state is the host's last record read (the zero value until there is one).
	state execState
	ended bool
	// detached: exec.run was answered as running (or never answered: an adopted run), so
	// the end is reported by exec.event.
	detached bool
}

// Run starts req's command under a host of its own and waits up to req.WaitSeconds for
// it. One that ended is answered with its result; one still running is answered as
// running, and its end is reported with exec.event.
func (s *execSupervisor) Run(req protocol.ExecRunPayload) protocol.ExecRunResult {
	waitUntil := time.Now().Add(time.Duration(max(req.WaitSeconds, 0)) * time.Second)
	reject := func(why string) protocol.ExecRunResult {
		return protocol.ExecRunResult{ExecID: req.ExecID, Status: protocol.ExecStatusRejected, Error: why}
	}
	failed := func(err error) protocol.ExecRunResult {
		return protocol.ExecRunResult{ExecID: req.ExecID, Status: protocol.ExecStatusFailed, Error: "start command: " + err.Error()}
	}
	switch {
	case req.ExecID == "":
		return reject("exec_id is required")
	case !execIDPattern.MatchString(req.ExecID):
		return reject("exec_id must be letters, digits, '.', '_' and '-' (64 at most)")
	case strings.TrimSpace(req.Command) == "":
		return reject("command is required")
	}
	if why := protocol.ExecLimitsError(req.TimeoutSeconds, req.IdleTimeoutSeconds, req.CheckIntervalSeconds); why != "" {
		return reject(why)
	}

	r := &execRun{s: s, id: req.ExecID, dir: filepath.Join(s.dir, req.ExecID), req: req, spawned: time.Now(), done: make(chan struct{})}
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
	s.runs[r.id] = r
	s.mu.Unlock()

	if err := r.start(); err != nil {
		s.mu.Lock()
		delete(s.runs, r.id)
		s.mu.Unlock()
		if !errors.Is(err, os.ErrExist) {
			_ = os.RemoveAll(r.dir) // nothing ran: no record to keep
		}
		return failed(err)
	}
	go r.watch()

	wait := time.NewTimer(time.Until(waitUntil))
	defer wait.Stop()
	select {
	case <-r.done:
	case <-wait.C:
	case <-s.stopped: // syred stops: the next syred reports the end
	}
	r.mu.Lock()
	inline := r.ended
	if !inline {
		r.detached = true
		r.mark(execDetachedFile)
	}
	r.mu.Unlock()
	res := r.result(req.OutputBytes)
	if inline {
		// The answer carries the end: nothing reports it again.
		r.mark(execReportedFile)
	}
	return res
}

// execIDPattern is what an exec id may be: it names the command's directory.
var execIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// start writes the command's directory and request and starts its host, and returns once
// the host has recorded the command (state.json), or with why it did not.
func (r *execRun) start() error {
	if r.s.dir == "" {
		return errors.New("syred has no state folder on this machine")
	}
	dir := strings.TrimSpace(r.req.Dir)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("no home folder to run in: %w", err)
		}
		dir = home
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("dir %q is not a folder on this machine", dir)
	}
	binary, args, err := execShellCommand(r.req.Shell, r.req.Command)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.s.dir, 0o700); err != nil {
		return err
	}
	// Mkdir, not MkdirAll: a directory that exists is another command's.
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(execRequest{Run: r.req, Binary: binary, Args: args, Dir: dir})
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(r.dir, execRequestFile), b, 0o600); err != nil {
		return err
	}
	scope := r.s.scope
	for {
		host, err := r.spawnHost(scope)
		if err != nil {
			if !scope {
				return err
			}
			scope = false
			continue
		}
		err = r.awaitHost(host)
		if err == nil {
			return nil
		}
		if !scope {
			return err
		}
		// systemd-run could not make the scope (no user manager to ask): start the host
		// directly. It then lives as long as syred's unit lets it.
		r.s.logger.Warn("fleet command: no systemd scope for the command's host; started without", "exec_id", r.id, "err", err)
		scope = false
	}
}

// spawnHost starts the host process of the run, detached from syred, with the
// environment the command is to have (the host passes its own on).
func (r *execRun) spawnHost(scope bool) (*exec.Cmd, error) {
	var buildErr error
	cmd, err := startExecHost(func() *exec.Cmd {
		var host *exec.Cmd
		host, buildErr = r.s.hostCommand(r.dir)
		if buildErr != nil {
			return executil.Command("") // fails to start; buildErr says why
		}
		base := host.Env
		if base == nil {
			base = shellenv.Environ()
		}
		env := shellenv.Overlay(base, r.req.Env)
		if scope {
			if run, lerr := exec.LookPath("systemd-run"); lerr == nil {
				args := append([]string{"--user", "--scope", "--quiet", "--collect", "--description=Syre fleet command " + r.id, "--", host.Path}, host.Args[1:]...)
				host = executil.Command(run, args...)
			}
		}
		executil.HideWindow(host)
		host.Env = env
		host.Dir = r.s.dir
		return host
	})
	if buildErr != nil {
		return nil, buildErr
	}
	if err != nil {
		return nil, fmt.Errorf("start the command's host process: %w", err)
	}
	r.exited = make(chan struct{})
	go func(exited chan struct{}) {
		_ = cmd.Wait() // how the host ended is in state.json
		close(exited)
	}(r.exited)
	return cmd, nil
}

// hostCommand is the command that hosts the run of runDir.
func (s *execSupervisor) hostCommand(runDir string) (*exec.Cmd, error) {
	if s.host != nil {
		return s.host(runDir)
	}
	if testing.Testing() {
		// The running binary is a test binary: it has no exec-host command.
		return nil, errors.New("no exec host in tests: set execSupervisor.host")
	}
	exe, err := selfupdate.Executable()
	if err != nil {
		return nil, err
	}
	return executil.Command(exe, ExecHostCommand, "--dir", runDir), nil
}

// awaitHost waits until the host has recorded the command; an error when it exited
// without doing so, or did not within execHostStartGrace (it is then killed).
func (r *execRun) awaitHost(host *exec.Cmd) error {
	deadline := time.Now().Add(execHostStartGrace)
	for {
		if _, ok := readExecState(r.dir); ok {
			return nil
		}
		select {
		case <-r.exited:
			if _, ok := readExecState(r.dir); ok {
				return nil
			}
			return errors.New("the command's host process ended before it started the command")
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = host.Process.Kill() // it may be gone already
			<-r.exited
			return fmt.Errorf("the command's host process did not start the command in %s", execHostStartGrace)
		}
	}
}

// watch follows a command to its end: it reads the host's record, sends the check-ins,
// and notices a host that died. It ends without a word when syred stops watching.
func (r *execRun) watch() {
	poll := time.NewTicker(execStatePoll)
	defer poll.Stop()
	second := cmp.Or(r.s.second, time.Second)
	interval := time.Duration(r.req.CheckIntervalSeconds) * second
	var nextCheck time.Time
	lastAlive := time.Now()
	for {
		st, ok := readExecState(r.dir)
		if ok {
			r.mu.Lock()
			r.state = st
			r.mu.Unlock()
			if st.Status.Ended() {
				r.finish(st)
				return
			}
		}
		if time.Since(lastAlive) >= execAlivePoll {
			lastAlive = time.Now()
			if !execHostAlive(r.dir) {
				// A host writes the end before it lets go of its lock: read once more.
				if st, ok := readExecState(r.dir); ok && st.Status.Ended() {
					r.finish(st)
				} else {
					r.finish(r.hostDied())
				}
				return
			}
		}
		// Check-ins fall at whole intervals from the command's start, so a syred that
		// restarts neither starts the interval again nor sends one twice.
		if interval > 0 && ok {
			now := time.Now()
			if nextCheck.IsZero() {
				nextCheck = st.StartedAt.Add((now.Sub(st.StartedAt)/interval + 1) * interval)
			}
			if !now.Before(nextCheck) {
				nextCheck = st.StartedAt.Add((now.Sub(st.StartedAt)/interval + 1) * interval)
				if r.s.emit != nil {
					r.s.emit(r.event())
				}
			}
		}
		select {
		case <-poll.C:
		case <-r.s.stopped:
			return
		}
	}
}

// execHostAlive reports whether the host of dir lives: it holds the directory's lock
// for as long as it does (and no other process does, whatever its pid).
func execHostAlive(dir string) bool {
	l, err := filelock.TryLock(filepath.Join(dir, execLockFile))
	if err != nil {
		return errors.Is(err, filelock.ErrLocked)
	}
	l.Release()
	return false
}

// hostDied records a command whose host is gone without a word of its end: nothing
// enforces the command's limits any more, so what is left of it is killed, and it ends
// as failed.
func (r *execRun) hostDied() execState {
	r.mu.Lock()
	st := r.state
	r.mu.Unlock()
	if st.StartedAt.IsZero() {
		st.StartedAt = r.spawned.UTC()
	}
	killExecProcess(st.ChildPID, st.StartedAt)
	st.Version = execHostVersion
	st.EndedAt = time.Now().UTC()
	st.DurationMS = st.EndedAt.Sub(st.StartedAt).Milliseconds()
	st.Status, st.ExitCode = protocol.ExecStatusFailed, nil
	st.Error = "its host process died on this machine before the command ended; what was left of the command was killed"
	r.record(st)
	return st
}

// record writes st as the run's state.json (syred's own word, where the host left none).
func (r *execRun) record(st execState) {
	if err := writeExecState(r.dir, st); err != nil {
		r.s.logger.Warn("fleet command: could not record its end", "exec_id", r.id, "err", err)
	}
}

// killExecProcess kills the process tree of pid, when pid is still the process that
// started around at: process ids are reused, and one read from a file may by now name a
// stranger (after a reboot, most of all).
func killExecProcess(pid int, at time.Time) {
	if pid <= 0 {
		return
	}
	table, err := procs.ReadTable()
	if err != nil {
		return
	}
	for _, p := range table {
		if p.PID != pid {
			continue
		}
		if p.Start.IsZero() || p.Start.Before(at.Add(-execProcStartSlack)) || p.Start.After(at.Add(execProcStartSlack)) {
			return
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			return
		}
		cmd := &exec.Cmd{Process: proc}
		tree := launch.TreeOf(cmd)
		launch.KillGroup(cmd, true)
		tree.Kill()
		_ = tree.Wait(execKillGrace)
		_ = proc.Release() // the handle only; the process is dead
		return
	}
}

// finish records the end in memory and reports it when nobody was answered with it.
func (r *execRun) finish(st execState) {
	r.mu.Lock()
	r.state, r.ended = st, true
	detached := r.detached
	r.mu.Unlock()
	close(r.done)
	reapExecHost(st.HolderPID)
	if detached {
		r.report()
	}
}

// report sends the end as exec.event and marks it delivered. A canceled command sends
// none: the cancel was answered to whoever asked for it.
func (r *execRun) report() {
	if !execMarked(r.dir, execCancelFile) && r.s.emit != nil {
		r.s.emit(r.event())
	}
	r.mark(execReportedFile)
}

func (r *execRun) mark(name string) {
	if err := execMark(r.dir, name); err != nil {
		r.s.logger.Warn("fleet command: could not write its marker", "exec_id", r.id, "marker", name, "err", err)
	}
}

// started is when the command started (when its host was, until the host's record is read).
func (r *execRun) startedLocked() time.Time {
	if r.state.StartedAt.IsZero() {
		return r.spawned
	}
	return r.state.StartedAt
}

// idleFor is how long the command has written nothing: since the newer of its two output
// files changed.
func (r *execRun) idleFor(started time.Time) time.Duration {
	last := started
	for _, name := range []string{execStdoutFile, execStderrFile} {
		if fi, err := os.Stat(filepath.Join(r.dir, name)); err == nil && fi.Size() > 0 && fi.ModTime().After(last) {
			last = fi.ModTime()
		}
	}
	return max(time.Since(last), 0)
}

// result is the command's state now, with at most outputBytes of each stream's tail.
func (r *execRun) result(outputBytes int) protocol.ExecRunResult {
	if outputBytes <= 0 {
		outputBytes = protocol.ExecDefaultOutputBytes
	}
	outputBytes = min(outputBytes, protocol.ExecMaxOutputBytes)
	stdout, cutOut := readExecTail(filepath.Join(r.dir, execStdoutFile), outputBytes)
	stderr, cutErr := readExecTail(filepath.Join(r.dir, execStderrFile), outputBytes)
	res := protocol.ExecRunResult{ExecID: r.id, Stdout: stdout, Stderr: stderr, Truncated: cutOut || cutErr}
	r.mu.Lock()
	st, ended, started := r.state, r.ended, r.startedLocked()
	r.mu.Unlock()
	if ended {
		res.Status, res.ExitCode, res.Error, res.DurationMS = st.Status, st.ExitCode, st.Error, st.DurationMS
		return res
	}
	res.Status = protocol.ExecStatusRunning
	res.DurationMS = time.Since(started).Milliseconds()
	res.IdleSeconds = int64(r.idleFor(started).Seconds())
	return res
}

// event reports the command: what it was, how it ended (or, for a check-in, how long it
// has run and has been quiet), and the end of what it wrote (stderr when it did not
// complete and wrote any, else stdout).
func (r *execRun) event() protocol.ExecEventPayload {
	r.mu.Lock()
	st, ended, started := r.state, r.ended, r.startedLocked()
	r.mu.Unlock()
	ev := protocol.ExecEventPayload{
		ExecID: r.id, OriginChatID: r.req.OriginChatID, Status: protocol.ExecStatusRunning,
		Command: textutil.EllipsizeRunes(textutil.FirstLine(strings.TrimSpace(r.req.Command)), execEventCommandRunes),
	}
	if ended {
		ev.Status, ev.ExitCode, ev.Error, ev.DurationMS, ev.EndedAt = st.Status, st.ExitCode, st.Error, st.DurationMS, st.EndedAt.UTC()
	} else {
		ev.DurationMS = time.Since(started).Milliseconds()
		ev.IdleSeconds = int64(r.idleFor(started) / time.Second)
	}
	if ended && st.Status != protocol.ExecStatusCompleted {
		ev.OutputTail, _ = readExecTail(filepath.Join(r.dir, execStderrFile), protocol.ExecEventOutputBytes)
	}
	if ev.OutputTail == "" {
		ev.OutputTail, _ = readExecTail(filepath.Join(r.dir, execStdoutFile), protocol.ExecEventOutputBytes)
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

// Cancel answers exec.cancel: has the host kill a running command's tree and returns how
// it ended; an ended one is returned as it ended.
func (s *execSupervisor) Cancel(p protocol.ExecControlPayload) protocol.ExecRunResult {
	r := s.get(p.ExecID)
	if r == nil {
		return execUnknown(p.ExecID)
	}
	select {
	case <-r.done:
	default:
		r.mark(execCancelFile)
		select {
		case <-r.done:
		case <-time.After(3*execKillGrace + time.Second + execCancelPoll):
		}
	}
	return r.result(p.OutputBytes)
}

// Adopt takes over the commands earlier syreds left in the directory. One that still
// runs is watched like any other, and its end reported with exec.event. One that ended
// with nobody told is reported now. One whose host is gone is reported failed. One whose
// record another version of Syre wrote is killed and reported canceled.
func (s *execSupervisor) Adopt() {
	if s.dir == "" {
		return
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return // no directory: no commands
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s.adopt(e.Name())
	}
	s.mu.Lock()
	s.pruneLocked(time.Now())
	s.mu.Unlock()
}

func (s *execSupervisor) adopt(id string) {
	dir := filepath.Join(s.dir, id)
	s.mu.Lock()
	if _, known := s.runs[id]; known {
		s.mu.Unlock()
		return // this syred started it
	}
	req, err := readExecRequest(dir)
	if err != nil || req.Run.ExecID != id {
		s.mu.Unlock()
		// No request syred can read: nobody to tell. What still runs there is killed.
		if h, ok := readExecStateHeader(dir); ok {
			killExecProcess(h.HolderPID, h.StartedAt)
			killExecProcess(h.ChildPID, h.StartedAt)
		}
		if !execHostAlive(dir) {
			_ = os.RemoveAll(dir) // tried again at the next start if a file is still held
		}
		return
	}
	r := &execRun{s: s, id: id, dir: dir, req: req.Run, spawned: time.Now(), done: make(chan struct{}), detached: true}
	s.runs[id] = r
	s.mu.Unlock()

	if h, ok := readExecStateHeader(dir); ok && h.Version != execHostVersion {
		if execMarked(dir, execReportedFile) {
			// Ended and told before the update; its record cannot be read any more.
			s.mu.Lock()
			delete(s.runs, id)
			s.mu.Unlock()
			_ = os.RemoveAll(dir) // tried again at the next start
			return
		}
		r.mark(execDetachedFile)
		r.finish(r.hostChanged(h))
		return
	}
	if st, ok := readExecState(dir); ok && st.Status.Ended() {
		r.mu.Lock()
		r.state, r.ended = st, true
		r.mu.Unlock()
		close(r.done)
		if !execMarked(dir, execReportedFile) {
			r.report()
		}
		return
	}
	// Still running, or its host died: the watch tells which. Its exec.run can no longer
	// be answered, so the end is an event.
	if st, ok := readExecState(dir); ok {
		r.mu.Lock()
		r.state = st
		r.mu.Unlock()
	}
	r.mark(execDetachedFile)
	go r.watch()
}

// hostChanged ends a command whose record another version of Syre wrote: this syred
// does not read that record, so it cannot watch the command. Its host and its tree are
// killed, and it ends as canceled.
func (r *execRun) hostChanged(h execStateHeader) execState {
	killExecProcess(h.HolderPID, h.StartedAt)
	killExecProcess(h.ChildPID, h.StartedAt)
	st := execState{execStateHeader: execStateHeader{Version: execHostVersion, HolderPID: h.HolderPID, ChildPID: h.ChildPID, StartedAt: h.StartedAt}}
	if st.StartedAt.IsZero() {
		st.StartedAt = r.spawned.UTC()
	}
	st.EndedAt = time.Now().UTC()
	st.DurationMS = st.EndedAt.Sub(st.StartedAt).Milliseconds()
	st.Status = protocol.ExecStatusCanceled
	st.Error = "killed: a Syre update on this machine changed how commands are hosted, and the new syred cannot watch a command the version before started; run it again"
	r.record(st)
	return st
}

// StopWatching ends syred's watch of the commands: syred is stopping. The commands run
// on under their hosts, and the next syred adopts them.
func (s *execSupervisor) StopWatching() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() { close(s.stopped) })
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
// ended ones beyond execKeepEnded, and removes their directories. One whose end is not
// delivered yet is kept.
func (s *execSupervisor) pruneLocked(now time.Time) {
	type ended struct {
		r  *execRun
		at time.Time
	}
	var done []ended
	for _, r := range s.runs {
		r.mu.Lock()
		if r.ended {
			done = append(done, ended{r, r.state.EndedAt})
		}
		r.mu.Unlock()
	}
	sort.Slice(done, func(i, j int) bool { return done[i].at.After(done[j].at) })
	for i, e := range done {
		if (i >= execKeepEnded || now.Sub(e.at) > execKeepFor) && execMarked(e.r.dir, execReportedFile) {
			delete(s.runs, e.r.id)
			_ = os.RemoveAll(e.r.dir) // what cannot go now goes at syred's next start
		}
	}
}

func execUnknown(id string) protocol.ExecRunResult {
	return protocol.ExecRunResult{ExecID: id, Status: protocol.ExecStatusUnknown,
		Error: "this machine has no record of the command: it ended over an hour ago, or never ran here"}
}

// readExecTail returns the last n bytes of an output file, secrets redacted, cut at a
// line start when it can be and never inside a character; cut reports that more was
// written before it (a file the host cut back is always longer than n: execLogKeep).
func readExecTail(path string, n int) (text string, cut bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", false
	}
	size := fi.Size()
	from := max(size-int64(n), 0)
	buf := make([]byte, size-from)
	got, err := f.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false
	}
	s := string(buf[:got])
	if cut = from > 0; cut {
		if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 && i < n/4 {
			s = s[i+1:]
		}
	}
	return redact.Secrets(strings.ToValidUTF8(s, "")), cut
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

// execDir is where the fleet commands of the syred with workerID live under stateDir
// ("" when there is no state folder): syreds that share a state folder keep theirs apart.
func execDir(stateDir, workerID string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "exec", cmp.Or(workerID, "default"))
}
