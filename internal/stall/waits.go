package stall

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Declared waits (docs/design/stall-handling.md): how a legitimate wait is told apart from
// a hang. wait_for hands the waiting to Syre (it checks the condition at zero tokens and
// wakes the session); waiting_on keeps the session's own watcher but says until when.
// While a declared wait is within its deadline there are no notes and no interrupt.

// ciPollEvery paces the forge reads of a CI-checks condition (Deps.CIPoll in tests).
const ciPollEvery = time.Minute

// maxWaitMinutes bounds one declaration (a day).
const maxWaitMinutes = 24 * 60

const (
	waitForDescription   = "Let Syre do a wait at zero tokens: give a condition it can check (time, one of your jobs exiting, an issue reaching a status, CI checks of a PR) and a timeout, then end your turn. Syre wakes you with a message when it is met, fails or times out."
	waitingOnDescription = "Tell Syre what you are waiting on and until when while you keep your own watcher, so it does not prod or interrupt you before then. Add a condition Syre can check and it tells you as soon as it resolves. Calling again extends the wait."
)

// waitConditionInput is a condition as a session names it.
type waitConditionInput struct {
	Kind   string `json:"kind" jsonschema:"time, job, issue or ci_checks"`
	At     string `json:"at,omitempty" jsonschema:"time: the moment, RFC 3339 (e.g. 2026-12-05T15:40:00Z)"`
	Job    string `json:"job,omitempty" jsonschema:"job: one of your running jobs or processes: its pid, its job id or its command"`
	Issue  string `json:"issue,omitempty" jsonschema:"issue: the issue's id or short id"`
	Status string `json:"status,omitempty" jsonschema:"issue: the status to reach (review, done, failed, canceled, ...); empty = any finished status"`
	Repo   string `json:"repo,omitempty" jsonschema:"ci_checks: the repo's name in Syre or its git remote URL"`
	PR     int    `json:"pr,omitempty" jsonschema:"ci_checks: the pull request (merge request) number"`
}

type waitForInput struct {
	Condition      waitConditionInput `json:"condition"`
	TimeoutMinutes int                `json:"timeout_minutes" jsonschema:"required: wake me after this many minutes even if the condition is not met"`
	Reason         string             `json:"reason,omitempty" jsonschema:"what the wait is for, in a few words"`
}

type waitingOnInput struct {
	What      string              `json:"what" jsonschema:"what you are waiting on, in a few words"`
	Minutes   int                 `json:"minutes" jsonschema:"required: how long, from now, until you expect it"`
	Condition *waitConditionInput `json:"condition,omitempty" jsonschema:"optional: a condition Syre can check to verify the wait"`
}

// AddTools registers wait_for and waiting_on on chatID's MCP server.
func (s *Service) AddTools(srv *mcp.Server, chatID string) {
	mcp.AddTool(srv, &mcp.Tool{Name: "wait_for", Description: waitForDescription},
		func(ctx context.Context, _ *mcp.CallToolRequest, in waitForInput) (*mcp.CallToolResult, any, error) {
			c := in.Condition
			res, err := s.declareWait(ctx, chatID, protocol.WaitFor, in.Reason, in.TimeoutMinutes, &c)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "waiting_on", Description: waitingOnDescription},
		func(ctx context.Context, _ *mcp.CallToolRequest, in waitingOnInput) (*mcp.CallToolResult, any, error) {
			res, err := s.declareWait(ctx, chatID, protocol.WaitingOn, in.What, in.Minutes, in.Condition)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res}}}, nil, nil
		})
}

// declaration is one wait being recorded: what was asked, and what recording it did.
type declaration struct {
	kind protocol.WaitKind
	what string
	cond *protocol.WaitCondition
	now  time.Time

	wait     *protocol.DeclaredWait
	extend   bool   // the wait that holds was extended
	capNote  string // what the session is told of the per-attempt cap, if it applied
	tellCap  bool   // the Orchestrator is told of the cap now
	recorded protocol.SessionStall
}

// declareWait records a declared wait (or extends the one that holds) and returns what
// the session is told.
func (s *Service) declareWait(ctx context.Context, chatID string, kind protocol.WaitKind, what string, minutes int, cin *waitConditionInput) (string, error) {
	if minutes <= 0 || minutes > maxWaitMinutes {
		return "", fmt.Errorf("give how long to wait in minutes (1 to %d)", maxWaitMinutes)
	}
	what = textutil.Clip(strings.TrimSpace(what), 120)
	if kind == protocol.WaitingOn && what == "" {
		return "", errors.New("say what you are waiting on (what)")
	}
	if kind == protocol.WaitFor && cin == nil {
		return "", errors.New("wait_for needs a condition Syre can check")
	}
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil {
		return "", err
	}
	dc := declaration{kind: kind, what: what, now: s.Now()}
	if cin != nil && strings.TrimSpace(cin.Kind) != "" {
		c, already, err := s.resolveCondition(ctx, chatID, *cin, dc.now)
		if err != nil {
			return "", err
		}
		if already != "" {
			return fmt.Sprintf("Already resolved: %s. No wait recorded; carry on.", already), nil
		}
		dc.cond = &c
	}
	until := dc.now.Add(time.Duration(minutes) * time.Minute)
	automatic := s.automatic(ctx, cs)
	cfg := s.config(ctx)

	attempt := s.attemptKey(ctx, cs)
	s.load(ctx)
	s.mu.Lock()
	d := &s.recLocked(chatID).doc
	d.setAttempt(attempt)
	dc.record(d, until, automatic, cfg)
	s.mu.Unlock()
	s.save(ctx, chatID)
	return s.declared(ctx, cs, dc), nil
}

// record writes the declaration into d (a new wait, or the one that holds extended),
// cutting it to the per-attempt cap for automatic work. s.mu is held.
func (dc *declaration) record(d *doc, until time.Time, automatic bool, cfg config) {
	now := dc.now
	prev := d.View.Wait
	dc.extend = prev.Holds(now) && prev.Kind == dc.kind
	w := &protocol.DeclaredWait{Kind: dc.kind, What: dc.what, Condition: dc.cond, DeclaredAt: now, Until: until}
	counted := until.Sub(now)
	if dc.extend {
		w = prev
		if dc.what != "" {
			w.What = dc.what
		}
		if dc.cond != nil {
			w.Condition = dc.cond
		}
		counted = max(0, until.Sub(w.Until))
		w.Extensions = append(w.Extensions, protocol.WaitExtension{At: now, Until: until})
		w.Until = until
	} else if prev.Holds(now) {
		// The other kind replaces it: what Syre counted stops at now.
		d.WaitedFor -= max(0, prev.Until.Sub(now))
	}
	capped := false
	if automatic {
		allowed := cfg.maxWait + d.WaitGrant - d.WaitedFor
		if counted > allowed {
			d.RequestedUntil = w.Until
			w.Until = w.Until.Add(-(counted - max(0, allowed)))
			if w.Until.Before(now) {
				w.Until = now
			}
			counted = max(0, allowed)
			w.Capped, capped = true, true
			dc.capNote = fmt.Sprintf(" Automatic work may declare %s of waiting per attempt: this wait was cut to %s and the Orchestrator was told.", fmtDur(cfg.maxWait+d.WaitGrant), clockHHMM(w.Until))
		}
	}
	d.WaitedFor += counted
	d.View.Wait = w
	d.Floor = now
	d.View.QuietSince = now
	d.PausedFor = 0
	d.resetLadder()
	d.JobSeen = false
	d.LastCIPoll = time.Time{}
	dc.tellCap = capped && !d.CapTold
	if dc.tellCap {
		d.CapTold = true
	}
	dc.wait = w
	dc.recorded = d.snapshot()
}

// declared audits a recorded declaration, shows it in the transcript, tells the
// Orchestrator of a cap, and returns what the session is told.
func (s *Service) declared(ctx context.Context, cs store.ChatSession, dc declaration) string {
	w, kind := dc.wait, dc.kind
	verb := "Declared"
	if dc.extend {
		verb = "Extended"
	}
	s.audit(ctx, cs, AuditWait, fmt.Sprintf("%s %s for chat %s: %s until %s", verb, kind, cs.SID, w.Label(), clockHHMM(w.Until)), dc.recorded,
		map[string]any{"kind": kind, "until": w.Until, "extensions": len(w.Extensions), "capped": w.Capped})
	s.notice(ctx, cs.ID, fmt.Sprintf("%s %s: %s until %s.", verb, kind, w.Label(), clockHHMM(w.Until)))
	if dc.tellCap {
		s.wakeOrchestrator(ctx, cs, dc.recorded, "declared waiting reached the per-attempt cap")
	}
	if kind == protocol.WaitFor {
		return fmt.Sprintf("Syre waits for %s until %s and wakes you with a message when it is met, fails or times out. End your turn now.%s", w.Label(), clockHHMM(w.Until), dc.capNote)
	}
	tail := ""
	if dc.cond != nil {
		tail = " Syre checks it and tells you as soon as it resolves."
	}
	return fmt.Sprintf("Noted: you wait on %s until %s; no notes before then.%s%s", w.Label(), clockHHMM(w.Until), tail, dc.capNote)
}

// resolveCondition validates a condition. already is set when it is resolved now (no
// wait is needed).
func (s *Service) resolveCondition(ctx context.Context, chatID string, in waitConditionInput, now time.Time) (protocol.WaitCondition, string, error) {
	c := protocol.WaitCondition{Kind: protocol.ConditionKind(strings.ToLower(strings.TrimSpace(in.Kind)))}
	switch c.Kind {
	case protocol.ConditionTime:
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(in.At))
		if err != nil {
			return c, "", errors.New("a time condition needs at as an RFC 3339 moment")
		}
		if !at.After(now) {
			return c, "it is already " + clockHHMM(now), nil
		}
		c.At = at.UTC()
	case protocol.ConditionJob:
		c.Job = strings.TrimSpace(in.Job)
		if c.Job == "" {
			return c, "", errors.New("a job condition needs job (a pid, job id or command)")
		}
		s.mu.Lock()
		var jobs []protocol.JobProgress
		if r := s.recs[chatID]; r != nil {
			jobs = r.progress.Jobs
		}
		s.mu.Unlock()
		j, ok := matchJob(jobs, c.Job)
		if !ok {
			return c, "", fmt.Errorf("no running job of this session matches %q", c.Job)
		}
		c.JobID = j.ID
	case protocol.ConditionIssue:
		return s.issueCondition(ctx, c, in)
	case protocol.ConditionCIChecks:
		c.Repo, c.PR = strings.TrimSpace(in.Repo), in.PR
		if c.Repo == "" || c.PR <= 0 {
			return c, "", errors.New("a ci_checks condition needs repo and pr")
		}
		state, err := s.ciChecks(ctx, c)
		if err != nil {
			return c, "", fmt.Errorf("cannot read the checks of PR %d: %w", c.PR, err)
		}
		if state != forge.ChecksPending {
			return c, fmt.Sprintf("the CI checks of PR %d are %s", c.PR, state), nil
		}
	default:
		return c, "", fmt.Errorf("unknown condition kind %q: use time, job, issue or ci_checks", in.Kind)
	}
	return c, "", nil
}

// issueCondition validates an issue condition (resolveCondition): the issue and the
// status it is to reach.
func (s *Service) issueCondition(ctx context.Context, c protocol.WaitCondition, in waitConditionInput) (protocol.WaitCondition, string, error) {
	ref := strings.TrimSpace(in.Issue)
	id, err := s.store.ResolveID(ctx, ids.Issue, ref)
	if err != nil {
		return c, "", fmt.Errorf("no issue %q", ref)
	}
	tk, err := s.store.GetIssue(ctx, id)
	if err != nil {
		return c, "", err
	}
	c.Issue, c.Status = tk.SID, strings.TrimSpace(in.Status)
	if c.Status != "" && !store.ValidIssueStatus(store.IssueStatus(c.Status)) {
		return c, "", fmt.Errorf("unknown issue status %q", c.Status)
	}
	if issueReached(tk.Status, store.IssueStatus(c.Status)) {
		return c, "issue " + tk.SID + " is " + string(tk.Status), nil
	}
	return c, "", nil
}

// matchJob finds the job ref names: its id, the agent's id for it, its tool call, its
// pid, or (a part of) its command.
func matchJob(jobs []protocol.JobProgress, ref string) (protocol.JobProgress, bool) {
	pid, _ := strconv.Atoi(ref)
	for _, j := range jobs {
		if j.ID == ref || j.AgentTaskID == ref || j.ToolCallID == ref || (pid > 0 && j.PID == pid) {
			return j, true
		}
	}
	for _, j := range jobs {
		if j.Command != "" && strings.Contains(j.Command, ref) {
			return j, true
		}
	}
	return protocol.JobProgress{}, false
}

// issueReached reports whether status satisfies want ("" = any finished status).
func issueReached(status, want store.IssueStatus) bool {
	if want != "" {
		return status == want
	}
	switch status {
	case store.IssueStatusReview, store.IssueStatusDone, store.IssueStatusFailed, store.IssueStatusCanceled:
		return true
	case store.IssueStatusBacklog, store.IssueStatusReady, store.IssueStatusRunning, store.IssueStatusAwaitingDecision:
		return false
	}
	return false
}

// ciChecks reads the checks state of a pull request through the forge clients.
func (s *Service) ciChecks(ctx context.Context, c protocol.WaitCondition) (forge.ChecksState, error) {
	remote := c.Repo
	if !strings.Contains(remote, "/") && !strings.Contains(remote, ":") {
		repos, err := s.store.ListRepos(ctx, "")
		if err != nil {
			return "", err
		}
		remote = ""
		for _, r := range repos {
			if strings.EqualFold(r.Name, c.Repo) && !r.Hosted() {
				remote = r.RemoteURL
			}
		}
		if remote == "" {
			return "", fmt.Errorf("no repo named %q in Syre", c.Repo)
		}
	}
	fRepo, client, err := s.forge.ClientFor(ctx, remote)
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pr, err := client.GetPR(rctx, fRepo, c.PR)
	if err != nil {
		return "", err
	}
	if pr.Checks == "" {
		return forge.ChecksNone, nil
	}
	return pr.Checks, nil
}

// pendingWait is a chat's unresolved declared wait as a check reads it, copied out of its
// record.
type pendingWait struct {
	wait       protocol.DeclaredWait
	jobs       []protocol.JobProgress
	progressAt time.Time
	jobSeen    bool
	pollCI     bool
}

// checkWait checks a chat's declared wait: its condition (zero tokens: hub state, the
// machine's heartbeat, the forge) and its deadline.
func (s *Service) checkWait(ctx context.Context, cs store.ChatSession, now time.Time) {
	pw, ok := s.pendingWait(cs.ID, now)
	if !ok {
		return
	}
	outcome, detail := s.waitOutcome(ctx, cs, pw, now)
	if outcome == "" && !now.Before(pw.wait.Until) {
		outcome, detail = protocol.WaitTimedOut, "the deadline "+clockHHMM(pw.wait.Until)+" passed"
	}
	if outcome == "" {
		return
	}
	s.mu.Lock()
	if r := s.recs[cs.ID]; r != nil && r.doc.View.Wait != nil && r.doc.View.Wait.ResolvedAt.IsZero() {
		r.doc.View.Wait.ResolvedAt, r.doc.View.Wait.Outcome, r.doc.View.Wait.Detail = now, outcome, detail
	}
	s.mu.Unlock()
}

// pendingWait copies chatID's unresolved wait out of its record (false: none), and marks
// a CI-checks condition polled when its poll is due.
func (s *Service) pendingWait(chatID string, now time.Time) (pendingWait, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[chatID]
	if r == nil || r.doc.View.Wait == nil || !r.doc.View.Wait.ResolvedAt.IsZero() {
		return pendingWait{}, false
	}
	pw := pendingWait{wait: *r.doc.View.Wait, jobs: r.progress.Jobs, progressAt: r.progressAt, jobSeen: r.doc.JobSeen}
	every := ciPollEvery
	if s.ciPoll != nil && s.ciPoll() > 0 {
		every = s.ciPoll()
	}
	pw.pollCI = now.Sub(r.doc.LastCIPoll) >= every
	if c := pw.wait.Condition; c != nil && c.Kind == protocol.ConditionCIChecks && pw.pollCI {
		r.doc.LastCIPoll = now
	}
	return pw, true
}

// waitOutcome checks pw's condition: its outcome and detail, or "" while it holds.
func (s *Service) waitOutcome(ctx context.Context, cs store.ChatSession, pw pendingWait, now time.Time) (protocol.WaitOutcome, string) {
	c := pw.wait.Condition
	if c == nil {
		return "", ""
	}
	switch c.Kind {
	case protocol.ConditionTime:
		if !now.Before(c.At) {
			return protocol.WaitMet, "it is " + clockHHMM(c.At)
		}
	case protocol.ConditionJob:
		present := false
		for _, j := range pw.jobs {
			if j.ID == c.JobID {
				present = true
			}
		}
		if !present && (pw.jobSeen || pw.progressAt.After(pw.wait.DeclaredAt)) {
			return protocol.WaitMet, "job " + protocol.QuoteCommand(c.Job) + " exited"
		}
	case protocol.ConditionIssue:
		if id, err := s.store.ResolveID(ctx, ids.Issue, c.Issue); err == nil {
			if tk, err := s.store.GetIssue(ctx, id); err == nil && issueReached(tk.Status, store.IssueStatus(c.Status)) {
				return protocol.WaitMet, "issue " + tk.SID + " is " + string(tk.Status)
			}
		}
	case protocol.ConditionCIChecks:
		if !pw.pollCI {
			return "", ""
		}
		switch st, err := s.ciChecks(ctx, *c); {
		case err != nil:
			s.logger.Debug("ci checks read failed", "chat_id", cs.ID, "err", err)
		case st == forge.ChecksFailed:
			return protocol.WaitFailed, fmt.Sprintf("the CI checks of PR %d failed", c.PR)
		case st != forge.ChecksPending:
			return protocol.WaitMet, fmt.Sprintf("the CI checks of PR %d are %s", c.PR, st)
		}
	}
	return "", ""
}

// AllowWait is the Orchestrator's answer to a stalled session (control allow_wait):
// minutes more of declared waiting for this attempt, applied at once as a wait that holds
// off every note, interrupt and stalled ending.
func (s *Service) AllowWait(ctx context.Context, chatID string, minutes int, reason string) (string, error) {
	if minutes <= 0 || minutes > maxWaitMinutes {
		return "", fmt.Errorf("minutes must be 1 to %d", maxWaitMinutes)
	}
	cs, err := s.store.GetChatSession(ctx, chatID)
	if err != nil {
		return "", err
	}
	now := s.Now()
	grant := time.Duration(minutes) * time.Minute
	attempt := s.attemptKey(ctx, cs)
	s.load(ctx)
	s.mu.Lock()
	d := &s.recLocked(chatID).doc
	d.setAttempt(attempt)
	d.WaitGrant += grant
	w := d.View.Wait
	switch {
	case w.Holds(now) && w.Capped:
		w.Until = w.Until.Add(grant)
		if !d.RequestedUntil.IsZero() && !w.Until.Before(d.RequestedUntil) {
			w.Until, w.Capped = d.RequestedUntil, false
		}
		w.Extensions = append(w.Extensions, protocol.WaitExtension{At: now, Until: w.Until})
	case w.Holds(now):
		w.Until = w.Until.Add(grant)
		w.Extensions = append(w.Extensions, protocol.WaitExtension{At: now, Until: w.Until})
	default:
		what := "a longer wait the Orchestrator allowed"
		if r := strings.TrimSpace(reason); r != "" {
			what = textutil.Clip(r, 120)
		}
		w = &protocol.DeclaredWait{Kind: protocol.WaitingOn, What: what, DeclaredAt: now, Until: now.Add(grant)}
		d.View.Wait = w
	}
	d.WaitedFor += grant
	d.CapTold = false
	d.Floor, d.View.QuietSince, d.PausedFor = now, now, 0
	d.resetLadder()
	view := d.snapshot()
	until := w.Until
	s.mu.Unlock()
	s.save(ctx, chatID)
	ctx = cause.With(ctx, store.Cause{Actor: store.ActorOrchestrator, Source: "stall", Confidence: store.ConfidenceCertain})
	s.audit(ctx, cs, AuditWait, fmt.Sprintf("The Orchestrator allowed chat %s to wait %d more minutes (until %s)", cs.SID, minutes, clockHHMM(until)), view,
		map[string]any{"allow_minutes": minutes})
	s.notice(ctx, chatID, fmt.Sprintf("The Orchestrator allowed this session to wait until %s.", clockHHMM(until)))
	return fmt.Sprintf("Session %s may wait until %s: no notes, interrupt or stalled ending before then.", cs.SID, clockHHMM(until)), nil
}
