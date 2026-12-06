// Package decision summarizes how people decide what Syre asks them to decide: a Review
// of an agent's work and the approval of a deploy that waits for one
// (docs/design/factory.md, "Decision timing"). Through M1 a person approves every Review
// and every production deploy (the loop's two taps); recording how long each tap took and
// how often it said yes on the first look tells whether the taps are rubber stamps, which
// decides whether an autonomy policy should replace one.
//
// Each side records its own decisions where they belong (Review decisions in the hub's
// review store, deploy approvals in the deploy domain) and summarizes them with
// Summarize, so both answer the same Summary.
package decision

import (
	"slices"
	"time"
)

// Sample is one decision as the summary needs it.
type Sample struct {
	// Waited is the time from when the decision became available (the work reached
	// Review, the deploy was asked for) to when a person made it.
	Waited time.Duration
	// Approved: approved (else changes were requested, or the deploy was denied).
	Approved bool
	// FirstLook: the first decision on its item (an issue's first Review; every deploy
	// approval is one).
	FirstLook bool
}

// Summary is decisions made since a time.
type Summary struct {
	Since     time.Time `json:"since"`
	Decisions int       `json:"decisions"`
	Approved  int       `json:"approved"`
	// Rejected: a Review that requested changes, a deploy that was denied.
	Rejected int `json:"rejected"`
	// FirstLooks are the decisions that were the first on their item;
	// ApprovedFirstLook those that approved (a Review approved without changes).
	FirstLooks        int `json:"first_looks"`
	ApprovedFirstLook int `json:"approved_first_look"`
	// MedianSeconds is the median time to decision (0 with none).
	MedianSeconds int64 `json:"median_seconds"`
}

// Summarize summarizes samples, the decisions made since since.
func Summarize(since time.Time, samples []Sample) Summary {
	s := Summary{Since: since.UTC(), Decisions: len(samples)}
	waits := make([]time.Duration, 0, len(samples))
	for _, x := range samples {
		if x.Approved {
			s.Approved++
		} else {
			s.Rejected++
		}
		if x.FirstLook {
			s.FirstLooks++
			if x.Approved {
				s.ApprovedFirstLook++
			}
		}
		waits = append(waits, max(x.Waited, 0))
	}
	s.MedianSeconds = int64(Median(waits) / time.Second)
	return s
}

// Median is the median of ds (0 for none; the mean of the middle two for an even count).
func Median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := slices.Clone(ds)
	slices.Sort(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// DefaultWindow is how far back a summary looks unless asked otherwise.
const DefaultWindow = 30 * 24 * time.Hour

// Window is the window a request names in days (1..365), else DefaultWindow.
func Window(days int) time.Duration {
	if days < 1 || days > 365 {
		return DefaultWindow
	}
	return time.Duration(days) * 24 * time.Hour
}
