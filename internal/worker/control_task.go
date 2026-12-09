package worker

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// attachTaskHandlers registers the task control messages: start, cancel, suspend and
// resume, steer, and killing a session's shells.
func (d *Daemon) attachTaskHandlers() {
	d.handlers.Handle(protocol.MsgTaskStart, d.recvTaskStart)
	d.handlers.Handle(protocol.MsgTaskCancel, d.recvTaskCancel)
	d.handlers.Handle(protocol.MsgSessionShellKill, d.recvSessionShellKill)
	d.handlers.Handle(protocol.MsgTaskSuspend, d.recvTaskSuspendResume)
	d.handlers.Handle(protocol.MsgTaskResume, d.recvTaskSuspendResume)
	d.handlers.Handle(protocol.MsgTaskSteer, d.recvTaskSteer)
}

// recvTaskStart admits and reserves a task in message order, then starts it in the
// background.
func (d *Daemon) recvTaskStart(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TaskStartPayload](env)
	if err != nil {
		d.logger.Warn("decode task.start failed", "err", err)
		return
	}
	work := protocol.WorkTask
	if p.IssueSID != "" {
		work = protocol.WorkIssue
	}
	if msg := d.admissionRefusal(work, ""); msg != "" {
		d.runner.failTask(p.TaskID, "", msg)
		return
	}
	// Validation and reservation happen here, in message order; checkout creation and
	// the PTY spawn run in a goroutine so the read loop keeps serving stdin, cancel,
	// resize and WebSocket pings during a slow checkout.
	taskID := p.TaskID
	p.MCPServers = d.relayMCPServers("task-"+taskID, p.MCPServers)
	if err := d.runner.StartTaskAsync(ctx, p, func(err error) {
		d.logger.Error("start task failed", "task_id", taskID, "err", err)
	}); err != nil {
		d.logger.Error("start task rejected", "task_id", taskID, "err", err)
	}
}

// recvTaskCancel hangs up a task's terminal, or cancels the task with its grace period.
func (d *Daemon) recvTaskCancel(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TaskCancelPayload](env)
	if err != nil {
		return
	}
	if p.Hangup {
		if err := d.runner.CloseTerminal(p.TaskID); err != nil {
			d.logger.Warn("hang up failed", "task_id", p.TaskID, "err", err)
		}
		return
	}
	grace := time.Duration(protocol.NormalizeStopGraceS(p.GraceS)) * time.Second
	if err := d.runner.CancelTaskWithGrace(p.TaskID, grace); err != nil {
		d.logger.Warn("cancel failed", "task_id", p.TaskID, "err", err)
	}
}

// recvSessionShellKill kills a session's shells in the background.
func (d *Daemon) recvSessionShellKill(_ context.Context, env protocol.Envelope) {
	if p, err := protocol.DecodePayload[protocol.SessionShellKill](env); err == nil {
		go d.killShells(p)
	}
}

// recvTaskSuspendResume suspends or resumes a task (by the message's type), telling the
// hub with a task event when it could not.
func (d *Daemon) recvTaskSuspendResume(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TaskSuspendPayload](env)
	if err != nil {
		return
	}
	op, verb := d.runner.SuspendTask, "suspend"
	if env.Type == protocol.MsgTaskResume {
		op, verb = d.runner.ResumeTask, "resume"
	}
	if err := op(p.TaskID); err != nil {
		d.logger.Warn(verb+" task failed", "task_id", p.TaskID, "err", err)
		d.sendJSON(protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: p.TaskID, Kind: "error", Message: "Could not " + verb + " the task: " + err.Error()})
	}
}

// recvTaskSteer types input into a running task.
func (d *Daemon) recvTaskSteer(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.TaskSteerPayload](env)
	if err != nil {
		return
	}
	if err := d.runner.SteerTask(p.TaskID, p.InputText, p.AppendNewline); err != nil {
		d.logger.Warn("steer task failed", "task_id", p.TaskID, "err", err)
	}
}
