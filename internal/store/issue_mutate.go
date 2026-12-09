package store

import (
	"context"
	"errors"
)

// issueRW is the part of Store that MutateIssue uses.
type issueRW interface {
	GetIssue(ctx context.Context, id string) (Issue, error)
	UpdateIssue(ctx context.Context, t Issue) (Issue, error)
}

// issueMutateTries bounds MutateIssue's retries of a write that lost a race.
const issueMutateTries = 8

// MutateIssue applies fn to the current row of issue id and writes the result when fn
// reports a change. When another writer changed the row in between (ErrStale: the
// scheduler claimed it, a run released it, another update landed), it reads the row
// again and re-applies fn, so fn must derive its change, and any precondition it
// checks, from the row it is given, never from an earlier read. It returns the row as
// written (or as read, when fn changed nothing) and whether it wrote.
func MutateIssue(ctx context.Context, st issueRW, id string, fn func(t *Issue) (bool, error)) (Issue, bool, error) {
	for try := 1; ; try++ {
		t, err := st.GetIssue(ctx, id)
		if err != nil {
			return Issue{}, false, err
		}
		changed, err := fn(&t)
		if err != nil || !changed {
			return t, false, err
		}
		updated, err := st.UpdateIssue(ctx, t)
		if err == nil {
			return updated, true, nil
		}
		if !errors.Is(err, ErrStale) || try == issueMutateTries {
			return Issue{}, false, err
		}
	}
}
