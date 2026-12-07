package incident

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/protocol"
)

// The response to an incident that opened (OnIncidentOpened, the domain's own
// subscriber to IncidentOpened): the watch window's rollback first, then the issue. It
// runs at least once per opening; every step is idempotent (the rollback is keyed by the
// opening, the issue by its marker, Responded records the opening as done), so a
// response repeated after a restart changes nothing twice. A note on an issue may be
// written twice in that case, which is harmless.

// OnIncidentOpened responds to an opening.
func (s *Service) OnIncidentOpened(ctx context.Context, _ events.Meta, ev IncidentOpened) error {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	inc, err := s.store.Get(ctx, ev.IncidentID)
	if errors.Is(err, ErrNotFound) {
		return nil // its project was deleted since
	}
	if err != nil {
		return err
	}
	if inc.Responded >= ev.Opens || inc.Opens != ev.Opens {
		return nil // responded already, or it opened again since (that opening responds)
	}
	out := IncidentResponded{IncidentID: inc.ID, IncidentSID: inc.SID, ProjectID: inc.ProjectID, Environment: inc.Environment,
		Service: inc.Service, Kind: inc.Kind, Reopened: ev.Reopened, Opens: ev.Opens}
	var entries []TimelineEntry

	// 1. Rollback first: a deploy that succeeded in the watch window before it opened.
	if inc.State == StateOpen {
		if err := s.rollbackWatched(ctx, &inc, ev, &out, &entries); err != nil {
			return err
		}
	}
	// 2. Then the issue.
	outcome, err := s.respondIssue(ctx, &inc, ev, &entries)
	if err != nil {
		return err
	}
	out.Issue, out.IssueRef, out.Decision = outcome, inc.IssueRef, inc.Decision
	out.At = s.now().UTC()
	inc.Responded, inc.UpdatedAt = ev.Opens, out.At
	if err := s.store.Update(ctx, inc, nil, entries, out); err != nil {
		return err
	}
	s.kick()
	s.logger.Info("incident responded", "incident", inc.SID, "rolled_back", out.RolledBackSID, "no_rollback", out.NoRollback,
		"issue", inc.IssueRef, "outcome", outcome, "decision", inc.Decision)
	s.broadcast(inc)
	return nil
}

// watched is the deploy an incident that opened at at, on release releaseID, rolls
// back: the environment's latest deploy that succeeded, when it ended within window
// before at, brought that release, and was no rollback itself (rolling a rollback back
// would bounce between two bad releases). Deploys are the environment's, newest first;
// one still applying stops the look (what runs is changing anyway).
func watched(deploys []deploy.Deploy, releaseID string, at time.Time, window time.Duration) (deploy.Deploy, bool) {
	if window <= 0 {
		return deploy.Deploy{}, false
	}
	for _, d := range deploys {
		switch d.State {
		case protocol.DeployApplying, protocol.DeployHealthCheck:
			return deploy.Deploy{}, false
		case protocol.DeploySucceeded:
			if d.Trigger == deploy.TriggerRollback || d.FinishedAt == nil || (releaseID != "" && d.ReleaseID != releaseID) {
				return deploy.Deploy{}, false
			}
			since := at.Sub(*d.FinishedAt)
			// A minute's grace for the clocks of the machine and the hub.
			if since > window || since < -time.Minute {
				return deploy.Deploy{}, false
			}
			return d, true
		case protocol.DeployAwaitingApproval, protocol.DeployQueued, protocol.DeployFailed, protocol.DeployRolledBack,
			protocol.DeployCanceled:
			// Changed nothing that runs: look further back.
		}
	}
	return deploy.Deploy{}, false
}

// rollbackWatched rolls back the deploy in whose watch window the incident opened.
func (s *Service) rollbackWatched(ctx context.Context, inc *Incident, ev IncidentOpened, out *IncidentResponded, entries *[]TimelineEntry) error {
	window := s.cfg.WatchWindow
	if window <= 0 {
		return nil
	}
	ds, err := s.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: inc.EnvironmentID, Limit: 20})
	if err != nil {
		return err
	}
	d, ok := watched(ds, ev.ReleaseID, ev.At, window)
	if !ok {
		return nil
	}
	rb, err := s.deploys.RollbackDeploy(ctx, d.ID, "incident "+inc.SID, fmt.Sprintf("incident:%s:%d", inc.ID, ev.Opens))
	if err != nil {
		if !errors.Is(err, deploy.ErrInvalid) && !errors.Is(err, deploy.ErrConflict) && !errors.Is(err, deploy.ErrNotFound) {
			return err // a retry may do it
		}
		out.NoRollback = err.Error()
		*entries = append(*entries, TimelineEntry{At: s.now().UTC(), Kind: TimelineNoRollback,
			Note: clip(fmt.Sprintf("deploy %s opened its watch window, but could not be rolled back: %s", d.SID, err), 300)})
		return nil
	}
	inc.RolledBackID, inc.RolledBackSID, inc.RollbackID, inc.RollbackSID = d.ID, d.SID, rb.ID, rb.SID
	out.RolledBackSID = d.SID
	note := fmt.Sprintf("deploy %s succeeded %s before; deploy %s takes %s back to the release before it", d.SID,
		ev.At.Sub(*d.FinishedAt).Round(time.Second), rb.SID, inc.Environment)
	*entries = append(*entries, TimelineEntry{At: s.now().UTC(), Kind: TimelineRolledBack, Note: note})
	return nil
}

// respondIssue files, notes, reopens or holds the incident's issue.
func (s *Service) respondIssue(ctx context.Context, inc *Incident, ev IncidentOpened, entries *[]TimelineEntry) (IssueOutcome, error) {
	if inc.IssueID == "" {
		return s.fileIssue(ctx, inc, false, entries)
	}
	iss, err := s.issues.Issue(ctx, inc.IssueID)
	if errors.Is(err, ErrNotFound) {
		inc.IssueID, inc.IssueRef = "", "" // deleted: file another
		return s.fileIssue(ctx, inc, false, entries)
	}
	if err != nil {
		return "", err
	}
	now := s.now().UTC()
	// The loop guard: the release it reopened on claims to fix it.
	fixes, err := s.store.Fixes(ctx, inc.ID)
	if err != nil {
		return "", err
	}
	if fix, ok := s.claimedFix(ctx, ev.ReleaseID, fixes); ok {
		summary := fmt.Sprintf("Incident %s (%s %s in %s) reopened on release %s, which carries its fix (%s): Autopilot leaves issue %s until you release this hold",
			inc.SID, inc.Service, inc.Kind, inc.Environment, ev.ReleaseSID, fixLabel(fix), iss.Ref)
		if err := s.issues.Hold(ctx, iss.ID, summary); err != nil {
			return "", err
		}
		if err := s.issues.Comment(ctx, iss.ID, fmt.Sprintf("Incident %s reopened on release %s, which carries the fix delivered for this issue (%s). "+
			"Syre holds this issue instead of sending it back to Autopilot: decide in Decisions whether another automatic fix should run (release the hold) or not.\n\n%s",
			inc.SID, ev.ReleaseSID, fixLabel(fix), checkLine(*inc))); err != nil {
			return "", err
		}
		inc.Decision = DecisionLoopGuard
		*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineHeld, Note: "release " + ev.ReleaseSID + " carries its fix (" + fixLabel(fix) + "): issue " + iss.Ref + " held for a person"})
		return IssueHeld, nil
	}
	reopened := fmt.Sprintf("Incident %s opened again (%d times so far) on release %s.\n\n%s", inc.SID, inc.Opens, ev.ReleaseSID, checkLine(*inc))
	switch iss.Status {
	case IssueActive:
		if err := s.issues.Comment(ctx, iss.ID, reopened); err != nil {
			return "", err
		}
		*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineCommented, Note: "issue " + iss.Ref + " is still open: noted"})
		return IssueCommented, nil
	case IssueDone:
		if len(fixes) > 0 {
			// Its fix landed but is not in what this environment runs yet: another
			// automatic fix would fix it twice.
			if err := s.issues.Comment(ctx, iss.ID, reopened+"\n\nIts fix ("+fixLabel(fixes[len(fixes)-1])+") is not in the release this environment runs yet."); err != nil {
				return "", err
			}
			*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineCommented, Note: "its fix is not deployed here yet: noted on " + iss.Ref})
			return IssueCommented, nil
		}
		if err := s.issues.Reopen(ctx, iss.ID, reopened); err != nil {
			return "", err
		}
		*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineIssueReopened, Note: "issue " + iss.Ref + " was done without a fix: back in the queue"})
		return IssueReopened, nil
	case IssueCanceled:
		if err := s.issues.Comment(ctx, iss.ID, reopened+"\n\nThe issue stays canceled: reopen it to have it fixed."); err != nil {
			return "", err
		}
		*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineCommented, Note: "issue " + iss.Ref + " was canceled: noted, left canceled"})
		return IssueLeft, nil
	}
	return "", fmt.Errorf("issue %s has an unknown status %q", iss.Ref, iss.Status)
}

// claimedFix is the fix the release claims (ok false: none, or no release known). A
// release claims a fix when it pins the fix's commit in the fix's repo, or was built
// after the fix landed: releases are built from each repo's latest default-branch run,
// so one built after the merge carries it. The second rule may take a release built
// from an older run for one that carries the fix; that errs toward a person deciding,
// never toward another automatic fix.
func (s *Service) claimedFix(ctx context.Context, releaseID string, fixes []Fix) (Fix, bool) {
	if releaseID == "" || len(fixes) == 0 {
		return Fix{}, false
	}
	rel, err := s.deploys.Release(ctx, releaseID)
	if err != nil {
		return Fix{}, false
	}
	for _, f := range slices.Backward(fixes) {
		rr, ok := rel.Repo(f.RepoID)
		if !ok {
			continue
		}
		if (f.SHA != "" && rr.SHA == f.SHA) || rel.CreatedAt.After(f.LandedAt) {
			return f, true
		}
	}
	return Fix{}, false
}

func fixLabel(f Fix) string {
	if f.SHA == "" {
		return "merged " + f.LandedAt.UTC().Format("2006-01-02 15:04")
	}
	return "commit " + shortSHA(f.SHA)
}

// fileIssue files the incident's bug issue, unless the project is at its cap of open
// incident issues (force: a person asked, whatever the cap).
func (s *Service) fileIssue(ctx context.Context, inc *Incident, force bool, entries *[]TimelineEntry) (IssueOutcome, error) {
	now := s.now().UTC()
	if !force {
		open, err := s.issues.OpenIncidentIssues(ctx, inc.ProjectID)
		if err != nil {
			return "", err
		}
		if open >= s.cfg.MaxOpenIssues {
			inc.Decision = DecisionCapped
			*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineCapped,
				Note: fmt.Sprintf("the project has %d open incident issues (at most %d): none filed; a person may file one", open, s.cfg.MaxOpenIssues)})
			return IssueCapped, nil
		}
	}
	bug := Bug{ProjectID: inc.ProjectID, RepoID: inc.RepoID, Title: issueTitle(*inc), Body: s.issueBody(ctx, *inc), Marker: issueMarker(*inc),
		Acceptance: []string{fmt.Sprintf("The %s check of %s in %s stays ok once the fix is deployed", inc.Kind, inc.Service, inc.Environment)}}
	iss, err := s.issues.File(ctx, bug)
	if err != nil {
		return "", err
	}
	inc.IssueID, inc.IssueRef = iss.ID, iss.Ref
	if inc.Decision == DecisionCapped {
		inc.Decision = DecisionNone
	}
	note := "issue " + iss.Ref
	if inc.RepoID == "" {
		note += " (no repo known: bind one for Autopilot to take it)"
	}
	if force {
		note += ", filed by a person's decision"
	}
	*entries = append(*entries, TimelineEntry{At: now, Kind: TimelineFiled, Note: note})
	return IssueFiled, nil
}

// issueMarker is the line only this incident's issue holds.
func issueMarker(inc Incident) string { return "Syre filed this issue for incident " + inc.SID + "." }

// what names an incident's check for people: "health check", "unit", "logs".
func what(inc Incident) string {
	switch inc.Kind {
	case protocol.CheckHealth:
		return "health check failing"
	case protocol.CheckUnit:
		return "not running"
	case protocol.CheckLog:
		return "logs " + clipFront(inc.Signature, 60)
	case protocol.CheckAlert:
		return "alert " + clipFront(AlertName(inc.Signature), 60)
	}
	return string(inc.Kind) + " failing"
}

func issueTitle(inc Incident) string {
	return clipFront(fmt.Sprintf("Incident: %s %s in %s", inc.Service, what(inc), inc.Environment), 120)
}

// checkLine says what fails, for an issue's note.
func checkLine(inc Incident) string {
	line := fmt.Sprintf("Check: %s of service `%s` in %s", inc.Kind, inc.Service, inc.Environment)
	if inc.Detail != "" {
		line += ": " + oneLine(inc.Detail)
	}
	return line
}

// recentDeploys bounds the deploys an issue's body lists.
const recentDeploys = 5

// issueBody is a bug issue's body: the check, the redacted log tail, the rollback and
// the environment's recent deploys with their commits.
func (s *Service) issueBody(ctx context.Context, inc Incident) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s The %s check of service `%s` in %s is failing.\n\n", issueMarker(inc), inc.Kind, inc.Service, inc.Environment)
	fmt.Fprintf(&b, "- %s\n", checkLine(inc))
	if inc.Signature != "" {
		fmt.Fprintf(&b, "- Signature: `%s`\n", inc.Signature)
	}
	if inc.ReleaseSID != "" {
		fmt.Fprintf(&b, "- Release: %s\n", inc.ReleaseSID)
	}
	fmt.Fprintf(&b, "- First seen: %s, %d time(s)\n", inc.FirstSeen.UTC().Format("2006-01-02 15:04:05 UTC"), inc.Count)
	if inc.RolledBackSID != "" {
		fmt.Fprintf(&b, "- Rolled back: deploy %s, in its watch window (deploy %s returns %s to the release before it)\n", inc.RolledBackSID, inc.RollbackSID, inc.Environment)
	}
	if inc.LogTail != "" {
		b.WriteString("\n## Log tail (redacted)\n\n```text\n" + strings.TrimRight(inc.LogTail, "\n") + "\n```\n")
	}
	ds, err := s.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: inc.EnvironmentID, Limit: recentDeploys})
	if err == nil && len(ds) > 0 {
		fmt.Fprintf(&b, "\n## Recent deploys of %s\n\n", inc.Environment)
		for _, d := range ds {
			when := d.CreatedAt
			if d.FinishedAt != nil {
				when = *d.FinishedAt
			}
			fmt.Fprintf(&b, "- %s: release ", d.SID)
			rel, err := s.deploys.Release(ctx, d.ReleaseID)
			if err != nil {
				fmt.Fprintf(&b, "%s", d.ReleaseID)
			} else {
				parts := make([]string, 0, len(rel.Repos))
				for _, r := range rel.Repos {
					parts = append(parts, r.Repo+"@"+shortSHA(r.SHA))
				}
				fmt.Fprintf(&b, "%s (%s)", rel.SID, strings.Join(parts, ", "))
			}
			fmt.Fprintf(&b, ", %s (%s), %s\n", d.State, d.Trigger, when.UTC().Format("2006-01-02 15:04 UTC"))
		}
	}
	return b.String()
}

// OnIncidentResolved notes on a resolved incident's issue that its check is ok again; the
// issue stays open (a person or a fix closes it). A repeated delivery notes it twice,
// which is harmless.
func (s *Service) OnIncidentResolved(ctx context.Context, _ events.Meta, ev IncidentResolved) error {
	if ev.IssueID == "" {
		return nil
	}
	body := fmt.Sprintf("Incident %s resolved at %s: the %s check of service `%s` in %s has been ok since %s",
		ev.IncidentSID, ev.At.UTC().Format("2006-01-02 15:04 UTC"), ev.Kind, ev.Service, ev.Environment, ev.GreenSince.UTC().Format("15:04:05 UTC"))
	if ev.ReleaseSID != "" {
		body += " (release " + ev.ReleaseSID + " was the one that failed)"
	}
	switch {
	case ev.By != "":
		body = fmt.Sprintf("Incident %s was resolved by %s at %s.", ev.IncidentSID, ev.By, ev.At.UTC().Format("2006-01-02 15:04 UTC"))
	case ev.Note != "":
		body = fmt.Sprintf("Incident %s resolved at %s: %s.", ev.IncidentSID, ev.At.UTC().Format("2006-01-02 15:04 UTC"), ev.Note)
	default:
		body += "."
	}
	body += " Syre does not close this issue: close it once the cause is dealt with."
	err := s.issues.Comment(context.WithoutCancel(ctx), ev.IssueID, body)
	if errors.Is(err, ErrNotFound) {
		return nil // the issue was deleted
	}
	return err
}

// OnMergeLanded records a merge that delivered an incident's issue: the commit that
// claims to fix it (the loop guard compares releases with it). A merge into a stacked
// branch (syre/…) fixes nothing that deploys. Recording it twice records it once.
func (s *Service) OnMergeLanded(ctx context.Context, m events.Meta, ev events.MergeLanded) error {
	if ev.IssueID == "" || ev.RepoID == "" || strings.HasPrefix(ev.Branch, "syre/") {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	incs, err := s.store.ByIssue(ctx, ev.IssueID)
	if err != nil {
		return err
	}
	at := m.At.UTC()
	if at.IsZero() {
		at = s.now().UTC()
	}
	for _, inc := range incs {
		added, err := s.store.AddFix(ctx, inc.ID, Fix{RepoID: ev.RepoID, SHA: ev.SHA, LandedAt: at})
		if err != nil {
			return err
		}
		if !added {
			continue
		}
		note := "merged into " + ev.Branch
		if ev.SHA != "" {
			note += " at " + shortSHA(ev.SHA)
		}
		inc.UpdatedAt = at
		if err := s.store.Update(ctx, inc, nil, []TimelineEntry{{At: at, Kind: TimelineFixLanded, Note: note}}); err != nil {
			return err
		}
		s.broadcast(inc)
	}
	return nil
}

// OnProjectDeleted forgets a deleted project's incidents.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	return s.store.DeleteProject(ctx, ev.ProjectID)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// oneLine is s's first line, at most 200 bytes.
func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return clipFront(s, 200)
}

// clipFront cuts s to its first n bytes (at a character start), marking the cut.
func clipFront(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}
