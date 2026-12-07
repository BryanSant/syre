package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Bounds of inline comments.
const (
	maxCommentBody  = 8000
	maxCommentLines = 1000
	// quoteRunes caps one quoted line of code.
	quoteRunes = 160
	// quoteFileBytes caps the file read to quote from.
	quoteFileBytes = 4 << 20
)

// NewComment is an inline comment a person writes on a review's diff.
type NewComment struct {
	Task   string
	Author string
	Repo   string
	Path   string
	Side   Side
	// LineStart..LineEnd are lines of Commit's file (both 0 for a comment on the file).
	LineStart int
	LineEnd   int
	// Commit is the snapshot or commit of the comment's side; To the diff's end (default
	// Commit).
	Commit string
	To     string
	Body   string
}

// AddComment adds an open inline comment, anchored to its lines of a commit the hub's
// shadow repo has.
func (s *Service) AddComment(ctx context.Context, n NewComment) (Comment, error) {
	body := strings.TrimSpace(n.Body)
	switch {
	case body == "":
		return Comment{}, fmt.Errorf("%w: the comment is empty", ErrInvalid)
	case len(body) > maxCommentBody:
		return Comment{}, fmt.Errorf("%w: the comment is longer than %d bytes", ErrInvalid, maxCommentBody)
	case !gitutil.ValidSnapshotPath(n.Path):
		return Comment{}, fmt.Errorf("%w: path %q", ErrInvalid, n.Path)
	case !gitutil.ValidObjectName(n.Commit) || (n.To != "" && !gitutil.ValidObjectName(n.To)):
		return Comment{}, fmt.Errorf("%w: commits are full object names", ErrInvalid)
	}
	switch n.Side {
	case SideFile:
		n.LineStart, n.LineEnd = 0, 0
	case SideOld, SideNew:
		if n.LineEnd == 0 {
			n.LineEnd = n.LineStart
		}
		if n.LineStart < 1 || n.LineEnd < n.LineStart || n.LineEnd-n.LineStart >= maxCommentLines {
			return Comment{}, fmt.Errorf("%w: lines %d-%d", ErrInvalid, n.LineStart, n.LineEnd)
		}
	default:
		return Comment{}, fmt.Errorf("%w: side %q (old, new or file)", ErrInvalid, n.Side)
	}
	sub, err := s.subject(ctx, SubjectRef{Task: n.Task})
	if err != nil {
		return Comment{}, err
	}
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return Comment{}, err
	}
	i := slices.IndexFunc(cs, func(c repoChange) bool { return c.Repo == n.Repo || c.RepoID == n.Repo })
	if i < 0 {
		return Comment{}, fmt.Errorf("%w: %s's change has no repo %q", ErrNotFound, sub.SID, n.Repo)
	}
	if s.shadows != nil {
		dir, err := s.shadows.Shadow(ctx, cs[i].RepoID)
		if err != nil {
			return Comment{}, err
		}
		want := []string{n.Commit}
		if n.To != "" && n.To != n.Commit {
			want = append(want, n.To)
		}
		have, err := gitutil.HaveObjects(ctx, dir, want)
		if err != nil {
			return Comment{}, err
		}
		if len(have) != len(want) {
			return Comment{}, fmt.Errorf("%w: the shadow repo of %s lacks %s", ErrNotFound, cs[i].Repo, strings.Join(want, ", "))
		}
	}
	now := s.now().UTC()
	c, err := s.store.AddComment(ctx, Comment{SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, RepoID: cs[i].RepoID, Repo: cs[i].Repo,
		Path: n.Path, Side: n.Side, LineStart: n.LineStart, LineEnd: n.LineEnd, Commit: n.Commit, To: cmp.Or(n.To, n.Commit),
		Author: n.Author, Body: body, Status: CommentOpen, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		return Comment{}, err
	}
	s.broadcast(protocol.FleetKindReviewComment, c)
	return c, nil
}

// Comments are a task's review's comments, oldest first (status "": all).
func (s *Service) Comments(ctx context.Context, task string, status CommentStatus) ([]Comment, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: task})
	if err != nil {
		return nil, err
	}
	all, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return nil, err
	}
	out := []Comment{}
	for _, c := range all {
		if status == "" || c.Status == status {
			out = append(out, c)
		}
	}
	return out, nil
}

// Delivered are the comments of the review of the work a task (else an issue) delivered
// that reached the agent or a person settled: sent, outdated (sent, then a turn changed
// their lines) and resolved, oldest first. Open comments never left the review. What the
// provenance domain records with a landed merge.
func (s *Service) Delivered(ctx context.Context, taskID, issueID string) ([]Comment, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: taskID, Issue: issueID})
	if err != nil {
		return nil, err
	}
	all, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return nil, err
	}
	out := []Comment{}
	for _, c := range all {
		switch c.Status {
		case CommentSent, CommentOutdated, CommentResolved:
			out = append(out, c)
		case CommentOpen:
		}
	}
	return out, nil
}

// CommentPatch changes a comment: its body (while open), or its status (open or
// resolved: a person resolves a comment, or opens it again).
type CommentPatch struct {
	Body   *string
	Status *CommentStatus
}

// UpdateComment applies a person's change to a comment.
func (s *Service) UpdateComment(ctx context.Context, ref string, p CommentPatch) (Comment, error) {
	c, err := s.store.Comment(ctx, ref)
	if err != nil {
		return Comment{}, err
	}
	if p.Body != nil {
		body := strings.TrimSpace(*p.Body)
		switch {
		case c.Status != CommentOpen:
			return Comment{}, fmt.Errorf("%w: comment %s is %s; only an open comment is edited", ErrConflict, c.SID, c.Status)
		case body == "" || len(body) > maxCommentBody:
			return Comment{}, fmt.Errorf("%w: the comment is empty or longer than %d bytes", ErrInvalid, maxCommentBody)
		}
		c.Body = body
	}
	if p.Status != nil {
		switch *p.Status {
		case CommentResolved:
		case CommentOpen:
			if c.Status == CommentSent || c.Status == CommentOutdated {
				// Opened again: the next Request changes carries it once more.
				c.SentRound = 0
			}
		case CommentSent, CommentOutdated:
			return Comment{}, fmt.Errorf("%w: a person resolves or opens a comment; Syre sends and outdates it", ErrInvalid)
		default:
			return Comment{}, fmt.Errorf("%w: status %q", ErrInvalid, *p.Status)
		}
		c.Status = *p.Status
	}
	c.UpdatedAt = s.now().UTC()
	if err := s.store.UpdateComment(ctx, c); err != nil {
		return Comment{}, err
	}
	s.broadcast(protocol.FleetKindReviewComment, c)
	return c, nil
}

// DeleteComment deletes a comment.
func (s *Service) DeleteComment(ctx context.Context, ref string) error {
	c, err := s.store.Comment(ctx, ref)
	if err != nil {
		return err
	}
	return s.store.DeleteComment(ctx, c.ID)
}

// --- Request changes ---------------------------------------------------------------------

// quotes are the code lines each comment is on, read from the hub's shadow repo (the
// machine may be offline): at most QuoteLines lines of QuoteRunes each, numbered. A
// comment on a whole file, or whose lines cannot be read, has none.
func (s *Service) quotes(ctx context.Context, comments []Comment) map[string][]string {
	out := map[string][]string{}
	if s.shadows == nil {
		return out
	}
	files := map[string][]string{}
	for _, c := range comments {
		if c.Side == SideFile || c.LineStart < 1 {
			continue
		}
		key := c.RepoID + "\x00" + c.Commit + "\x00" + c.Path
		lines, ok := files[key]
		if !ok {
			dir, err := s.shadows.Shadow(ctx, c.RepoID)
			if err == nil {
				var f gitutil.FileAt
				if f, err = gitutil.ReadFileAtCommit(ctx, dir, c.Commit, c.Path, quoteFileBytes); err == nil && f.Exists && !f.Binary {
					lines = strings.Split(strings.ReplaceAll(string(f.Data), "\r\n", "\n"), "\n")
				}
			}
			if err != nil {
				s.logger.Debug("quote a comment's lines failed", "comment", c.SID, "err", err)
			}
			files[key] = lines
		}
		if c.LineStart > len(lines) {
			continue
		}
		end := min(c.LineEnd, len(lines))
		width := len(strconv.Itoa(end))
		var q []string
		for n := c.LineStart; n <= end; n++ {
			if len(q) == s.cfg.QuoteLines {
				q = append(q, fmt.Sprintf("%*s   … %d more lines", width, "", end-n+1))
				break
			}
			q = append(q, fmt.Sprintf("%*d | %s", width, n, clipRunes(lines[n-1], quoteRunes)))
		}
		out[c.ID] = q
	}
	return out
}

// Compile is the Request changes an agent gets for round: the person's summary, then
// every comment, grouped by repo and file and ordered by line, each with the code it is
// on (quotes, by comment id) and its text. The same comments give the same text.
func Compile(round int, summary string, comments []Comment, quotes map[string][]string) string {
	cs := slices.Clone(comments)
	slices.SortFunc(cs, func(a, b Comment) int {
		return cmp.Or(strings.Compare(a.Repo, b.Repo), strings.Compare(a.Path, b.Path), cmp.Compare(a.LineStart, b.LineStart),
			cmp.Compare(a.LineEnd, b.LineEnd), strings.Compare(string(a.Side), string(b.Side)), a.CreatedAt.Compare(b.CreatedAt),
			strings.Compare(a.ID, b.ID))
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Review round %d requested changes", round)
	switch len(cs) {
	case 0:
		b.WriteString(".\n")
	case 1:
		b.WriteString(" with 1 inline comment.\n")
	default:
		fmt.Fprintf(&b, " with %d inline comments.\n", len(cs))
	}
	if summary = strings.TrimSpace(summary); summary != "" {
		b.WriteString("\n" + summary + "\n")
	}
	repos := map[string]bool{}
	for _, c := range cs {
		repos[c.Repo] = true
	}
	lastFile := ""
	for _, c := range cs {
		file := c.Path
		if len(repos) > 1 {
			file = c.Repo + "/" + c.Path
		}
		if file != lastFile {
			fmt.Fprintf(&b, "\n## %s\n", file)
			lastFile = file
		}
		switch c.Side {
		case SideFile:
			b.WriteString("\nThe whole file:\n")
		case SideOld:
			fmt.Fprintf(&b, "\n%s (removed, as of %s):\n", lineLabel(c), short(c.Commit))
		case SideNew:
			fmt.Fprintf(&b, "\n%s:\n", lineLabel(c))
		}
		if q := quotes[c.ID]; len(q) > 0 {
			fence := codeFence(q)
			b.WriteString(fence + "\n" + strings.Join(q, "\n") + "\n" + fence + "\n")
		}
		for line := range strings.SplitSeq(strings.TrimSpace(c.Body), "\n") {
			b.WriteString(strings.TrimRight("> "+line, " ") + "\n")
		}
	}
	b.WriteString("\nAddress every point, then end your turn.")
	return b.String()
}

func lineLabel(c Comment) string {
	if c.LineEnd > c.LineStart {
		return fmt.Sprintf("Lines %d-%d", c.LineStart, c.LineEnd)
	}
	return fmt.Sprintf("Line %d", c.LineStart)
}

func short(sha string) string { return sha[:min(len(sha), 12)] }

// codeFence is a fence longer than any run of backticks in lines.
func codeFence(lines []string) string {
	longest := 0
	for _, l := range lines {
		run := 0
		for _, r := range l {
			if r == '`' {
				run++
				longest = max(longest, run)
			} else {
				run = 0
			}
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// --- outdated comments ---------------------------------------------------------------

// OnTurnSnapshotted marks outdated the sent comments whose lines the turn changed: a
// comment on the new side whose lines the turn's end changed (hunks from the comment's
// commit to the end overlap its lines); on a whole file, any change to it; on the old
// side, any change to the file since the diff it was written on. Idempotent: a comment
// only goes from sent to outdated.
func (s *Service) OnTurnSnapshotted(ctx context.Context, _ events.Meta, ev snapshot.TurnSnapshotted) error {
	end := cmp.Or(ev.After, ev.Before)
	if end == "" || s.shadows == nil {
		return nil
	}
	sub, err := s.work.Subject(ctx, SubjectRef{Issue: ev.IssueID, Chat: ev.ChatID})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	comments, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return err
	}
	var dir string
	for _, c := range comments {
		if c.Status != CommentSent || c.RepoID != ev.RepoID {
			continue
		}
		if dir == "" {
			if dir, err = s.shadows.Shadow(ctx, ev.RepoID); err != nil {
				return err
			}
		}
		out, err := outdated(ctx, dir, c, end)
		if err != nil {
			s.logger.Warn("check a review comment's lines failed", "comment", c.SID, "err", err)
			continue
		}
		if !out {
			continue
		}
		c.Status, c.UpdatedAt = CommentOutdated, s.now().UTC()
		if err := s.store.UpdateComment(ctx, c); err != nil {
			return err
		}
		s.broadcast(protocol.FleetKindReviewComment, c)
	}
	return nil
}

// outdated reports whether the change at end touches the comment's lines.
func outdated(ctx context.Context, dir string, c Comment, end string) (bool, error) {
	from := c.Commit
	if c.Side == SideOld {
		from = c.To
	}
	if from == end {
		return false, nil
	}
	hunks, err := gitutil.DiffHunks(ctx, dir, from, end, c.Path)
	if err != nil {
		return false, err
	}
	switch c.Side {
	case SideNew:
		for _, h := range hunks {
			if h.OverlapsOld(c.LineStart, c.LineEnd) {
				return true, nil
			}
		}
		return false, nil
	case SideOld, SideFile:
		return len(hunks) > 0, nil
	}
	return false, nil
}
