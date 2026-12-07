package incident

import (
	"context"
	"strings"
)

// IncidentView is an incident as the REST API, the web app and inspect show it: with its
// project's name and, in detail, the machines that reported it, its timeline and the
// merges that claim to fix it.
type IncidentView struct {
	Incident
	Project  string          `json:"project"`
	Machines []MachineView   `json:"machines,omitempty"`
	Timeline []TimelineEntry `json:"timeline,omitempty"`
	Fixes    []Fix           `json:"fixes,omitempty"`
}

// MachineView is a machine's last report with its name.
type MachineView struct {
	MachineState
	Machine string `json:"machine"`
}

// timelineView bounds the timeline a detail view carries.
const timelineView = 50

// View decorates an incident; with detail, it carries its machines, timeline and fixes.
func (s *Service) View(ctx context.Context, inc Incident, detail bool) IncidentView {
	v := IncidentView{Incident: inc}
	if p, err := s.deploys.FindProject(ctx, inc.ProjectID); err == nil {
		v.Project = p.Name
	}
	if !detail {
		return v
	}
	if ms, err := s.store.Machines(ctx, inc.ID); err == nil {
		for _, m := range ms {
			v.Machines = append(v.Machines, MachineView{MachineState: m, Machine: s.MachineName(ctx, m.MachineID)})
		}
	}
	if tl, err := s.store.Timeline(ctx, inc.ID, timelineView); err == nil {
		v.Timeline = tl
	}
	if fx, err := s.store.Fixes(ctx, inc.ID); err == nil {
		v.Fixes = fx
	}
	return v
}

// MachineName names a machine ("" machines are named by their id), or the alert source
// that reported an alert.
func (s *Service) MachineName(ctx context.Context, id string) string {
	if src, ok := strings.CutPrefix(id, AlertReporter); ok {
		return "alert source " + src
	}
	if s.fleet != nil {
		if m, ok := s.fleet.Machine(ctx, id); ok && m.Name != "" {
			return m.Name
		}
	}
	return id
}
