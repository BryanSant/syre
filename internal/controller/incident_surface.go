package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The Orchestrator's surface of the incident domain (internal/incident): inspect
// kind=incident and the incident_opened and incident_resolved pulse triggers. All of it
// calls the domain's Service or reads its events.

// incidentWhat names an incident's check in a pulse or inspect line: "api health in
// staging".
func incidentWhat(service string, kind protocol.CheckKind, env string) string {
	return fmt.Sprintf("%s %s in %s", service, kind, env)
}

// onIncidentResponded subscribes to incident.IncidentResponded: an incident that opened
// is a pulse trigger, with what was rolled back and what happened to its issue (filed,
// held for a person, or not filed for the cap). A redelivered event records the trigger
// again, which is harmless.
func (h *Hub) onIncidentResponded(ctx context.Context, _ events.Meta, ev incident.IncidentResponded) error {
	s := incidentWhat(ev.Service, ev.Kind, ev.Environment) + " (" + ev.IncidentSID + ")"
	if ev.Reopened {
		s += " reopened"
	}
	if ev.RolledBackSID != "" {
		s += "; rolled back " + ev.RolledBackSID
	} else if ev.NoRollback != "" {
		s += "; no rollback: " + oneLine(ev.NoRollback, 60)
	}
	switch ev.Issue {
	case incident.IssueFiled:
		s += "; filed " + ev.IssueRef
	case incident.IssueCapped:
		s += "; not filed: the project is at its cap of open incident issues"
	case incident.IssueCommented:
		s += "; noted on " + ev.IssueRef
	case incident.IssueReopened:
		s += "; " + ev.IssueRef + " reopened"
	case incident.IssueHeld:
		s += "; its release has the fix: " + ev.IssueRef + " held, a person decides"
	case incident.IssueLeft:
		s += "; " + ev.IssueRef + " stays canceled"
	}
	h.recordIncidentPulse(ctx, protocol.PulseTriggerIncidentOpened, ev.ProjectID, s)
	return nil
}

// resumeAutopilotForIncident subscribes to incident.IncidentResponded: an incident that
// filed its issue (or sent a done issue back to the queue) in a project whose Autopilot
// finished by itself for lack of work turns Play back on, so Autopilot takes the bug as
// the loop intends (docs/design/factory.md, "The loop, and who is asked"). A project a
// person paused stays paused, and one that never played does not start: the issue waits
// in the queue and the pulse tells the Orchestrator. That Autopilot finished is known
// until the hub restarts (autopilotRuntimeState). Resuming twice is resuming once.
func (h *Hub) resumeAutopilotForIncident(ctx context.Context, _ events.Meta, ev incident.IncidentResponded) error {
	if ev.Issue != incident.IssueFiled && ev.Issue != incident.IssueReopened {
		return nil
	}
	if !h.isProjectAutopilotFinished(ev.ProjectID) {
		return nil
	}
	sysCtx := withCause(withAuditActor(ctx, "system", "incident"),
		store.Cause{Actor: store.ActorSystem, Source: "incident", Confidence: store.ConfidenceCertain})
	if _, err := h.SetProjectAutopilot(sysCtx, ev.ProjectID, true); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil // the project was deleted
		}
		return err
	}
	h.logger.Info("autopilot resumed for an incident's issue", "project_id", ev.ProjectID, "incident", ev.IncidentSID, "issue", ev.IssueRef)
	return nil
}

// onIncidentResolved subscribes to incident.IncidentResolved: a pulse trigger.
func (h *Hub) onIncidentResolved(ctx context.Context, _ events.Meta, ev incident.IncidentResolved) error {
	s := incidentWhat(ev.Service, ev.Kind, ev.Environment) + " (" + ev.IncidentSID + ")"
	if ev.By != "" {
		s += " by " + ev.By
	} else {
		s += " ok since " + ev.GreenSince.Local().Format("15:04")
	}
	if ev.IssueRef != "" {
		s += "; " + ev.IssueRef + " stays open"
	}
	h.recordIncidentPulse(ctx, protocol.PulseTriggerIncidentResolved, ev.ProjectID, s)
	return nil
}

func (h *Hub) recordIncidentPulse(ctx context.Context, kind, projectID, summary string) {
	meta := pulseTriggerMeta{Kind: kind, ProjectID: projectID, ProjectLevel: true, Summary: summary}
	if p, err := h.store.GetProject(ctx, projectID); err == nil {
		meta.ProjectName = p.Name
	}
	h.recordPulseTrigger(ctx, meta, "", "", "")
}

// incidentListLimit bounds the incidents inspect lists.
const incidentListLimit = 10

// incidentTargetMsg says what inspect kind=incident needs.
const incidentTargetMsg = "inspect kind=incident needs a target: a project or an incident"

// inspectIncident answers inspect kind=incident: one incident with its timeline (target
// an incident's id or sid), else a project's open incidents (target the project).
func (s *FleetService) inspectIncident(ctx context.Context, req InspectRequest) (InspectResult, error) {
	incs := s.hub.mods.incidents
	if incs == nil {
		return InspectResult{}, &inspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub has no incidents"}
	}
	res := InspectResult{Target: req.Target, Kind: req.Kind}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return InspectResult{}, &inspectFailure{Status: http.StatusBadRequest, Msg: incidentTargetMsg}
	}
	if inc, err := incs.Get(ctx, target); err == nil {
		applyPage(&res, protocol.PageText(s.hub.incidentText(ctx, incs, inc), req.MaxLines, req.Offset))
		return res, nil
	}
	p, err := incs.FindProject(ctx, target)
	if err != nil {
		return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: "no incident or project " + target}
	}
	list, err := incs.List(ctx, incident.Filter{ProjectID: p.ID, States: []incident.State{incident.StateOpen}, Limit: incidentListLimit + 1})
	if err != nil {
		return InspectResult{}, err
	}
	applyPage(&res, protocol.PageText(incidentListText(list), req.MaxLines, req.Offset))
	return res, nil
}

// incidentListText is a project's open incidents one line each:
// "nc7qk3m api health in staging ×3 since 12-06 14:02, I7QK3M, rolled back dp8k2m3".
func incidentListText(list []incident.Incident) string {
	if len(list) == 0 {
		return "open incidents: none"
	}
	var b strings.Builder
	b.WriteString("open incidents:")
	for i, inc := range list {
		if i == incidentListLimit {
			b.WriteString("\n… and more (Ship view)")
			break
		}
		b.WriteString("\n" + inc.SID + " " + incidentWhat(inc.Service, inc.Kind, inc.Environment))
		if inc.Signature != "" {
			b.WriteString(" `" + oneLine(inc.Signature, 60) + "`")
		}
		fmt.Fprintf(&b, " ×%d since %s", inc.Count, inc.OpenedAt.Local().Format("01-02 15:04"))
		b.WriteString(incidentIssueText(inc))
		if inc.RolledBackSID != "" {
			b.WriteString(", rolled back " + inc.RolledBackSID)
		}
	}
	return b.String()
}

// incidentIssueText is an incident's issue for a line: ", I7QK3M" or why there is none.
func incidentIssueText(inc incident.Incident) string {
	switch inc.Decision {
	case incident.DecisionCapped:
		return ", no issue (project at its cap; a person may file one)"
	case incident.DecisionLoopGuard:
		return ", " + inc.IssueRef + " held: its release has the fix; a person decides"
	case incident.DecisionNone:
	}
	if inc.IssueRef != "" {
		return ", " + inc.IssueRef
	}
	return ""
}

// incidentText is one incident for inspect: what fails, where, since when, its issue,
// its latest timeline and the end of its log tail.
func (h *Hub) incidentText(ctx context.Context, incs *incident.Service, inc incident.Incident) string {
	v := incs.View(ctx, inc, true)
	var b strings.Builder
	fmt.Fprintf(&b, "incident: %s %s: %s", inc.SID, v.Project, incidentWhat(inc.Service, inc.Kind, inc.Environment))
	fmt.Fprintf(&b, "\nstate: %s, ×%d, opened %d time(s), first %s, last %s", inc.State, inc.Count, inc.Opens,
		inc.FirstSeen.Local().Format("01-02 15:04"), inc.LastSeen.Local().Format("01-02 15:04"))
	if inc.ReleaseSID != "" {
		b.WriteString("; release " + inc.ReleaseSID)
	}
	if inc.Flapping {
		b.WriteString("; flapping")
	}
	if inc.Signature != "" {
		b.WriteString("\nsignature: " + oneLine(inc.Signature, 160))
	}
	if inc.Detail != "" {
		b.WriteString("\ndetail: " + oneLine(inc.Detail, 160))
	}
	if issue := strings.TrimPrefix(incidentIssueText(inc), ", "); issue != "" {
		b.WriteString("\nissue: " + issue)
	}
	if len(v.Timeline) > 0 {
		tl := v.Timeline
		if len(tl) > 6 {
			tl = tl[len(tl)-6:]
		}
		b.WriteString("\ntimeline:")
		for _, e := range tl {
			fmt.Fprintf(&b, "\n%s %s", e.At.Local().Format("01-02 15:04"), e.Kind)
			if e.Note != "" {
				b.WriteString(": " + oneLine(e.Note, 110))
			}
		}
	}
	if inc.LogTail != "" {
		b.WriteString("\nlog tail:\n" + lastLines(inc.LogTail, 5, 400))
	}
	return b.String()
}
