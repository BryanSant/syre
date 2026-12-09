package review

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/textutil"
)

// Agent reviewers: a cross-reviewer (autonomy.cross_review) gives a verdict and writes a
// Change Guide; a person can ask for a guide alone ("Generate guide"). Either is a chat the
// core runs read-only on the author's machine. Its prompt carries the acceptance items,
// every changed file with its line counts, and a capped diff, all from the hub's shadow
// repo; it reads the rest itself (issue_get view=diff|file, or its working folder). In
// round 2 and later the range starts at the last verdict's heads, so the guide explains
// what changed since. Rounds and guides are rows, so a hub restart loses neither:
// Reconcile reads each pending reviewer's chat at start.

// Bounds of what a reviewer's guide may hold.
const (
	maxSections     = 40
	maxRefs         = 20
	maxTitleRunes   = 200
	maxReasonRunes  = 2000
	maxSummaryRunes = 4000
	maxNoteRunes    = 2000
	// commentRunes caps a verdict's issue comment.
	commentRunes = 500
)

// brief is the part of a reviewer's prompt that shows the change.
type brief struct {
	ranges []Range
	since  bool
	text   string
}

// brief reads the subject's change from the hub's shadow repos: per repo the range (since
// the last verdict's head when there is one), its files with their line counts, and the
// diff, each file's capped, until the prompt's budget is spent.
func (s *Service) brief(ctx context.Context, sub Subject, last *Round) (brief, error) {
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return brief{}, err
	}
	var out brief
	var b strings.Builder
	budget := s.cfg.PromptDiffBytes
	for _, c := range cs {
		from, since := c.Base, false
		if h := headOf(last, c.RepoID); h != "" {
			from, since = h, true
		}
		out.ranges = append(out.ranges, Range{RepoID: c.RepoID, Repo: c.Repo, From: from, To: c.End})
		out.since = out.since || since
		label := "the whole change"
		if since {
			label = "what changed since the last verdict"
		}
		if from == c.End {
			fmt.Fprintf(&b, "\nRepo %s (%s): nothing changed.\n", c.Repo, label)
			continue
		}
		d, err := s.snaps.Diff(ctx, snapshot.DiffRequest{Chat: sub.ChatID, Repo: c.RepoID, Scope: snapshot.ScopeCommits, From: from, To: c.End})
		if err != nil {
			return brief{}, reviewErr(err)
		}
		fmt.Fprintf(&b, "\nRepo %s (%s, %s..%s): %d files +%d -%d\n", c.Repo, label, gitutil.ShortSHA(cmp.Or(from, "empty")), gitutil.ShortSHA(c.End),
			d.Stats.FilesChanged, d.Stats.Insertions, d.Stats.Deletions)
		files := slices.Clone(d.Files)
		slices.SortFunc(files, func(a, b gitutil.FileChange) int { return strings.Compare(a.Path, b.Path) })
		for _, f := range files {
			line := fmt.Sprintf("  %s %s +%d -%d", f.Status, f.Path, f.Insertions, f.Deletions)
			if f.OldPath != "" {
				line += " (from " + f.OldPath + ")"
			}
			if f.Binary {
				line += " (binary)"
			}
			b.WriteString(line + "\n")
		}
		if s.shadows == nil {
			continue
		}
		dir, err := s.shadows.Shadow(ctx, c.RepoID)
		if err != nil {
			return brief{}, err
		}
		var patches []string
		var left []string
		for _, f := range files {
			if f.Binary {
				continue
			}
			if budget <= 0 {
				left = append(left, f.Path)
				continue
			}
			paths := []string{f.Path}
			if f.OldPath != "" {
				paths = append(paths, f.OldPath)
			}
			p, cut, err := gitutil.SnapshotPatch(ctx, dir, from, c.End, paths, min(budget, s.cfg.FileDiffBytes))
			if err != nil {
				return brief{}, err
			}
			p = strings.TrimRight(p, "\n")
			if cut {
				p += "\n(the rest of " + f.Path + "'s diff is not shown)"
			}
			budget -= len(p)
			patches = append(patches, p)
		}
		if len(patches) > 0 {
			lines := strings.Split(strings.Join(patches, "\n"), "\n")
			fence := codeFence(lines)
			b.WriteString(fence + "diff\n" + strings.Join(lines, "\n") + "\n" + fence + "\n")
		}
		if len(left) > 0 {
			b.WriteString("Not shown (read them with your tools): " + strings.Join(left, ", ") + "\n")
		}
	}
	out.text = b.String()
	return out, nil
}

// reviewHeader is a reviewer prompt's opening: the subject, its acceptance items and the
// last verdict.
func reviewHeader(intro string, sub Subject, round int, last *Round) string {
	var b strings.Builder
	what := "issue"
	if sub.Kind == SubjectTask {
		what = "task"
	}
	fmt.Fprintf(&b, "%s %s %s: %s.\n", intro, what, sub.SID, sub.Title)
	if len(sub.Acceptance) > 0 {
		b.WriteString("Acceptance criteria:\n")
		for _, a := range sub.Acceptance {
			b.WriteString("- " + a + "\n")
		}
	}
	if last != nil {
		verdict := "approved it"
		if last.Verdict == VerdictChangesRequested {
			verdict = "requested changes"
		}
		who := "a person"
		if last.Reviewer == ReviewerAgent {
			who = "a reviewer"
		}
		fmt.Fprintf(&b, "\nThis is review round %d. In round %d %s %s", round, last.Round, who, verdict)
		if note := strings.TrimSpace(last.Note); note != "" {
			b.WriteString(":\n" + textutil.EllipsizeRunes(note, maxNoteRunes) + "\n")
		} else {
			b.WriteString(".\n")
		}
		b.WriteString("Below is what changed since that verdict; explain those changes.\n")
	}
	return b.String()
}

const readMore = "\nRead more yourself, read-only: the issue_get tool with view=\"diff\" (path=..., since=\"base\" for the whole change) " +
	"or view=\"file\" (path=...) reads the hub's copy of the change; your working folder holds it too. Don't edit files.\n"

const guideFormat = "a Change Guide for the person who reviews it next: one fenced ```json block " +
	`{"summary": "...", "sections": [{"title": "...", "rationale": "what this part does and what to check", ` +
	`"refs": [{"repo": "api", "path": "notes.md", "start": 1, "end": 3}]}]}` +
	", its sections in the order a reader should walk the change (not by file name), refs to lines of the change's end."

// crossPrompt is a cross-reviewer's prompt.
func crossPrompt(sub Subject, round int, last *Round, br brief) string {
	return reviewHeader("You are reviewing someone else's change for", sub, round, last) + noChange(br) + br.text + readMore +
		"\nCheck the change against every acceptance criterion and for correctness.\n" +
		"Reply with the first line exactly APPROVE if it is ready, or CHANGES: followed by a short list of what must change. Then " +
		guideFormat
}

// guidePrompt is an on-demand guide writer's prompt.
func guidePrompt(sub Subject, round int, last *Round, br brief) string {
	return reviewHeader("You are writing a Change Guide for someone else's change for", sub, round, last) + noChange(br) + br.text + readMore +
		"\nGive no verdict. Reply with " + guideFormat
}

func noChange(br brief) string {
	if len(br.ranges) == 0 {
		return "\nThe hub holds no snapshot of this change: read it in your working folder (git diff against its base).\n"
	}
	return ""
}

// --- parsing a reviewer's answer ----------------------------------------------------------

type fenced struct {
	info       string
	body       string
	start, end int // lines [start, end]
}

// fencedBlocks finds the fenced code blocks of text's lines.
func fencedBlocks(lines []string) []fenced {
	var out []fenced
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		n := len(l) - len(strings.TrimLeft(l, "`"))
		if n < 3 {
			continue
		}
		open := l[:n]
		for j := i + 1; j < len(lines); j++ {
			if c := strings.TrimSpace(lines[j]); strings.HasPrefix(c, open) && strings.Trim(c, "`") == "" {
				out = append(out, fenced{info: strings.TrimSpace(l[n:]), body: strings.Join(lines[i+1:j], "\n"), start: i, end: j})
				i = j
				break
			}
		}
	}
	return out
}

type guideJSON struct {
	Summary  string `json:"summary"`
	Sections []struct {
		Title     string `json:"title"`
		Rationale string `json:"rationale"`
		Refs      []Ref  `json:"refs"`
	} `json:"sections"`
}

// ParseGuide reads a reviewer's Change Guide from its answer: the last fenced json block
// that holds one, validated and bounded (refs to repos outside repos, or with bad paths,
// are dropped; a single repo is filled in where a ref names none). Without a valid block
// the guide is the answer's plain text (its verdict line and code blocks left out),
// structured false.
func ParseGuide(reply string, repos []string) (summary string, sections []Section, structured bool) {
	lines := strings.Split(strings.ReplaceAll(reply, "\r\n", "\n"), "\n")
	blocks := fencedBlocks(lines)
	for i := len(blocks) - 1; i >= 0; i-- {
		bl := blocks[i]
		if bl.info != "" && !strings.HasPrefix(strings.ToLower(bl.info), "json") {
			continue
		}
		var g guideJSON
		if json.Unmarshal([]byte(bl.body), &g) != nil || len(g.Sections) == 0 {
			continue
		}
		for _, sec := range g.Sections[:min(len(g.Sections), maxSections)] {
			title := textutil.EllipsizeRunes(strings.TrimSpace(sec.Title), maxTitleRunes)
			if title == "" {
				continue
			}
			out := Section{Title: title, Rationale: textutil.EllipsizeRunes(strings.TrimSpace(sec.Rationale), maxReasonRunes), Refs: []Ref{}}
			for _, r := range sec.Refs {
				if len(out.Refs) == maxRefs {
					break
				}
				r.Repo, r.Path = strings.TrimSpace(r.Repo), strings.TrimSpace(r.Path)
				if r.Repo == "" && len(repos) == 1 {
					r.Repo = repos[0]
				}
				if !gitutil.ValidSnapshotPath(r.Path) || (len(repos) > 0 && !slices.Contains(repos, r.Repo)) {
					continue
				}
				r.Start, r.End = max(r.Start, 0), max(r.End, 0)
				if r.End < r.Start {
					r.End = r.Start
				}
				out.Refs = append(out.Refs, r)
			}
			sections = append(sections, out)
		}
		if len(sections) == 0 {
			continue
		}
		return textutil.EllipsizeRunes(strings.TrimSpace(g.Summary), maxSummaryRunes), sections, true
	}
	return textutil.EllipsizeRunes(plainAnswer(lines, blocks), maxSummaryRunes), []Section{}, false
}

// plainAnswer is an answer without its verdict line and its json blocks.
func plainAnswer(lines []string, blocks []fenced) string {
	drop := map[int]bool{}
	for _, bl := range blocks {
		if bl.info == "" || strings.HasPrefix(strings.ToLower(bl.info), "json") {
			for i := bl.start; i <= bl.end; i++ {
				drop[i] = true
			}
		}
	}
	var keep []string
	first := true
	for i, l := range lines {
		if drop[i] {
			continue
		}
		if first && strings.TrimSpace(l) != "" {
			first = false
			if w := verdictWord(l); w != "" {
				if rest := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(strings.Trim(l, "*`_ "))[len(w):], "*_`: ")); rest != "" {
					keep = append(keep, rest)
				}
				continue
			}
		}
		keep = append(keep, l)
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

// verdictWord is the verdict a line opens with: "APPROVE", "CHANGES" or "".
func verdictWord(line string) string {
	l := strings.ToUpper(strings.TrimSpace(strings.Trim(line, "*`_ ")))
	for _, w := range []string{"APPROVE", "CHANGES"} {
		if strings.HasPrefix(l, w) {
			return w
		}
	}
	return ""
}

// ParseVerdict reads a cross-reviewer's verdict: the first line APPROVE, or CHANGES:
// with the changes after it (the guide's block left out). Anything else asks for changes
// with the whole answer as the notes.
func ParseVerdict(reply string) (approve bool, notes string) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(reply), "\r\n", "\n"), "\n")
	body := plainAnswer(lines, fencedBlocks(lines))
	switch verdictWord(lines[0]) {
	case "APPROVE":
		return true, ""
	case "CHANGES":
		return false, body
	}
	return false, body
}

// --- cross-review ---------------------------------------------------------------------------

// StartCrossReview opens a review round on an issue run whose gate passed: a reviewer chat
// that gives a verdict and writes a Change Guide. It waits (bounded) for the run's latest
// turn to reach the hub's shadow repo first. false means no reviewer could start: the
// core completes the run without review.
func (s *Service) StartCrossReview(ctx context.Context, run Run) bool {
	if s.reviewers == nil || s.runs == nil {
		return false
	}
	sub, err := s.subject(ctx, SubjectRef{Issue: run.IssueID})
	if err != nil {
		s.logger.Warn("cross-review: the issue is gone; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	sub.ChatID, sub.TaskID = cmp.Or(run.AuthorChatID, sub.ChatID), cmp.Or(run.TaskID, sub.TaskID)
	s.settle(ctx, sub.ChatID)
	rounds, err := s.store.Rounds(ctx, sub.Kind, sub.ID)
	if err != nil {
		s.logger.Warn("cross-review: read the rounds failed; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	last, round := lastVerdict(rounds), nextRound(rounds)
	br, err := s.brief(ctx, sub, last)
	if err != nil {
		s.logger.Warn("cross-review: read the change failed; the reviewer reads its working folder", "issue_id", run.IssueID, "err", err)
		br = brief{}
	}
	now := s.now().UTC()
	g := Guide{ID: ids.UUID(), SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, Round: round, Source: GuideCrossReview,
		State: GuidePending, Ranges: br.ranges, SinceVerdict: br.since, Sections: []Section{}, CreatedAt: now}
	if err := s.store.AddGuide(ctx, g); err != nil {
		s.logger.Warn("cross-review: record the guide failed; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	r, err := s.store.AddRound(ctx, Round{ID: ids.UUID(), SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, IssueID: sub.IssueID,
		TaskID: sub.TaskID, ChatID: sub.ChatID, Round: round, Reviewer: ReviewerAgent, Verdict: VerdictPending, Heads: s.heads(ctx, sub),
		GuideID: g.ID, Digest: run.Digest, Summary: run.Summary, CreatedAt: now})
	if err != nil {
		s.failGuide(ctx, g, "the round was not recorded: "+err.Error())
		s.logger.Warn("cross-review: record the round failed; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	rv, err := s.reviewers.Create(ctx, ReviewerRequest{Subject: sub, Title: "Review " + sub.SID + ": " + sub.Title})
	if err != nil {
		s.failRound(ctx, r, g, "the reviewer could not start: "+err.Error())
		s.logger.Warn("cross-review: no reviewer; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	if err := s.setReviewer(ctx, &r, &g, rv); err == nil {
		err = s.reviewers.Send(ctx, rv.ChatID, crossPrompt(sub, round, last, br))
		if err != nil {
			s.reviewers.Close(ctx, rv.ChatID)
		}
	}
	if err != nil {
		s.failRound(ctx, r, g, "the reviewer could not start: "+err.Error())
		s.logger.Warn("cross-review: reviewer dispatch failed; completing without review", "issue_id", run.IssueID, "err", err)
		return false
	}
	s.broadcast(protocol.FleetKindReviewRound, r)
	s.broadcast(protocol.FleetKindReviewGuide, g)
	return true
}

func (s *Service) setReviewer(ctx context.Context, r *Round, g *Guide, rv Reviewer) error {
	if r != nil {
		if err := s.store.SetRoundReviewer(ctx, r.ID, rv.ChatID, rv.Agent); err != nil {
			return err
		}
		r.ReviewerChatID, r.ReviewerAgent = rv.ChatID, rv.Agent
	}
	if err := s.store.SetGuideReviewer(ctx, g.ID, rv.ChatID, rv.Agent); err != nil {
		return err
	}
	g.ReviewerChatID, g.ReviewerAgent = rv.ChatID, rv.Agent
	return nil
}

// settle waits, bounded, until every turn of the chat the hub numbered is in its shadow
// repo (or will not be: failed, none).
func (s *Service) settle(ctx context.Context, chatID string) {
	if chatID == "" || s.snaps == nil {
		return
	}
	deadline := time.Now().Add(s.cfg.SettleTimeout)
	for {
		v, err := s.snaps.List(ctx, chatID)
		if err != nil || v.Settled() {
			return
		}
		if time.Now().After(deadline) {
			s.logger.Warn("the latest turn's snapshots did not reach the hub in time; reviewing what it has", "chat_id", chatID)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.SettlePoll):
		}
	}
}

func (s *Service) failGuide(ctx context.Context, g Guide, why string) {
	g.State, g.Error, g.FinishedAt = GuideFailed, why, s.now().UTC()
	if ok, err := s.store.FinishGuide(ctx, g); err != nil {
		s.logger.Warn("record a failed guide failed", "guide", g.ID, "err", err)
	} else if ok {
		s.broadcast(protocol.FleetKindReviewGuide, g)
	}
}

// failRound gives a pending cross-review round the verdict failed (no reviewer ran); false
// when it was decided already.
func (s *Service) failRound(ctx context.Context, r Round, g Guide, why string) bool {
	s.failGuide(ctx, g, why)
	r.Verdict, r.Note, r.DecidedAt = VerdictFailed, why, s.now().UTC()
	d, ok, err := s.store.DecideRound(ctx, r.ID, VerdictFailed, why, r.DecidedAt, decidedEvent(r))
	if err != nil {
		s.logger.Warn("record a failed round failed", "round", r.ID, "err", err)
		return false
	}
	if ok {
		s.kick()
		s.broadcast(protocol.FleetKindReviewRound, d)
	}
	return ok
}

// ReviewerDone takes a reviewer chat's turn end (failed: it ended in an error). A chat
// that reviews nothing is ignored.
func (s *Service) ReviewerDone(ctx context.Context, chatID string, failed bool) {
	round, guide := s.pendingFor(ctx, chatID)
	if round == nil && guide == nil {
		return
	}
	reply := ""
	if !failed {
		st, err := s.reviewers.State(ctx, chatID)
		switch {
		case errors.Is(err, ErrNotFound):
			failed = true
		case err != nil:
			s.logger.Warn("read a reviewer's answer failed", "chat_id", chatID, "err", err)
			failed = true
		default:
			reply, failed = st.Reply, st.Failed
		}
	}
	s.finishReviewer(ctx, chatID, round, guide, reply, failed)
}

// pendingFor is the pending round and guide a reviewer chat works on (nil: none).
func (s *Service) pendingFor(ctx context.Context, chatID string) (*Round, *Guide) {
	var round *Round
	var guide *Guide
	if chatID == "" {
		return nil, nil
	}
	if r, err := s.store.RoundByReviewer(ctx, chatID); err == nil {
		round = &r
	} else if !errors.Is(err, ErrNotFound) {
		s.logger.Warn("find a reviewer's round failed", "chat_id", chatID, "err", err)
	}
	if g, err := s.store.GuideByReviewer(ctx, chatID); err == nil {
		guide = &g
	} else if !errors.Is(err, ErrNotFound) {
		s.logger.Warn("find a reviewer's guide failed", "chat_id", chatID, "err", err)
	}
	return round, guide
}

// finishReviewer stores what a reviewer answered: its guide, then (a cross-review) its
// verdict, which completes the run, sends the changes to the author's chat as its next
// turn, or (past the retry limit) escalates. Only the first finish of a round acts: a
// verdict processed already (by the event, or by Reconcile) is not processed again.
func (s *Service) finishReviewer(ctx context.Context, chatID string, round *Round, guide *Guide, reply string, failed bool) {
	now := s.now().UTC()
	reply = strings.TrimSpace(reply)
	if guide != nil {
		g := *guide
		g.FinishedAt = now
		switch {
		case failed:
			g.State, g.Error = GuideFailed, "the reviewer failed"
		case reply == "":
			g.State, g.Error = GuideFailed, "the reviewer gave no answer"
		default:
			repos := make([]string, 0, len(g.Ranges))
			for _, r := range g.Ranges {
				repos = append(repos, r.Repo)
			}
			g.State = GuideReady
			g.Summary, g.Sections, g.Structured = ParseGuide(reply, repos)
		}
		if ok, err := s.store.FinishGuide(ctx, g); err != nil {
			s.logger.Warn("store a guide failed", "guide", g.ID, "err", err)
		} else if ok {
			s.broadcast(protocol.FleetKindReviewGuide, g)
		}
	}
	if chatID != "" {
		s.reviewers.Close(ctx, chatID)
	}
	if round == nil {
		return
	}
	verdict, notes := VerdictFailed, "the reviewer failed"
	if !failed && reply != "" {
		approve, n := ParseVerdict(reply)
		verdict, notes = VerdictChangesRequested, n
		if approve || n == "" {
			verdict, notes = VerdictApproved, ""
		}
	} else if !failed {
		notes = "the reviewer gave no answer"
	}
	r := *round
	r.Verdict, r.Note, r.DecidedAt = verdict, notes, now
	decided, ok, err := s.store.DecideRound(ctx, r.ID, verdict, notes, now, decidedEvent(r))
	if err != nil {
		s.logger.Warn("store a cross-review verdict failed", "round", r.ID, "err", err)
		return
	}
	if !ok {
		return // processed already
	}
	s.kick()
	s.broadcast(protocol.FleetKindReviewRound, decided)
	run := Run{IssueID: decided.IssueID, AuthorChatID: decided.ChatID, TaskID: decided.TaskID, Digest: decided.Digest, Summary: decided.Summary}
	agent := cmp.Or(decided.ReviewerAgent, "agent")
	var body string
	switch verdict {
	case VerdictApproved:
		body = "Cross-review (" + agent + ") approved."
	case VerdictChangesRequested:
		body = "Cross-review (" + agent + ") requested changes.\n" + notes
	case VerdictFailed:
		body = "Cross-review (" + agent + ") failed (" + notes + "); the run completes without review."
	case VerdictPending:
	}
	s.runs.Comment(ctx, run.IssueID, "review:"+agent, textutil.EllipsizeRunes(body, commentRunes))
	switch verdict {
	case VerdictApproved, VerdictFailed, VerdictPending:
		s.runs.Complete(ctx, run)
	case VerdictChangesRequested:
		rounds, err := s.store.Rounds(ctx, decided.SubjectKind, decided.SubjectID)
		if err != nil {
			s.logger.Warn("cross-review: read the rounds failed; completing", "issue_id", run.IssueID, "err", err)
			s.runs.Complete(ctx, run)
			return
		}
		n, limit := agentChanges(rounds), s.runs.RetryLimit(ctx, run.IssueID)
		if n >= limit {
			s.runs.Escalate(ctx, run)
			return
		}
		prompt := fmt.Sprintf("A reviewer (%s) requested changes (round %d/%d). Address them, then end your turn.\n%s", agent, n, limit, notes)
		if err := s.runs.SendTurn(ctx, run.IssueID, prompt); err != nil {
			s.logger.Warn("cross-review: sending changes to the author failed; completing", "issue_id", run.IssueID, "err", err)
			s.runs.Complete(ctx, run)
		}
	}
}

// agentChanges counts the cross-reviewers' change requests at the end of rounds, since the
// last round that was anything else: the run's review rounds so far.
func agentChanges(rounds []Round) int {
	n := 0
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].Reviewer != ReviewerAgent || rounds[i].Verdict != VerdictChangesRequested {
			break
		}
		n++
	}
	return n
}

// Reconcile finishes the reviewers that ended while the hub was not listening (at start):
// each pending round's and guide's chat is read; one that answered is processed as its
// turn's end, one that failed, is gone or lost its turn fails (the run completes without
// review), one still working is left to its turn's end.
func (s *Service) Reconcile(ctx context.Context) error {
	if s.reviewers == nil {
		return nil
	}
	rounds, err := s.store.PendingRounds(ctx)
	if err != nil {
		return err
	}
	guides, err := s.store.PendingGuides(ctx)
	if err != nil {
		return err
	}
	type pending struct {
		round *Round
		guide *Guide
	}
	var order []string
	byChat := map[string]*pending{}
	at := func(chat string) *pending {
		p := byChat[chat]
		if p == nil {
			p = &pending{}
			byChat[chat] = p
			order = append(order, chat)
		}
		return p
	}
	for i := range rounds {
		if rounds[i].ReviewerChatID == "" {
			g, gerr := s.store.Guide(ctx, rounds[i].GuideID)
			if gerr != nil {
				g = Guide{ID: rounds[i].GuideID}
			}
			if s.failRound(ctx, rounds[i], g, "the hub stopped before the reviewer started") {
				s.completeFailed(ctx, rounds[i])
			}
			continue
		}
		at(rounds[i].ReviewerChatID).round = &rounds[i]
	}
	for i := range guides {
		if guides[i].ReviewerChatID == "" {
			s.failGuide(ctx, guides[i], "the hub stopped before the reviewer started")
			continue
		}
		at(guides[i].ReviewerChatID).guide = &guides[i]
	}
	for _, chat := range order {
		p := byChat[chat]
		st, err := s.reviewers.State(ctx, chat)
		switch {
		case errors.Is(err, ErrNotFound):
			s.finishReviewer(ctx, chat, p.round, p.guide, "", true)
		case err != nil:
			s.logger.Warn("reconcile a reviewer failed", "chat_id", chat, "err", err)
		case st.Working:
			continue
		case st.Failed || st.Reply == "":
			s.finishReviewer(ctx, chat, p.round, p.guide, "", true)
		default:
			s.finishReviewer(ctx, chat, p.round, p.guide, st.Reply, false)
		}
	}
	return nil
}

// completeFailed completes the run of a cross-review round that never got a reviewer.
func (s *Service) completeFailed(ctx context.Context, r Round) {
	if s.runs == nil || r.IssueID == "" {
		return
	}
	s.runs.Complete(ctx, Run{IssueID: r.IssueID, AuthorChatID: r.ChatID, TaskID: r.TaskID, Digest: r.Digest, Summary: r.Summary})
}

// --- on-demand guides -----------------------------------------------------------------------

// Generate asks an agent for a Change Guide of a task's review now (cross-review on or
// not): of the change since the last verdict, else of the whole change. A guide being
// written already is returned as it is.
func (s *Service) Generate(ctx context.Context, task string) (Guide, error) {
	if s.reviewers == nil {
		return Guide{}, fmt.Errorf("%w: this hub runs no reviewers", ErrConflict)
	}
	sub, err := s.subject(ctx, SubjectRef{Task: task})
	if err != nil {
		return Guide{}, err
	}
	guides, err := s.store.Guides(ctx, sub.Kind, sub.ID)
	if err != nil {
		return Guide{}, err
	}
	if len(guides) > 0 && guides[0].State == GuidePending {
		return guides[0], nil
	}
	rounds, err := s.store.Rounds(ctx, sub.Kind, sub.ID)
	if err != nil {
		return Guide{}, err
	}
	last, round := lastVerdict(rounds), nextRound(rounds)
	br, err := s.brief(ctx, sub, last)
	if err != nil {
		return Guide{}, err
	}
	if len(br.ranges) == 0 {
		return Guide{}, fmt.Errorf("%w: the hub has no snapshots of %s's change", ErrConflict, sub.SID)
	}
	g := Guide{ID: ids.UUID(), SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, Round: round, Source: GuideOnDemand,
		State: GuidePending, Ranges: br.ranges, SinceVerdict: br.since, Sections: []Section{}, CreatedAt: s.now().UTC()}
	if err := s.store.AddGuide(ctx, g); err != nil {
		return Guide{}, err
	}
	rv, err := s.reviewers.Create(ctx, ReviewerRequest{Subject: sub, Title: "Guide " + sub.SID + ": " + sub.Title})
	if err == nil {
		if err = s.setReviewer(ctx, nil, &g, rv); err == nil {
			if err = s.reviewers.Send(ctx, rv.ChatID, guidePrompt(sub, round, last, br)); err != nil {
				s.reviewers.Close(ctx, rv.ChatID)
			}
		}
	}
	if err != nil {
		s.failGuide(ctx, g, "the guide's writer could not start: "+err.Error())
		return Guide{}, err
	}
	s.broadcast(protocol.FleetKindReviewGuide, g)
	return g, nil
}

// --- the reviewer's reads -------------------------------------------------------------------

// ReadView is what a reviewer's read returns.
type ReadView string

const (
	// ReadDiff: the diff (one file's, or the whole range's), capped.
	ReadDiff ReadView = "diff"
	// ReadFile: a file at the change's end, numbered lines, capped.
	ReadFile ReadView = "file"
)

// ReadRequest is a reviewer's read of an issue's change (issue_get view=diff|file).
type ReadRequest struct {
	Issue string
	View  ReadView
	Repo  string
	Path  string
	// Base: the whole change, not only what changed since the last verdict.
	Base bool
}

// Read serves a reviewer's read from the hub's shadow repo: the issue's change since the
// last verdict (or its base), as a capped diff or a file at its end.
func (s *Service) Read(ctx context.Context, req ReadRequest) (string, error) {
	if s.shadows == nil {
		return "", fmt.Errorf("%w: this hub keeps no snapshots", ErrConflict)
	}
	switch req.View {
	case ReadDiff:
	case ReadFile:
		if req.Path == "" {
			return "", fmt.Errorf("%w: view=file needs a path", ErrInvalid)
		}
	default:
		return "", fmt.Errorf("%w: view %q (diff or file)", ErrInvalid, req.View)
	}
	if req.Path != "" && !gitutil.ValidSnapshotPath(req.Path) {
		return "", fmt.Errorf("%w: path %q", ErrInvalid, req.Path)
	}
	sub, err := s.subject(ctx, SubjectRef{Issue: req.Issue})
	if err != nil {
		return "", err
	}
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return "", err
	}
	if req.Repo != "" {
		cs = slices.DeleteFunc(cs, func(c repoChange) bool { return c.Repo != req.Repo && c.RepoID != req.Repo })
	}
	switch {
	case len(cs) == 0:
		return "", fmt.Errorf("%w: the hub has no snapshots of %s's change%s", ErrNotFound, sub.SID, inRepo(req.Repo))
	case len(cs) > 1 && req.Path != "":
		return "", fmt.Errorf("%w: the change is in several repos; name one with repo", ErrInvalid)
	}
	rounds, err := s.store.Rounds(ctx, sub.Kind, sub.ID)
	if err != nil {
		return "", err
	}
	last := lastVerdict(rounds)
	var b strings.Builder
	budget := s.cfg.ReadBytes
	for _, c := range cs {
		dir, err := s.shadows.Shadow(ctx, c.RepoID)
		if err != nil {
			return "", err
		}
		if req.View == ReadFile {
			f, err := gitutil.ReadFileAtCommit(ctx, dir, c.End, req.Path, int64(budget))
			if err != nil {
				return "", err
			}
			if !f.Exists {
				return "", fmt.Errorf("%w: %s has no %s at the change's end", ErrNotFound, c.Repo, req.Path)
			}
			if f.Binary {
				return fmt.Sprintf("%s/%s at %s: binary, %d bytes", c.Repo, req.Path, gitutil.ShortSHA(c.End), f.Size), nil
			}
			lines := strings.Split(strings.TrimRight(string(f.Data), "\n"), "\n")
			width := len(fmt.Sprint(len(lines)))
			fmt.Fprintf(&b, "%s/%s at %s (%d bytes)\n", c.Repo, req.Path, gitutil.ShortSHA(c.End), f.Size)
			for i, l := range lines {
				fmt.Fprintf(&b, "%*d  %s\n", width, i+1, l)
			}
			if f.Truncated {
				b.WriteString("(the rest of the file is not shown)\n")
			}
			return b.String(), nil
		}
		from, label := c.Base, "the whole change"
		if h := headOf(last, c.RepoID); h != "" && !req.Base {
			from, label = h, "since the last verdict"
		}
		var paths []string
		if req.Path != "" {
			paths = []string{req.Path}
		}
		fmt.Fprintf(&b, "%s %s..%s (%s)\n", c.Repo, gitutil.ShortSHA(cmp.Or(from, "empty")), gitutil.ShortSHA(c.End), label)
		if from == c.End {
			b.WriteString("(no change)\n")
			continue
		}
		if budget <= 0 {
			b.WriteString("(not shown: the read's budget is spent; read one path at a time)\n")
			continue
		}
		p, cut, err := gitutil.SnapshotPatch(ctx, dir, from, c.End, paths, budget)
		if err != nil {
			return "", err
		}
		budget -= len(p)
		b.WriteString(p)
		if cut {
			b.WriteString("\n(the rest is not shown: read one path at a time)\n")
		}
	}
	return b.String(), nil
}

func inRepo(repo string) string {
	if repo == "" {
		return ""
	}
	return " in " + repo
}
