package protocol

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/tokenbudget"
)

// PulseMaxTokens is the hard token budget for BoardPulse.Text() (docs/design/autopilot.md).
const PulseMaxTokens = tokenbudget.Pulse

// PulseTriggerKind identifies an actionable board pulse trigger.
type PulseTriggerKind string

const (
	PulseTriggerReview             PulseTriggerKind = "review"
	PulseTriggerFailed             PulseTriggerKind = "failed"
	PulseTriggerAwaitingDecision   PulseTriggerKind = "awaiting_decision"
	PulseTriggerFollowups          PulseTriggerKind = "followups"
	PulseTriggerNeedsDecomposition PulseTriggerKind = "needs_decomposition"
	PulseTriggerDirectiveExpiring  PulseTriggerKind = "directive_expiring"
	PulseTriggerBoardIdle          PulseTriggerKind = "board_idle"
	PulseTriggerTaskCompleted      PulseTriggerKind = "task_completed"
	PulseTriggerTaskFailed         PulseTriggerKind = "task_failed"
	PulseTriggerTaskWaitingInput   PulseTriggerKind = "task_waiting_input"
	// PulseTriggerStalledSession: an automatic session made no progress through Syre's
	// notes, a declared wait passed its deadline without progress, or it reached the cap
	// on declared waiting (docs/design/stall-handling.md). Summary is its fact sheet.
	PulseTriggerStalledSession PulseTriggerKind = "stalled_session"
	// PulseTriggerPipelineFailed: a pipeline run on a repo's default branch failed
	// (docs/design/factory.md). Summary names the repo, the failing step and the run.
	PulseTriggerPipelineFailed PulseTriggerKind = "pipeline_failed"
	// PulseTriggerDeployAwaitingApproval: a deploy waits for a person's approval in
	// Decisions (the Orchestrator cannot approve it; it can tell the user).
	PulseTriggerDeployAwaitingApproval PulseTriggerKind = "deploy_awaiting_approval"
	// PulseTriggerDeployRolledBack: a deploy failed (its health gate, or applying it) and
	// its targets run the previous release again.
	PulseTriggerDeployRolledBack PulseTriggerKind = "deploy_rolled_back"
	// PulseTriggerIncidentOpened: a deployed service's check failed and an incident opened
	// (or reopened); Summary says what was rolled back and what happened to its issue.
	PulseTriggerIncidentOpened PulseTriggerKind = "incident_opened"
	// PulseTriggerIncidentResolved: an incident's check stayed ok long enough; its issue
	// stays open.
	PulseTriggerIncidentResolved PulseTriggerKind = "incident_resolved"
	// PulseTriggerMaintenanceTripped: a scheduled maintenance check crossed its warn or
	// fail threshold (docs/design/maintenance.md); Summary says what it measured and what
	// happened to its issue.
	PulseTriggerMaintenanceTripped PulseTriggerKind = "maintenance_tripped"
	// PulseTriggerExecCheckin: a fleet_exec command run with check_interval_seconds is
	// still running at its interval; Summary says for how long and when it last wrote.
	PulseTriggerExecCheckin PulseTriggerKind = "exec_checkin"
	// PulseTriggerExecFinished: a fleet_exec command that outlived its call ended (it
	// exited, or was killed at a limit or on cancel); Summary says which, where and how.
	PulseTriggerExecFinished PulseTriggerKind = "exec_finished"
	// PulseTriggerBatchCompleted: every item of a manage_work dispatch batch
	// (batch_notify=on_all_done_or_failure) has settled; Summary counts and names them.
	PulseTriggerBatchCompleted PulseTriggerKind = "batch_completed"
)

// PulseTrigger describes one actionable change summarized on the Trigger line.
type PulseTrigger struct {
	Kind          PulseTriggerKind `json:"kind"`
	IssueSID      string           `json:"issue_sid,omitempty"`
	IssueSIDs     []string         `json:"issue_sids,omitempty"`
	UnblockedSIDs []string         `json:"unblocked_sids,omitempty"`
	Followups     int              `json:"followups,omitzero"`
	Category      ErrorKind        `json:"category,omitempty"`
	Project       string           `json:"project,omitempty"`
	Summary       string           `json:"summary,omitempty"`
}

// PulseAutopilot is the autopilot on a pulse's header (BoardPulse.AutopilotState).
type PulseAutopilot string

const (
	PulseAutopilotOn     PulseAutopilot = "on"     // a project's autopilot plays
	PulseAutopilotOff    PulseAutopilot = "off"    // none plays
	PulseAutopilotPaused PulseAutopilot = "paused" // the fleet is paused
)

// BoardPulse is the compact hub -> Orchestrator status push (<= 120 tokens).
//
// Format (docs/design/autopilot.md):
//
//	[SYRE PULSE | autopilot on | 14:32]
//	Fleet: 4/5 up (mini-mac throttled max=1 until 18:00; win-desk paused until 18:00)
//	Board: 12 ready (5 dispatchable) · 4 running · 1 awaiting decision (SYR-7QK9P) · 3 review
//	Trigger: SYR-7QK3M → review (unblocked SYR-7QK4B, SYR-7QK4C); 1 followup
type BoardPulse struct {
	AutopilotState       PulseAutopilot `json:"autopilot_state"`
	Time                 string         `json:"time"` // "HH:MM"
	FleetUp              int            `json:"fleet_up"`
	FleetTotal           int            `json:"fleet_total"`
	FleetNotable         []string       `json:"fleet_notable,omitempty"`
	Ready                int            `json:"ready"`
	Dispatchable         int            `json:"dispatchable"`
	Running              int            `json:"running"`
	AwaitingDecision     int            `json:"awaiting_decision"`
	AwaitingDecisionSIDs []string       `json:"awaiting_decision_sids,omitempty"` // up to 3 SIDs rendered
	Review               int            `json:"review"`
	Triggers             []PulseTrigger `json:"triggers,omitempty"`
}

// Text renders the board pulse in 3-4 compact lines, enforcing PulseMaxTokens (120).
func (p BoardPulse) Text() string {
	c := p.clone()
	if len(c.AwaitingDecisionSIDs) > 3 {
		c.AwaitingDecisionSIDs = c.AwaitingDecisionSIDs[:3]
	}

	omittedTriggers := 0
	omittedNotable := 0

	out := c.renderText(omittedNotable, omittedTriggers)
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 1. Trim unblocked SID lists on triggers first.
	for i := len(c.Triggers) - 1; i >= 0 && EstimateTokens(out) > PulseMaxTokens; i-- {
		for len(c.Triggers[i].UnblockedSIDs) > 0 && EstimateTokens(out) > PulseMaxTokens {
			c.Triggers[i].UnblockedSIDs = c.Triggers[i].UnblockedSIDs[:len(c.Triggers[i].UnblockedSIDs)-1]
			out = c.renderText(omittedNotable, omittedTriggers)
		}
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 2. Trim extra triggers from the end (keeping at least 1).
	for len(c.Triggers) > 1 && EstimateTokens(out) > PulseMaxTokens {
		c.Triggers = c.Triggers[:len(c.Triggers)-1]
		omittedTriggers++
		out = c.renderText(omittedNotable, omittedTriggers)
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 3. Trim notable machine states from the end.
	for len(c.FleetNotable) > 0 && EstimateTokens(out) > PulseMaxTokens {
		c.FleetNotable = c.FleetNotable[:len(c.FleetNotable)-1]
		omittedNotable++
		out = c.renderText(omittedNotable, omittedTriggers)
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 4. Trim AwaitingDecisionSIDs down to 0.
	for len(c.AwaitingDecisionSIDs) > 0 && EstimateTokens(out) > PulseMaxTokens {
		c.AwaitingDecisionSIDs = c.AwaitingDecisionSIDs[:len(c.AwaitingDecisionSIDs)-1]
		out = c.renderText(omittedNotable, omittedTriggers)
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 4b. Trim awaiting_decision trigger summaries if still over budget.
	for i := len(c.Triggers) - 1; i >= 0 && EstimateTokens(out) > PulseMaxTokens; i-- {
		if c.Triggers[i].Kind == PulseTriggerAwaitingDecision && c.Triggers[i].Summary != "" {
			c.Triggers[i].Summary = ""
			out = c.renderText(omittedNotable, omittedTriggers)
		}
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 5. Drop omitted counters if still over budget.
	if omittedNotable > 0 {
		omittedNotable = 0
		out = c.renderText(omittedNotable, omittedTriggers)
	}
	if EstimateTokens(out) <= PulseMaxTokens {
		return out
	}

	// 6. Hard byte cap (preserving valid UTF-8) with ellipsis.
	maxBytes := PulseMaxTokens * 4
	if len(out) > maxBytes {
		const ellipsis = "…"
		limit := maxBytes - len(ellipsis)
		if limit < 0 {
			limit = 0
		}
		out = truncateUTF8Bytes(out, limit) + ellipsis
	}
	return out
}

func (p BoardPulse) clone() BoardPulse {
	c := p
	if len(p.FleetNotable) > 0 {
		c.FleetNotable = append([]string(nil), p.FleetNotable...)
	}
	if len(p.AwaitingDecisionSIDs) > 0 {
		c.AwaitingDecisionSIDs = append([]string(nil), p.AwaitingDecisionSIDs...)
	}
	if len(p.Triggers) > 0 {
		c.Triggers = make([]PulseTrigger, len(p.Triggers))
		for i, tr := range p.Triggers {
			tr.IssueSIDs = append([]string(nil), tr.IssueSIDs...)
			tr.UnblockedSIDs = append([]string(nil), tr.UnblockedSIDs...)
			c.Triggers[i] = tr
		}
	}
	return c
}

func (p BoardPulse) renderText(omittedNotable, omittedTriggers int) string {
	ap := p.AutopilotState
	if ap == "" {
		ap = PulseAutopilotOff
	}
	ts := strings.TrimSpace(p.Time)

	var b strings.Builder
	// Line 1: Header
	if ts != "" {
		fmt.Fprintf(&b, "[SYRE PULSE | autopilot %s | %s]\n", ap, ts)
	} else {
		fmt.Fprintf(&b, "[SYRE PULSE | autopilot %s]\n", ap)
	}

	// Line 2: Fleet
	fmt.Fprintf(&b, "Fleet: %d/%d up", p.FleetUp, p.FleetTotal)
	notable := make([]string, 0, len(p.FleetNotable)+1)
	for _, n := range p.FleetNotable {
		if s := strings.TrimSpace(n); s != "" {
			notable = append(notable, s)
		}
	}
	if omittedNotable > 0 {
		notable = append(notable, fmt.Sprintf("+%d more", omittedNotable))
	}
	if len(notable) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(notable, "; "))
		b.WriteByte(')')
	}
	b.WriteByte('\n')

	// Line 3: Board
	readyPart := "0 ready"
	if p.Ready > 0 || p.Dispatchable > 0 {
		readyPart = fmt.Sprintf("%d ready (%d dispatchable)", p.Ready, p.Dispatchable)
	}
	awaitingPart := fmt.Sprintf("%d awaiting decision", p.AwaitingDecision)
	if p.AwaitingDecision > 0 && len(p.AwaitingDecisionSIDs) > 0 {
		sids := p.AwaitingDecisionSIDs
		if len(sids) > 3 {
			sids = sids[:3]
		}
		awaitingPart = fmt.Sprintf("%d awaiting decision (%s)", p.AwaitingDecision, strings.Join(sids, ", "))
	}
	fmt.Fprintf(&b, "Board: %s · %d running · %s · %d review", readyPart, p.Running, awaitingPart, p.Review)

	// Line 4: Trigger(s)
	var parts []string
	for _, tr := range p.Triggers {
		if s := formatPulseTrigger(tr); s != "" {
			parts = append(parts, s)
		}
	}
	if omittedTriggers > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", omittedTriggers))
	}
	if len(parts) > 0 {
		b.WriteString("\nTrigger: ")
		b.WriteString(strings.Join(parts, "; "))
	}

	return b.String()
}

func formatPulseTrigger(tr PulseTrigger) string {
	switch tr.Kind {
	case PulseTriggerReview:
		s := tr.IssueSID + " → review"
		if len(tr.UnblockedSIDs) > 0 {
			s += " (unblocked " + strings.Join(tr.UnblockedSIDs, ", ") + ")"
		}
		if tr.Followups > 0 {
			s += fmt.Sprintf("; %d %s", tr.Followups, followupNoun(tr.Followups))
		}
		return s
	case PulseTriggerFailed:
		s := tr.IssueSID + " → failed"
		if tr.Category != "" {
			s += " (" + string(tr.Category) + ")"
		}
		if tr.Followups > 0 {
			s += fmt.Sprintf("; %d %s", tr.Followups, followupNoun(tr.Followups))
		}
		return s
	case PulseTriggerAwaitingDecision:
		s := tr.IssueSID + " → awaiting decision"
		if excerpt := FormatPulseAwaitingDecisionExcerpt(tr.Summary); excerpt != "" {
			s += ": " + excerpt
		} else if tr.Category != "" {
			s += " (" + string(tr.Category) + ")"
		}
		if tr.Followups > 0 {
			s += fmt.Sprintf("; %d %s", tr.Followups, followupNoun(tr.Followups))
		}
		return s
	case PulseTriggerFollowups:
		if tr.Followups <= 0 {
			return ""
		}
		if tr.IssueSID != "" {
			return fmt.Sprintf("%s: %d %s", tr.IssueSID, tr.Followups, followupNoun(tr.Followups))
		}
		return fmt.Sprintf("%d %s", tr.Followups, followupNoun(tr.Followups))
	case PulseTriggerNeedsDecomposition:
		sids := tr.IssueSIDs
		if len(sids) == 0 && tr.IssueSID != "" {
			sids = []string{tr.IssueSID}
		}
		if len(sids) == 0 {
			return "needs decomposition"
		}
		if len(sids) > 3 {
			return fmt.Sprintf("needs decomposition: %s (+%d)", strings.Join(sids[:3], ", "), len(sids)-3)
		}
		return "needs decomposition: " + strings.Join(sids, ", ")
	case PulseTriggerDirectiveExpiring:
		if s := strings.TrimSpace(tr.Summary); s != "" {
			return s
		}
		return "directive expiring"
	case PulseTriggerStalledSession:
		s := tr.IssueSID
		if s == "" {
			s = "session"
		}
		s += " stalled"
		if sum := strings.TrimSpace(tr.Summary); sum != "" {
			s += ": " + sum
		}
		return s
	case PulseTriggerPipelineFailed:
		return "pipeline failed: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerDeployAwaitingApproval:
		return "deploy awaiting approval: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerDeployRolledBack:
		return "deploy rolled back: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerIncidentOpened:
		return "incident: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerIncidentResolved:
		return "incident resolved: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerMaintenanceTripped:
		return "maintenance check " + strings.TrimSpace(tr.Summary)
	case PulseTriggerExecCheckin:
		return "exec check-in: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerExecFinished:
		return "exec finished: " + strings.TrimSpace(tr.Summary)
	case PulseTriggerBatchCompleted:
		return "batch " + strings.TrimSpace(tr.Summary)
	case PulseTriggerBoardIdle:
		if p := strings.TrimSpace(tr.Project); p != "" {
			return p + " board idle"
		}
		return "board idle"
	case PulseTriggerTaskCompleted, PulseTriggerTaskFailed, PulseTriggerTaskWaitingInput:
		return strings.TrimSpace(tr.Summary)
	default:
		return strings.TrimSpace(tr.Summary)
	}
}

func followupNoun(n int) string {
	if n == 1 {
		return "followup"
	}
	return "followups"
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return strings.TrimRight(s[:i], " ;,")
}
