package chat

import (
	"context"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/guard"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
)

const maxTurnToolOutputBytes = 16 * 1024

// ProvisionedCheckouts is returned by ManagerOptions.ProvisionBindings after setting up
// per-repo checkouts under <root>/.syre/checkouts/<issue sid>/<repo>.
type ProvisionedCheckouts struct {
	Workdir   string
	Checkouts []protocol.TaskCheckout
	BaseSHAs  map[string]string
}

func captureCheckoutGit(checkouts []protocol.TaskCheckout, baseSHAs map[string]string) map[string]*protocol.GitSummary {
	if len(checkouts) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := make(map[string]*protocol.GitSummary, len(checkouts))
	for _, wt := range checkouts {
		if wt.Path == "" {
			continue
		}
		if gs, _ := gitutil.CaptureSummary(ctx, wt.Path, baseSHAs[wt.RepoName]); gs != nil {
			out[wt.RepoName] = gs
		}
	}
	return out
}

func mapChatErrorCategory(e *protocol.AgentChatError) protocol.ErrorKind {
	if e == nil {
		return ""
	}
	switch e.Kind {
	case protocol.ErrKindAuth,
		protocol.ErrKindUsageLimit,
		protocol.ErrKindRateLimit,
		protocol.ErrKindTimeout,
		protocol.ErrKindOOM,
		protocol.ErrKindDiskFull,
		protocol.ErrKindMissingTool,
		protocol.ErrKindVerify,
		protocol.ErrKindCanceled,
		protocol.ErrKindLost,
		protocol.ErrKindModel,
		protocol.ErrKindAgentError,
		protocol.ErrKindStalled,
		protocol.ErrKindMemoryPressureShed,
		protocol.ErrKindPrepare:
		return e.Kind
	case protocol.ErrKindNotFound:
		return protocol.ErrKindMissingTool
	case protocol.ErrKindExit, protocol.ErrKindProtocol, protocol.ErrKindOther, protocol.ErrKindConflict,
		protocol.ErrKindMigration, protocol.FailureHostMemoryFull, "":
	}
	// Let digest.ClassifyTaskFailure inspect ExitCode + stderr/message (e.g. OOM, disk_full, agent_error).
	return ""
}

func appendTurnToolOutput(b *strings.Builder, s string) {
	if s == "" || b.Len() >= maxTurnToolOutputBytes {
		return
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	rem := maxTurnToolOutputBytes - b.Len()
	s = textutil.TruncateBytes(s, rem)

	b.WriteString(s)
}

// buildTurnDigestLocked builds a compact RunDigest for issue-backed chat events.
// c.mu must be held.
func (m *Manager) buildTurnDigestLocked(c *chatState, ev protocol.AgentChatEvent, gitByRepo map[string]*protocol.GitSummary, gate *gateOutcome) *protocol.RunDigest {
	d := m.buildTurnDigestBaseLocked(c, ev, gitByRepo, gate)
	if d != nil && (ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError) {
		annotateTermination(d, c.id, ev)
	}
	return d
}

// annotateTermination adds the resource fields: why the run ended when it was not
// normal, the engine's peak memory, and the host's free memory at a shed.
func annotateTermination(d *protocol.RunDigest, chatID string, ev protocol.AgentChatEvent) {
	d.PeakRSSMB = guard.Default().OwnerPeak(chatID) / mib
	switch {
	case ev.Kind == protocol.EventTurnEnd && ev.StopReason == protocol.StopCancelled:
		d.TerminationReason = protocol.TerminationUserStop
	case ev.Kind == protocol.EventError && ev.Error != nil:
		switch ev.Error.Kind {
		case protocol.ErrKindMemoryPressureShed:
			d.TerminationReason = protocol.TerminationMemoryPressureShed
			if ev.Error.Shed != nil {
				d.HostAvailRAMAtExitMB = ev.Error.Shed.HostAvailMB
				d.PeakRSSMB = max(d.PeakRSSMB, ev.Error.Shed.RSSMB)
			}
		case protocol.ErrKindTimeout:
			d.TerminationReason = protocol.TerminationTimeout
		case protocol.ErrKindAuth, protocol.ErrKindUsageLimit, protocol.ErrKindRateLimit, protocol.ErrKindExit,
			protocol.ErrKindNotFound, protocol.ErrKindModel, protocol.ErrKindProtocol, protocol.ErrKindOther,
			protocol.ErrKindOOM, protocol.ErrKindDiskFull, protocol.ErrKindMissingTool, protocol.ErrKindVerify,
			protocol.ErrKindAgentError, protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict,
			protocol.ErrKindStalled, protocol.ErrKindMigration, protocol.ErrKindPrepare, protocol.FailureHostMemoryFull:
		}
		if d.Failure != nil && d.Failure.Category == protocol.ErrKindOOM {
			d.TerminationReason = protocol.TerminationOOM
		}
	}
}

func (m *Manager) buildTurnDigestBaseLocked(c *chatState, ev protocol.AgentChatEvent, gitByRepo map[string]*protocol.GitSummary, gate *gateOutcome) *protocol.RunDigest {
	issueSID := strings.TrimSpace(c.opts.IssueSID)
	if issueSID == "" {
		return nil
	}

	finalMsg := strings.TrimSpace(c.turnLastMessage)
	if finalMsg == "" {
		finalMsg = strings.TrimSpace(c.turnMessageBuf.String())
	}
	var duration time.Duration
	if !c.turnStartedAt.IsZero() {
		duration = m.opts.Now().Sub(c.turnStartedAt)
	}
	model := c.opts.Model

	switch ev.Kind {
	case protocol.EventTurnEnd:
		taskStatus := protocol.TaskStatusCompleted
		canceled := false
		var failureCat protocol.ErrorKind
		switch ev.StopReason {
		case protocol.StopCancelled:
			taskStatus = protocol.TaskStatusCanceled
			canceled = true
		case protocol.StopError:
			taskStatus = protocol.TaskStatusFailed
		case protocol.StopEndTurn, protocol.StopMaxTokens, protocol.StopMaxTurns, protocol.StopRefusal, protocol.StopInferredIdle:
		}
		outText := c.turnToolOutput.String()
		if outText == "" {
			outText = finalMsg
		}
		var verifyRes *protocol.DigestVerify
		if gate != nil {
			verifyRes = gate.result.Digest()
			if gate.result.Failure() != nil {
				taskStatus = protocol.TaskStatusFailed
				failureCat = protocol.ErrKindVerify
				outText = string(gate.result.Output())
			}
		}
		d := digest.Build(digest.Input{
			IssueSID:        issueSID,
			Attempt:         c.turnAttempt,
			TaskStatus:      taskStatus,
			Machine:         m.opts.MachineName,
			Agent:           c.opts.Agent,
			Model:           model,
			Duration:        duration,
			Canceled:        canceled,
			FailureCategory: failureCat,
			Summary:         finalMsg,
			FinalMessage:    finalMsg,
			Output:          []byte(outText),
			Git:             gitByRepo,
			Verify:          verifyRes,
		})
		// Build re-parses Output. Step-labelled lines hide "--- FAIL:" from that
		// parse, so keep the names captured from each step's raw output.
		if gate != nil {
			if tests := gate.result.Tests(); len(tests) > 0 && d.Failure != nil {
				d.Failure.Tests = tests
			}
			d.SyreChanged = gate.syreChanged
		}
		return &d

	case protocol.EventError:
		var (
			errMsg   string
			stderr   string
			exitCode int
			cat      protocol.ErrorKind
		)
		if ev.Error != nil {
			errMsg = ev.Error.Message
			stderr = ev.Error.Stderr
			if ev.Error.ExitCode != nil {
				exitCode = *ev.Error.ExitCode
			}
			cat = mapChatErrorCategory(ev.Error)
		}
		outText := stderr
		if outText == "" {
			outText = c.turnToolOutput.String()
		}
		if outText == "" {
			outText = errMsg
		}
		summary := errMsg
		if summary == "" {
			summary = finalMsg
		}
		d := digest.Build(digest.Input{
			IssueSID:        issueSID,
			Attempt:         c.turnAttempt,
			TaskStatus:      protocol.TaskStatusFailed,
			Machine:         m.opts.MachineName,
			Agent:           c.opts.Agent,
			Model:           model,
			Duration:        duration,
			ExitCode:        exitCode,
			FailureCategory: cat,
			Summary:         summary,
			FinalMessage:    finalMsg,
			Output:          []byte(outText),
			Git:             gitByRepo,
		})
		return &d

	case protocol.EventElicitation:
		if ev.Elicitation == nil {
			return nil
		}
		q := protocol.FormatElicitationText(ev.Elicitation)
		d := digest.Build(digest.Input{
			IssueSID:   issueSID,
			Attempt:    c.turnAttempt,
			TaskStatus: protocol.TaskStatusWaitingInput,
			Machine:    m.opts.MachineName,
			Agent:      c.opts.Agent,
			Model:      model,
			Duration:   duration,
			Question:   q,
			Output:     []byte(finalMsg),
		})
		return &d
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitationOK,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return nil
}
