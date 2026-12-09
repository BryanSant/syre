package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// superviseTask runs a registered task to its end: it stops the process when the task
// context ends, feeds the driver's telemetry, waits for the process and its output, then
// reports the task's final status with its summary, git summary and run digest.
func (r *Runner) superviseTask(ctx context.Context, rt *runningTask, drv drivers.AgentDriver) {
	if rt.done != nil {
		defer close(rt.done)
	}
	defer r.releaseTask(rt)

	stopWatch := watchTaskStop(ctx, rt)

	// Tee PTY output into ring buffer, optional live stream, and line channel for telemetry scraper.
	lineCh := make(chan string, 128)
	telemDone := make(chan struct{})
	telemCtx, telemCancel := context.WithCancel(context.Background())

	go func() {
		defer close(telemDone)
		drv.WatchTelemetry(telemCtx, drivers.WatchOptions{
			TaskID:       rt.id,
			Workdir:      rt.effectiveDir,
			OutputLines:  lineCh,
			RingSnapshot: rt.ring.Snapshot,
		}, func(ev drivers.TelemetryEvent) { r.onTaskTelemetry(rt, ev) })
	}()

	exitCode, waitErr := r.waitTaskExit(rt, lineCh)
	close(stopWatch)

	// Allow telemetry watcher a brief window to flush remaining lines.
	select {
	case <-telemDone:
	case <-time.After(300 * time.Millisecond):
	}
	telemCancel()
	<-telemDone

	o := r.taskOutcome(ctx, rt, drv, exitCode, waitErr)
	gitSummary, gitByRepo := captureTaskGit(rt)
	runDigest := r.taskRunDigest(rt, o, gitByRepo)

	if rt.shellTracker != nil {
		rt.shellTracker.Close(exitCode)
	}

	if r.callbacks.OnTaskEvent != nil {
		r.callbacks.OnTaskEvent(protocol.TaskEventPayload{
			TaskID:  rt.id,
			Kind:    "exit",
			Message: fmt.Sprintf("Process exited with code %d (%s)", exitCode, o.status),
			Meta:    map[string]any{"exit_code": exitCode, "status": o.status},
		})
	}

	// hostedTaskCount treats a non-terminal status as a taken slot. Publish the
	// terminal status before the completion message so a directive cap sees the slot free.
	rt.mu.Lock()
	rt.status = o.status
	rt.mu.Unlock()

	ec := exitCode
	r.emitStatus(protocol.TaskStatusPayload{
		TaskID:       rt.id,
		Status:       o.status,
		EffectiveDir: rt.effectiveDir,
		Checkouts:    rt.checkouts,
		ExitCode:     &ec,
		Summary:      o.summary,
		GitSummary:   gitSummary,
		Digest:       &runDigest,
	})
}

// releaseTask frees what a finished task held (its context, deadline, PTY, scrollback,
// temp files and credential slot) and removes it from r.tasks, unless a newer task
// reuses the ID.
func (r *Runner) releaseTask(rt *runningTask) {
	rt.cancelFunc()
	rt.deadline.stop()
	_ = rt.pty.Close()
	rt.scroll.Close()
	for _, f := range rt.cleanupFiles {
		_ = os.Remove(f)
	}
	if rt.credCleanup != nil {
		rt.credCleanup()
	}
	r.mu.Lock()
	// Only remove our own entry: never a newer task that reuses the ID.
	if r.tasks[rt.id] == rt {
		delete(r.tasks, rt.id)
	}
	r.mu.Unlock()
}

// watchTaskStop terminates the task's process group (hang up, terminate with grace or at
// once) when ctx ends (cancel or timeout). Closing the returned channel stops watching.
func watchTaskStop(ctx context.Context, rt *runningTask) chan struct{} {
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			rt.mu.Lock()
			grace, hangup := rt.stopGrace, rt.hangup
			rt.mu.Unlock()
			if hangup {
				_ = rt.pty.Hangup(terminalHangupGrace)
			} else if grace > 0 {
				_ = rt.pty.TerminateWithGrace(grace)
			} else {
				_ = rt.pty.Terminate()
			}
		case <-stopWatch:
		}
	}()
	return stopWatch
}

// onTaskTelemetry records one telemetry event of the task, reports a task waiting for
// input with a need digest, and forwards the event to the hub.
func (r *Runner) onTaskTelemetry(rt *runningTask, ev drivers.TelemetryEvent) {
	rt.mu.Lock()
	rt.events = append(rt.events, ev)
	if over := len(rt.events) - maxTaskEvents; over > 0 {
		rt.events = slices.Delete(rt.events, 0, over)
	}
	if ev.Kind == "waiting_input" && rt.status == protocol.TaskStatusRunning {
		rt.status = protocol.TaskStatusWaitingInput
	}
	rt.mu.Unlock()

	if ev.Kind == "waiting_input" {
		needDigest := digest.Build(digest.Input{
			IssueSID:   rt.issueSID,
			TaskStatus: protocol.TaskStatusWaitingInput,
			Machine:    r.getMachineName(),
			Agent:      rt.agent,
			Model:      rt.model,
			Duration:   time.Since(rt.startedAt),
			Question:   ev.Message,
			Output:     rt.ring.Snapshot(),
		})
		r.emitStatus(protocol.TaskStatusPayload{
			TaskID:       rt.id,
			Status:       protocol.TaskStatusWaitingInput,
			EffectiveDir: rt.effectiveDir,
			Digest:       &needDigest,
		})
	}

	if r.callbacks.OnTaskEvent != nil {
		r.callbacks.OnTaskEvent(protocol.TaskEventPayload{
			TaskID:  rt.id,
			Kind:    ev.Kind,
			Message: ev.Message,
			Meta:    ev.Meta,
		})
	}
}

// waitTaskExit pumps the task's PTY output into lineCh (closing it at the end) and waits
// for the main process to exit and its output to drain, closing the PTY when the output
// does not end on its own.
func (r *Runner) waitTaskExit(rt *runningTask, lineCh chan string) (exitCode int, waitErr error) {
	// Wait for the main process in its own goroutine. Completion is driven by process exit,
	// not PTY EOF: a background child (e.g. `nohup devserver &`) can hold the TTY open
	// forever, and ConPTY output often never reaches EOF until ClosePseudoConsole.
	waitDone := make(chan struct{})
	go func() {
		exitCode, waitErr = rt.pty.Wait()
		close(waitDone)
	}()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer close(lineCh)
		r.pumpPtyOutput(rt, lineCh)
	}()

	select {
	case <-readDone:
		<-waitDone
	case <-waitDone:
		// Drain whatever output the process left behind, then close the PTY so a
		// lingering reader (or an un-EOF'd ConPTY) cannot keep the task alive.
		select {
		case <-readDone:
		case <-time.After(ptyDrainGrace):
			_ = rt.pty.Close()
			select {
			case <-readDone:
			case <-time.After(2 * time.Second):
				r.logger.Warn("pty reader did not stop after close; abandoning it", "task_id", rt.id)
			}
		}
	}
	return exitCode, waitErr
}

// taskEnd is how a task ended, as superviseTask reports it.
type taskEnd struct {
	exitCode    int
	waitErr     error
	canceled    bool
	shutdown    bool
	timedOut    bool
	usage       guard.Usage
	status      protocol.TaskStatus
	summary     string
	failureKind protocol.ErrorKind
}

// taskOutcome settles how the task ended: its final status, the driver's summary
// (prefixed for a timeout or a daemon stop, replaced for a memory-pressure shed) and the
// failure kind.
func (r *Runner) taskOutcome(ctx context.Context, rt *runningTask, drv drivers.AgentDriver, exitCode int, waitErr error) taskEnd {
	rt.mu.Lock()
	wasCanceled, wasShutdown := rt.canceled, rt.shutdown
	eventsCopy := make([]drivers.TelemetryEvent, len(rt.events))
	copy(eventsCopy, rt.events)
	rt.mu.Unlock()

	o := taskEnd{exitCode: exitCode, waitErr: waitErr, canceled: wasCanceled, shutdown: wasShutdown}
	o.usage = rt.pty.Guard().Release(nil)
	o.timedOut = errors.Is(context.Cause(ctx), errTaskTimeout)
	o.status = protocol.TaskStatusCompleted
	if wasCanceled {
		o.status = protocol.TaskStatusCanceled
	} else if o.timedOut || o.usage.Shed != nil {
		o.status = protocol.TaskStatusFailed
	} else if waitErr != nil || exitCode != 0 {
		o.status = protocol.TaskStatusFailed
	}

	o.summary = drv.ExtractSummary(context.Background(), drivers.SummaryOptions{
		TaskID:       rt.id,
		Workdir:      rt.effectiveDir,
		ExitCode:     exitCode,
		RingSnapshot: rt.ring.Snapshot,
		Events:       eventsCopy,
	})
	if o.timedOut {
		o.summary = "task timed out; " + o.summary
	}
	if wasShutdown {
		o.summary = "syred stopped; " + o.summary
	}
	if o.usage.Shed != nil && !wasCanceled {
		o.summary = chat.ShedMessage(*o.usage.Shed)
		o.failureKind = protocol.ErrKindMemoryPressureShed
	} else if o.usage.OOMKilled && !wasCanceled && o.status == protocol.TaskStatusFailed {
		o.failureKind = protocol.ErrKindOOM
	}
	return o
}

// captureTaskGit captures the git summary of each of the task's checkouts (the first is
// the task's own), or of its directory when it has none, keyed by repo name.
func captureTaskGit(rt *runningTask) (gitSummary *protocol.GitSummary, gitByRepo map[string]*protocol.GitSummary) {
	if len(rt.checkouts) > 0 {
		gitByRepo = make(map[string]*protocol.GitSummary, len(rt.checkouts))
		for i, wt := range rt.checkouts {
			bSHA := rt.checkoutBaseSHAs[wt.RepoName]
			if bSHA == "" && i == 0 {
				bSHA = rt.baseSHA
			}
			gs, _ := gitutil.CaptureSummary(context.Background(), wt.Path, bSHA)
			if i == 0 {
				gitSummary = gs
			}
			if gs != nil {
				gitByRepo[wt.RepoName] = gs
			}
		}
		return gitSummary, gitByRepo
	}
	gitSummary, _ = gitutil.CaptureSummary(context.Background(), rt.effectiveDir, rt.baseSHA)
	if gitSummary != nil {
		repoKey := filepath.Base(rt.effectiveDir)
		if repoKey == "" || repoKey == "." || repoKey == string(filepath.Separator) {
			repoKey = "repo"
		}
		gitByRepo = map[string]*protocol.GitSummary{repoKey: gitSummary}
	}
	return gitSummary, gitByRepo
}

// taskRunDigest builds the finished task's run digest, with its peak memory and why it
// was terminated.
func (r *Runner) taskRunDigest(rt *runningTask, o taskEnd, gitByRepo map[string]*protocol.GitSummary) protocol.RunDigest {
	runDigest := digest.Build(digest.Input{
		IssueSID:   rt.issueSID,
		Attempt:    0,
		TaskStatus: o.status,
		Machine:    r.getMachineName(),
		Agent:      rt.agent,
		Model:      rt.model,
		Duration:   time.Since(rt.startedAt),
		ExitCode:   o.exitCode,
		TimedOut:   o.timedOut,
		Canceled:   o.canceled,
		WaitErr:    o.waitErr,
		Summary:    o.summary,
		Output:     rt.ring.Snapshot(),
		Git:        gitByRepo,

		FailureCategory: o.failureKind,
	})
	runDigest.PeakRSSMB = o.usage.PeakRSS >> 20
	switch {
	case o.failureKind == protocol.ErrKindMemoryPressureShed:
		runDigest.TerminationReason = protocol.TerminationMemoryPressureShed
		runDigest.HostAvailRAMAtExitMB = o.usage.Shed.HostAvail >> 20
		runDigest.PeakRSSMB = max(runDigest.PeakRSSMB, o.usage.Shed.RSS>>20)
	case o.shutdown:
		runDigest.TerminationReason = protocol.TerminationDaemonShutdown
	case o.canceled:
		runDigest.TerminationReason = protocol.TerminationUserStop
	case o.timedOut:
		runDigest.TerminationReason = protocol.TerminationTimeout
	case runDigest.Failure != nil && runDigest.Failure.Category == protocol.ErrKindOOM:
		runDigest.TerminationReason = protocol.TerminationOOM
	}
	return runDigest
}
