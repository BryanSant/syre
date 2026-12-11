package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/launch"
)

// A fleet command is owned by a host process (`syred exec-host --dir <run dir>`), not by
// syred: the host outlives syred, so a restart or an update of syred ends no command.
// The host starts the command, enforces its limits and records how it ended. It and
// syred talk through the files of the command's directory only (docs/design/fleet-exec.md):
//
//	request.json  what to run (syred writes it before it starts the host)
//	lock          locked by the host while it lives: a host is alive when this is held
//	state.json    the host's record: running, then how the command ended
//	stdout.log    the command's output, bounded (execLog)
//	stderr.log
//	cancel        syred creates it to have the host kill the command
//	detached      syred answered exec.run as running: the end goes out as exec.event
//	reported      the end was delivered (in the answer to exec.run, or as exec.event)
const (
	execRequestFile  = "request.json"
	execLockFile     = "lock"
	execStateFile    = "state.json"
	execStdoutFile   = "stdout.log"
	execStderrFile   = "stderr.log"
	execCancelFile   = "cancel"
	execDetachedFile = "detached"
	execReportedFile = "reported"
)

// ExecHostCommand is the hidden syred command that hosts one fleet command.
const ExecHostCommand = "exec-host"

// execHostVersion is the version of state.json. A syred that finds another version does
// not read the record: it kills that command and reports it canceled (execSupervisor.Adopt).
// Every version keeps the fields of execStateHeader, which is what that kill needs.
const execHostVersion = 1

const (
	// execCancelPoll is how often the host looks for the cancel file.
	execCancelPoll = 200 * time.Millisecond
	// execLogKeep is what a full output file is cut back to, and execLogMax when: one byte
	// more than a result may carry, so a file that was cut always reads as longer than any
	// tail asked of it.
	execLogKeep = protocol.ExecMaxOutputBytes + 1
	execLogMax  = 4 * protocol.ExecMaxOutputBytes
)

// execRequest is request.json: the hub's request and what syred resolved for the host.
type execRequest struct {
	Run protocol.ExecRunPayload `json:"run"`
	// Binary and Args are the shell invocation of Run.Command; Dir is where it runs.
	Binary string   `json:"binary"`
	Args   []string `json:"args"`
	Dir    string   `json:"dir"`
}

// execStateHeader is the part of state.json every version of it has.
type execStateHeader struct {
	Version   int       `json:"version"`
	HolderPID int       `json:"holder_pid"`
	ChildPID  int       `json:"child_pid,omitzero"`
	StartedAt time.Time `json:"started_at"`
}

// execState is state.json: written by the host when the command has started (Status
// running) and when it has ended.
type execState struct {
	execStateHeader
	Status     protocol.ExecStatus `json:"status"`
	ExitCode   *int                `json:"exit_code,omitzero"`
	EndedAt    time.Time           `json:"ended_at,omitzero"`
	DurationMS int64               `json:"duration_ms,omitzero"`
	Error      string              `json:"error,omitempty"`
}

func readExecRequest(dir string) (execRequest, error) {
	var req execRequest
	b, err := os.ReadFile(filepath.Join(dir, execRequestFile))
	if err != nil {
		return req, err
	}
	if err := json.Unmarshal(b, &req); err != nil {
		return req, fmt.Errorf("%s: %w", execRequestFile, err)
	}
	return req, nil
}

// readExecStateHeader reads the version and process ids of dir's state.json; false when
// there is none yet (or it is being replaced this instant: the caller reads again).
func readExecStateHeader(dir string) (execStateHeader, bool) {
	var h execStateHeader
	b, err := os.ReadFile(filepath.Join(dir, execStateFile))
	if err != nil || json.Unmarshal(b, &h) != nil {
		return h, false
	}
	return h, true
}

// readExecState reads dir's state.json; false when there is none of this version.
func readExecState(dir string) (execState, bool) {
	var st execState
	b, err := os.ReadFile(filepath.Join(dir, execStateFile))
	if err != nil || json.Unmarshal(b, &st) != nil || st.Version != execHostVersion {
		return st, false
	}
	return st, true
}

// writeExecState replaces dir's state.json (a temporary file renamed over it: a reader
// sees the old record or the new one, never part of one).
func writeExecState(dir string, st execState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, execStateFile), b, 0o600)
}

// execMark creates dir's marker file name (cancel, detached, reported).
func execMark(dir, name string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func execMarked(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// execEnd is why a command was killed ("" when it exited by itself).
type execEnd string

const (
	execEndNone     execEnd = ""
	execEndTimeout  execEnd = "timeout"
	execEndIdle     execEnd = "idle"
	execEndCanceled execEnd = "canceled"
	// execEndHostStopped: the host itself was told to stop (a signal: the machine shuts
	// down, or somebody killed it politely).
	execEndHostStopped execEnd = "host_stopped"
)

// RunExecHost hosts the fleet command of dir (`syred exec-host`): it starts the command
// request.json names, kills its process tree at its limits or when the cancel file
// appears, and records the start and the end in state.json. It returns when the command
// is over.
func RunExecHost(dir string) error {
	// Held for this process's life: syred takes a host for dead when it can lock this.
	lock, err := filelock.TryLock(filepath.Join(dir, execLockFile))
	if err != nil {
		return fmt.Errorf("lock %s: %w", dir, err)
	}
	defer lock.Release()
	req, err := readExecRequest(dir)
	if err != nil {
		return err
	}
	stdout, err := openExecLog(filepath.Join(dir, execStdoutFile))
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderr, err := openExecLog(filepath.Join(dir, execStderrFile))
	if err != nil {
		return err
	}
	defer stderr.Close()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)

	// The command inherits this process's environment: syred started the host with the
	// environment the command is to have.
	cmd := executil.Command(req.Binary, req.Args...)
	cmd.Dir = req.Dir
	launch.SetGroup(cmd)
	cmd.WaitDelay = execKillGrace
	cmd.Stdout, cmd.Stderr = stdout, stderr

	st := execState{execStateHeader: execStateHeader{Version: execHostVersion, HolderPID: os.Getpid(), StartedAt: time.Now().UTC()}}
	if err := cmd.Start(); err != nil {
		st.Status, st.Error, st.EndedAt = protocol.ExecStatusFailed, "start command: "+err.Error(), st.StartedAt
		return writeExecState(dir, st)
	}
	st.ChildPID, st.Status = cmd.Process.Pid, protocol.ExecStatusRunning
	waitDone := make(chan error, 1)
	reaped := make(chan struct{})
	go func() { waitDone <- cmd.Wait(); close(reaped) }()
	if err := writeExecState(dir, st); err != nil {
		// syred cannot learn of this command: it must not run unseen.
		killExecTree(cmd, reaped)
		return err
	}

	end, waitErr := hostExecCommand(dir, req.Run, cmd, st.StartedAt, waitDone, reaped, stop, stdout, stderr)
	st.EndedAt = time.Now().UTC()
	st.DurationMS = st.EndedAt.Sub(st.StartedAt).Milliseconds()
	st.Status, st.ExitCode, st.Error = execOutcome(end, waitErr, req.Run)
	stdout.Close()
	stderr.Close()
	return writeExecState(dir, st)
}

// hostExecCommand waits for the started command and kills its tree at a limit, on a
// cancel and when the host is told to stop. It returns why it killed it (execEndNone:
// the command ended by itself, with waitErr).
func hostExecCommand(dir string, run protocol.ExecRunPayload, cmd *exec.Cmd, started time.Time,
	waitDone <-chan error, reaped <-chan struct{}, stop <-chan os.Signal, stdout, stderr *execLog) (execEnd, error) {
	// No wall-clock limit (a command with check-ins may have none): a nil channel.
	var limitC <-chan time.Time
	if run.TimeoutSeconds > 0 {
		limit := time.NewTimer(time.Duration(run.TimeoutSeconds) * time.Second)
		defer limit.Stop()
		limitC = limit.C
	}
	var idleC <-chan time.Time
	idle := time.Duration(run.IdleTimeoutSeconds) * time.Second
	if idle > 0 {
		t := time.NewTicker(min(execIdleTick, max(idle/4, 50*time.Millisecond)))
		defer t.Stop()
		idleC = t.C
	}
	cancel := time.NewTicker(execCancelPoll)
	defer cancel.Stop()

	var end execEnd
	for end == execEndNone {
		select {
		case waitErr := <-waitDone:
			return execEndNone, waitErr
		case <-limitC:
			end = execEndTimeout
		case <-stop:
			end = execEndHostStopped
		case <-cancel.C:
			if execMarked(dir, execCancelFile) {
				end = execEndCanceled
			}
		case <-idleC:
			last := max(stdout.lastWrite.Load(), stderr.lastWrite.Load(), started.UnixNano())
			if time.Since(time.Unix(0, last)) >= idle {
				end = execEndIdle
			}
		}
	}
	killExecTree(cmd, reaped)
	return end, nil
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
	case execEndHostStopped:
		return protocol.ExecStatusCanceled, nil, "killed: its host process was stopped on this machine"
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

// execLog writes one output stream of a command to its file and keeps the file bounded:
// one that passes execLogMax is replaced by its last execLogKeep bytes. Output is never
// refused: what cannot be written (a full disk) is dropped, and the command goes on.
type execLog struct {
	mu   sync.Mutex
	path string
	f    *os.File // nil when the file could not be opened again
	size int64
	// cutAt is the size at which the file is cut next.
	cutAt     int64
	lastWrite atomic.Int64 // unix nanoseconds; 0 = never
}

func openExecLog(path string) (*execLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &execLog{path: path, f: f, cutAt: execLogMax}, nil
}

func (w *execLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) > 0 {
		w.lastWrite.Store(time.Now().UnixNano())
	}
	if w.f != nil {
		n, _ := w.f.Write(p)
		w.size += int64(n)
		if w.size > w.cutAt {
			w.cut()
		}
	}
	return len(p), nil
}

// cut replaces the file by its last execLogKeep bytes: a new file renamed over it, so a
// reader sees the long file or the short one. When that fails (on Windows a reader that
// keeps the file open for long) the file grows on, and is cut at the next try.
func (w *execLog) cut() {
	w.cutAt = w.size + execLogKeep
	keep := make([]byte, execLogKeep)
	if _, err := w.f.ReadAt(keep, w.size-execLogKeep); err != nil {
		return
	}
	tmp := w.path + ".cut"
	if err := os.WriteFile(tmp, keep, 0o600); err != nil {
		_ = os.Remove(tmp) // a partial copy is of no use
		return
	}
	// Windows renames over no file that is open, this handle included.
	_ = w.f.Close()
	err := atomicfile.Replace(tmp, w.path)
	if err != nil {
		_ = os.Remove(tmp) // the long file stays
	}
	w.f, _ = os.OpenFile(w.path, os.O_RDWR, 0o600)
	if w.f == nil {
		return
	}
	if end, serr := w.f.Seek(0, io.SeekEnd); serr == nil {
		w.size = end
	}
	if err == nil {
		w.cutAt = execLogMax
	}
}

func (w *execLog) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}
