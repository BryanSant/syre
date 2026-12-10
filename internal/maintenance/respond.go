package maintenance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// The response to a trip (OnTripped, the domain's own subscriber to CheckTripped): file
// the schedule's issue, or note it on the one still open. It runs at least once per trip;
// every step is idempotent (the issue is keyed by a marker line naming the trip, and
// Responded records the trip as done), so a response repeated after a restart files
// nothing twice. A note may be written twice in that case, which is harmless.

// recentResults bounds the results an issue's body lists.
const recentResults = 10

// OnTripped responds to a schedule that tripped or went from warn to fail.
func (s *Service) OnTripped(ctx context.Context, _ events.Meta, ev CheckTripped) error {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	sch, err := s.store.GetSchedule(ctx, ev.ScheduleID)
	if errors.Is(err, ErrNotFound) {
		return nil // deleted since
	}
	if err != nil {
		return err
	}
	if sch.TrippedAt == nil || sch.Trips != ev.Trip {
		return nil // it recovered, or tripped again since (that trip responds)
	}
	if !ev.Escalated && sch.Responded >= ev.Trip {
		return nil // responded already
	}
	outcome, err := s.respond(ctx, &sch, ev)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	out := CheckResponded{ScheduleID: sch.ID, ScheduleSID: sch.SID, ProjectID: sch.ProjectID, Kind: sch.Kind, What: ev.What,
		Verdict: ev.Verdict, Summary: ev.Summary, Escalated: ev.Escalated, IssueRef: sch.IssueRef, Issue: outcome, At: now}
	if sch, err = s.recordResponse(ctx, sch, ev.Trip, now, out); err != nil {
		return err
	}
	s.kick()
	s.logger.Info("maintenance trip responded", "schedule", sch.SID, "verdict", ev.Verdict, "escalated", ev.Escalated, "issue", sch.IssueRef, "outcome", outcome)
	s.broadcast(ctx, sch)
	return nil
}

// recordResponse writes what responding to trip decided (resp: its issue, or its
// decision to wait for a person) to the schedule's current row, with evs; the rest of
// the row is the row's, not resp's (a tick may have moved its next run since resp was
// read). Callers hold s.mu.
func (s *Service) recordResponse(ctx context.Context, resp Schedule, trip int, now time.Time, evs ...Event) (Schedule, error) {
	sch, _, err := MutateSchedule(ctx, s.store, resp.ID, func(sch *Schedule) (bool, error) {
		sch.IssueID, sch.IssueRef, sch.Decision = resp.IssueID, resp.IssueRef, resp.Decision
		sch.Responded, sch.UpdatedAt = trip, now
		return true, nil
	}, s.updateSchedule(ctx, evs...))
	return sch, err
}

// respond files the trip's issue or notes it on the open one. Callers hold s.mu.
func (s *Service) respond(ctx context.Context, sch *Schedule, ev CheckTripped) (IssueOutcome, error) {
	if sch.IssueID != "" {
		iss, err := s.issues.Issue(ctx, sch.IssueID)
		switch {
		case errors.Is(err, ErrNotFound):
			sch.IssueID, sch.IssueRef = "", "" // deleted: file another
		case err != nil:
			return "", err
		case iss.Status == IssueActive:
			note := fmt.Sprintf("Maintenance check %s tripped again (%s): %s", sch.SID, ev.Verdict, ev.Summary)
			if ev.Escalated {
				note = fmt.Sprintf("Maintenance check %s now fails: %s", sch.SID, ev.Summary)
			}
			if err := s.issues.Comment(ctx, iss.ID, note); err != nil {
				return "", err
			}
			return IssueNoted, nil
		default:
			// A person finished the last one: this trip is news, and gets an issue of its own.
			sch.IssueID, sch.IssueRef = "", ""
		}
	}
	return s.fileIssue(ctx, sch, ev.Trip, false)
}

// fileIssue files the schedule's issue for trip, unless the project is at its cap of open
// maintenance issues (force: a person asked, whatever the cap). Callers hold s.mu.
func (s *Service) fileIssue(ctx context.Context, sch *Schedule, trip int, force bool) (IssueOutcome, error) {
	if !force {
		open, err := s.issues.OpenIssues(ctx, sch.ProjectID)
		if err != nil {
			return "", err
		}
		if open >= s.cfg.MaxOpenIssues {
			sch.Decision = DecisionCapped
			return IssueCapped, nil
		}
	}
	what := s.What(ctx, *sch)
	iss, err := s.issues.File(ctx, Chore{ProjectID: sch.ProjectID, Title: issueTitle(*sch, what), Body: s.issueBody(ctx, *sch, what, trip),
		Urgent: sch.Level == VerdictFail, Marker: issueMarker(*sch, trip)})
	if err != nil {
		return "", err
	}
	sch.IssueID, sch.IssueRef, sch.Decision = iss.ID, iss.Ref, DecisionNone
	return IssueFiled, nil
}

// issueMarker is the line only this trip's issue holds.
func issueMarker(sch Schedule, trip int) string {
	return fmt.Sprintf("Syre filed this issue for maintenance check %s (trip %d).", sch.SID, trip)
}

func issueTitle(sch Schedule, what string) string {
	level := "warns"
	if sch.Level == VerdictFail {
		level = "fails"
	}
	return textutil.EllipsizeBytes(fmt.Sprintf("Maintenance: %s %s", what, level), 120)
}

// advice says what usually answers a kind's trip.
func advice(sch Schedule) string {
	switch sch.Kind {
	case protocol.MaintenanceDisk:
		return "Free space on the filesystem (old releases, logs, container images) or grow it. A runbook step that rotates or prunes keeps it from coming back."
	case protocol.MaintenanceTLS:
		return "Renew the certificate, or find why its automatic renewal stopped (the reverse proxy's ACME log, DNS, port 80 reachability)."
	case protocol.MaintenanceBackup:
		if sch.Backup != nil && sch.Backup.Repo != "" {
			return "Check the mirror's machine is linked and has room; its sync error, if any, is above."
		}
		return "Run `syre backup --out <dir>` on the hub, and schedule it (cron, a systemd timer) so it keeps running."
	case protocol.MaintenanceUpdates:
		return "Apply the updates on the machine, or add a runbook step that enables unattended security upgrades."
	case protocol.MaintenanceDrift:
		return "Something changed the host after the runbook was applied. Apply the runbook again (it puts back what its checks expect), or change the runbook if the host should now be different."
	}
	return ""
}

// issueBody is a tripped schedule's issue body: what it checks, the measurement against
// the thresholds, and its recent results.
func (s *Service) issueBody(ctx context.Context, sch Schedule, what string, trip int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s The scheduled %s check of %s crossed its %s threshold.\n\n", issueMarker(sch, trip), sch.Kind, what, sch.Level)
	fmt.Fprintf(&b, "- Measured: %s\n", sch.Summary)
	if sch.TrippedAt != nil {
		fmt.Fprintf(&b, "- Since: %s\n", sch.TrippedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	fmt.Fprintf(&b, "- Runs every %s (schedule %s)\n", FormatInterval(sch.Interval()), sch.SID)
	if a := advice(sch); a != "" {
		b.WriteString("\n" + a + "\n")
	}
	if rs, err := s.store.Results(ctx, sch.ID, recentResults); err == nil && len(rs) > 0 {
		b.WriteString("\n## Recent results\n\n")
		for _, r := range rs {
			if r.State != RunDone {
				continue
			}
			at := r.CreatedAt
			if r.ObservedAt != nil {
				at = *r.ObservedAt
			}
			fmt.Fprintf(&b, "- %s %s: %s\n", at.UTC().Format("2006-01-02 15:04"), r.Verdict, textutil.FirstLine(r.Summary))
		}
	}
	b.WriteString("\nSyre notes on this issue when the check recovers; it does not close it.\n")
	return b.String()
}

// OnRecovered notes on a recovered schedule's issue that its check is ok again; the
// issue stays open (a person closes it). A repeated delivery notes it twice, which is
// harmless.
func (s *Service) OnRecovered(ctx context.Context, _ events.Meta, ev CheckRecovered) error {
	if ev.IssueID == "" {
		return nil
	}
	body := fmt.Sprintf("Maintenance check %s (%s) recovered at %s: %s. It had tripped at %s. Syre does not close this issue: close it once the cause is dealt with.",
		ev.ScheduleSID, ev.What, ev.At.UTC().Format("2006-01-02 15:04 UTC"), ev.Summary, ev.TrippedAt.UTC().Format("2006-01-02 15:04 UTC"))
	err := s.issues.Comment(context.WithoutCancel(ctx), ev.IssueID, body)
	if errors.Is(err, ErrNotFound) {
		return nil // the issue was deleted
	}
	return err
}

// FileIssue files a tripped schedule's issue now, whatever the project's cap (a person's
// decision on a trip that waits for one), or returns the schedule with the issue it has.
func (s *Service) FileIssue(ctx context.Context, ref string) (ScheduleView, error) {
	sch, err := s.Get(ctx, ref)
	if err != nil {
		return ScheduleView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sch, err = s.store.GetSchedule(ctx, sch.ID); err != nil {
		return ScheduleView{}, err
	}
	if sch.TrippedAt == nil {
		return ScheduleView{}, fmt.Errorf("%w: %s is not tripped", ErrConflict, sch.SID)
	}
	if sch.IssueID == "" {
		if _, err := s.fileIssue(ctx, &sch, sch.Trips, true); err != nil {
			return ScheduleView{}, err
		}
		if sch, err = s.recordResponse(ctx, sch, sch.Trips, s.now().UTC()); err != nil {
			return ScheduleView{}, err
		}
	}
	return s.broadcast(ctx, sch), nil
}

// OnProjectDeleted forgets a deleted project's schedules.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.DeleteProject(ctx, ev.ProjectID)
}
