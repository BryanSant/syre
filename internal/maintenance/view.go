package maintenance

import "context"

// ScheduleView is a schedule as the REST API and the web app show it: with its project's
// and machine's names, what it checks in words, its interval as written, and (in detail)
// its recent results.
type ScheduleView struct {
	Schedule
	Project string `json:"project"`
	// Machine is the machine's name ("" for the hub).
	Machine  string   `json:"machine,omitempty"`
	What     string   `json:"what"`
	Interval string   `json:"interval"`
	Recent   []Result `json:"recent,omitempty"`
}

// recentView bounds the results a detail view carries.
const recentView = 20

// View decorates a schedule; with detail, it carries its recent results.
func (s *Service) View(ctx context.Context, sch Schedule, detail bool) ScheduleView {
	v := ScheduleView{Schedule: sch, What: s.What(ctx, sch), Interval: FormatInterval(sch.Interval())}
	if p, err := s.projects.Project(ctx, sch.ProjectID); err == nil {
		v.Project = p.Name
	}
	if sch.MachineID != "" {
		v.Machine = s.machineName(ctx, sch.MachineID)
	}
	if detail {
		if rs, err := s.store.Results(ctx, sch.ID, recentView); err == nil {
			v.Recent = rs
		}
	}
	return v
}

// Retention bounds the results kept: each schedule keeps its newest Results finished
// results (and any outstanding one). Schedules themselves are a person's and stay until
// deleted (or their project is).
type Retention struct {
	Results int
}

// DefaultRetention is the policy the hub runs: at an hourly check, about four days.
var DefaultRetention = Retention{Results: 100}

// Compact deletes at most limit results beyond what r keeps; done reports that nothing is
// left to delete.
func (s *Service) Compact(ctx context.Context, r Retention, limit int) (deleted int, done bool, err error) {
	if limit <= 0 {
		limit = 500
	}
	n, done, err := s.store.CompactResults(ctx, r.Results, limit)
	if err == nil && n > 0 {
		s.logger.Info("maintenance retention", "results", n)
	}
	return n, done, err
}
