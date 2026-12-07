package chat

import (
	"fmt"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/launch"
)

// chatGuard is the guard spec for a chat's engine: issue runs are shed before a
// person's own chat, and an Orchestrator chat (FleetTools) is never shed.
func chatGuard(opts protocol.AgentChatOpen) *launch.Spec {
	g := &launch.Spec{Owner: opts.ChatID, Kind: protocol.ShedSessionChat, Priority: guard.PriorityInteractive, Agent: opts.Agent, Container: opts.Container}
	switch {
	case opts.FleetTools:
		g.Priority = guard.PriorityControl
	case opts.IssueSID != "":
		g.Priority, g.Headless = guard.PriorityIssue, true
	}
	return g
}

func verifyOwner(chatID string) string { return "verify:" + chatID }

// ownerOOMKilled reports whether the chat's engine was last ended by the OOM killer
// (a variable so tests can stand in for the kernel).
var ownerOOMKilled = func(chatID string) bool { return guard.Default().OwnerOOMKilled(chatID) }

const mib = 1 << 20

// ShedEvidence converts the guard's evidence for the protocol.
func ShedEvidence(ev guard.Evidence) *protocol.ShedEvidence {
	return &protocol.ShedEvidence{
		Session:        ev.Kind,
		Reason:         ev.Reason,
		RSSMB:          ev.RSS / mib,
		HostAvailMB:    ev.HostAvail / mib,
		ReserveMB:      ev.Reserve / mib,
		ActiveSessions: ev.ActiveSessions,
		HostUsedMB:     ev.HostUsed / mib,
		Bystander:      ev.Bystander,
	}
}

// ShedMessage is the one-line explanation the Orchestrator and the user see.
func ShedMessage(ev guard.Evidence) string {
	what := "the agent"
	if ev.Kind == protocol.ShedSessionVerify {
		what = "the verification command"
	}
	msg := fmt.Sprintf("Shed by host memory pressure: the machine dropped below its %d MiB survival reserve", ev.Reserve/mib)
	switch ev.Reason {
	case protocol.ShedBelowReserve:
	case protocol.ShedCritical:
		msg = "Shed by host memory pressure: the kernel reported critical memory pressure"
	case protocol.ShedPoolStall:
		msg = "Shed by host memory pressure: agent work stalled at the machine's memory ceiling"
	case protocol.ShedSwapGrowth:
		msg = "Shed by host memory pressure: the machine was paging agent work out to disk"
	case protocol.ShedCommitLow:
		msg = fmt.Sprintf("Shed by host memory pressure: Windows was within its %d MiB survival reserve of the commit limit (RAM plus page file), where every allocation on the machine fails", ev.Reserve/mib)
	}
	if ev.Commit > 0 {
		msg += fmt.Sprintf(", so Syre stopped %s holding %.1f GiB of commit", what, float64(ev.Commit)/float64(1<<30))
	} else if ev.RSS > 0 {
		msg += fmt.Sprintf(", so Syre stopped %s at %.1f GiB", what, float64(ev.RSS)/float64(1<<30))
	} else {
		msg += ", so Syre stopped " + what
	}
	if ev.Bystander {
		inUse := "in use"
		if ev.Commit > 0 {
			inUse = "committed"
		}
		msg += fmt.Sprintf(". Most of the %.1f GiB %s was elsewhere on the machine, so this says nothing about what the work needs",
			float64(ev.HostUsed)/float64(1<<30), inUse)
	}
	return msg + ". Not a code error; the work can run again."
}
