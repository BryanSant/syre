package provenance

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/BryanSant/syre/internal/gitutil"
)

// Review comments with a landed merge: the work's inline review comments that reached the
// agent or a person settled (the review domain's, through Reviews) are kept with the merge
// in the domain's own table, as they were when the work landed, and a lookup returns the
// ones on the blamed line or its hunk. Their lines are mapped into the merge's To when its
// hunks are computed: a comment was written on a turn's snapshot, the lines moved after.

// maxLineComments bounds the comments a lookup returns.
const maxLineComments = 5

// workComments are the work's review comments of repoID, their bodies cut to the
// configured length (none without the review domain, or when its subject is gone).
func (s *Service) workComments(ctx context.Context, taskID, issueID, repoID string) ([]ReviewComment, error) {
	if s.reviews == nil {
		return nil, nil
	}
	all, err := s.reviews.Comments(ctx, taskID, issueID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ReviewComment
	for _, c := range all {
		if c.RepoID != repoID {
			continue
		}
		c.Body = Snip(c.Body, s.cfg.CommentRunes)
		c.Start, c.End, c.Anchor = 0, 0, ""
		out = append(out, c)
	}
	return out, nil
}

// anchorComments maps each comment's lines from the commit it was written on into to
// (the merge's To, where its hunks' lines are). A file comment has no lines; a comment
// whose commit the shadow repo lacks, or whose file to lacks, is not placed (0).
func anchorComments(ctx context.Context, dir, to string, cs []ReviewComment) []ReviewComment {
	for i := range cs {
		c := &cs[i]
		c.Start, c.End = 0, 0
		switch c.Side {
		case SideFile:
			continue
		case SideOld, SideNew:
		}
		if c.LineStart < 1 || c.Commit == "" {
			continue
		}
		if c.Commit == to {
			c.Start, c.End = c.LineStart, max(c.LineEnd, c.LineStart)
			continue
		}
		hunks, err := gitutil.DiffHunks(ctx, dir, c.Commit, to, c.Path)
		if err != nil {
			continue // the shadow repo lacks the commit: the comment stays with the file
		}
		c.Start, c.End = mapLines(hunks, c.LineStart, max(c.LineEnd, c.LineStart))
	}
	return cs
}

// mapLines maps the lines start..end of a file through a diff's hunks (no context lines)
// into the new side. Lines a hunk changed map onto what the hunk put there (the lines
// written after the comment, which it most likely asked for); 0, 0 when the new side has
// nothing there (the file is gone).
func mapLines(hunks []gitutil.Hunk, start, end int) (int, int) {
	a, b := mapLine(hunks, start, false), mapLine(hunks, end, true)
	if a == 0 || b == 0 {
		return 0, 0
	}
	if b < a {
		a, b = b, a
	}
	return a, b
}

// mapLine maps one old line to the new side (last: the end of a range, for a changed
// line: the hunk's last new line).
func mapLine(hunks []gitutil.Hunk, line int, last bool) int {
	delta := 0
	for _, h := range hunks {
		if h.OldLines == 0 {
			// Lines inserted after old line OldStart.
			if h.OldStart < line {
				delta += h.NewLines
				continue
			}
			break
		}
		if h.OldStart+h.OldLines-1 < line {
			delta += h.NewLines - h.OldLines
			continue
		}
		if h.OldStart > line {
			break
		}
		// The hunk changed the line.
		if h.NewLines == 0 {
			return h.NewStart // removed: the line before the gap (0 at the file's start, or when the file is gone)
		}
		if last {
			return h.NewStart + h.NewLines - 1
		}
		return h.NewStart
	}
	return line + delta
}

// commentsAt are the comments on the blamed line (line in the merge's To; 0: unknown) or
// on the hunk it is in, then the file's whole-file comments, most closely tied first, at
// most maxLineComments. Each says how it is tied (Anchor).
func commentsAt(cs []ReviewComment, path string, line int, h *Hunk) []ReviewComment {
	var out []ReviewComment
	for _, c := range cs {
		if c.Path != path {
			continue
		}
		switch {
		case c.Side == SideFile:
			c.Anchor = AnchorFile
		case c.Start == 0:
			continue
		case line > 0 && c.Start <= line && line <= c.End:
			c.Anchor = AnchorLine
		case h != nil && c.Start <= h.Start+h.Count-1 && c.End >= h.Start:
			c.Anchor = AnchorHunk
		default:
			continue
		}
		out = append(out, c)
	}
	rank := func(a CommentAnchor) int {
		switch a {
		case AnchorLine:
			return 0
		case AnchorHunk:
			return 1
		case AnchorFile:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(out, func(a, b ReviewComment) int { return cmp.Compare(rank(a.Anchor), rank(b.Anchor)) })
	if len(out) > maxLineComments {
		out = out[:maxLineComments]
	}
	return out
}

// attachComments adds the merge's review comments on the blamed line (or its hunk, or its
// file) to a lookup's answer.
func (s *Service) attachComments(ctx context.Context, out *LineBlame) error {
	m := out.Merge
	if m == nil {
		return nil
	}
	path := cmp.Or(out.OriginPath, out.Path)
	if out.Hunk != nil {
		path = out.Hunk.Path
	}
	cs, err := s.store.Comments(ctx, m.ID, path)
	if err != nil || len(cs) == 0 {
		return err
	}
	// The blamed line is in the merge's To only when git blame named the merge's own
	// commit and its hunks are that commit's lines.
	line := 0
	if out.Confidence == ConfidenceExact && m.Source == SourceCommit && out.Origin != "" && out.Origin == m.To {
		line = out.OriginLine
	}
	out.Comments = commentsAt(cs, path, line, out.Hunk)
	return nil
}
