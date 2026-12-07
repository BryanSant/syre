package review

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/events"
)

// Store is the domain's persistence (reviewsql). Errors wrap ErrNotFound for what does
// not exist.
type Store interface {
	// AddRound inserts a round, numbered one past the subject's last (Round is set on the
	// returned copy), with evs appended to the outbox in the same transaction.
	AddRound(ctx context.Context, r Round, evs ...events.Event) (Round, error)
	// SetRoundReviewer records a pending round's reviewer chat.
	SetRoundReviewer(ctx context.Context, id, chatID, agent string) error
	// DecideRound gives a pending round its verdict (with evs); false when it was not
	// pending any more (a verdict already processed).
	DecideRound(ctx context.Context, id string, v Verdict, note string, at time.Time, evs ...events.Event) (Round, bool, error)
	// Rounds are a subject's rounds, oldest first.
	Rounds(ctx context.Context, kind SubjectKind, subjectID string) ([]Round, error)
	// RoundByReviewer is the pending round whose reviewer is chatID.
	RoundByReviewer(ctx context.Context, chatID string) (Round, error)
	// PendingRounds are every subject's pending rounds.
	PendingRounds(ctx context.Context) ([]Round, error)

	// AddGuide inserts a guide.
	AddGuide(ctx context.Context, g Guide) error
	// SetGuideReviewer records a pending guide's reviewer chat.
	SetGuideReviewer(ctx context.Context, id, chatID, agent string) error
	// FinishGuide stores a pending guide's result (State ready or failed); false when it
	// was not pending any more.
	FinishGuide(ctx context.Context, g Guide) (bool, error)
	Guide(ctx context.Context, id string) (Guide, error)
	// Guides are a subject's guides, newest first.
	Guides(ctx context.Context, kind SubjectKind, subjectID string) ([]Guide, error)
	// GuideByReviewer is the pending guide whose reviewer is chatID.
	GuideByReviewer(ctx context.Context, chatID string) (Guide, error)
	PendingGuides(ctx context.Context) ([]Guide, error)

	// PutSeen records files as seen (replacing what the person had of each).
	PutSeen(ctx context.Context, seen []Seen) error
	// Unsee forgets that reviewer saw a file.
	Unsee(ctx context.Context, kind SubjectKind, subjectID, reviewer, repoID, path string) error
	// SeenBy is what reviewer has seen of a subject.
	SeenBy(ctx context.Context, kind SubjectKind, subjectID, reviewer string) ([]Seen, error)

	// AddComment inserts a comment, minting its id and sid.
	AddComment(ctx context.Context, c Comment) (Comment, error)
	// Comment finds a comment by id or sid.
	Comment(ctx context.Context, ref string) (Comment, error)
	// Comments are a subject's comments, oldest first.
	Comments(ctx context.Context, kind SubjectKind, subjectID string) ([]Comment, error)
	// UpdateComment stores a comment's body, status and sent round.
	UpdateComment(ctx context.Context, c Comment) error
	// MarkSent marks open comments sent with round.
	MarkSent(ctx context.Context, ids []string, round int, at time.Time) error
	DeleteComment(ctx context.Context, id string) error

	// DeleteProject deletes a project's rows; DeleteRepo a repo's comments and seen files.
	DeleteProject(ctx context.Context, projectID string) error
	DeleteRepo(ctx context.Context, repoID string) error
}
