package worker

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/linkwatch"
)

// A wake or network change that lands as an attempt ends is never lost: the attempt's
// watch either took it (and returns its reason) or left it for the wait between attempts.
func TestReconnectAttemptKeepsAChangeAtItsEnd(t *testing.T) {
	t.Parallel()
	attemptAt := time.Now()
	for i := range 2000 {
		l := &reconnectLoop{kick: make(chan linkwatch.Change, 1)}
		canceled := false
		stop := l.watchKicks(attemptAt, func() { canceled = true })
		l.kick <- linkwatch.Change{Reason: linkwatch.ReasonWake, Since: attemptAt.Add(time.Second)}
		reason := stop()
		switch {
		case reason != nil:
			if *reason != linkwatch.ReasonWake || !canceled {
				t.Fatalf("run %d: reason %q canceled %v", i, *reason, canceled)
			}
		case len(l.kick) != 1:
			t.Fatalf("run %d: the change was taken but its reason lost", i)
		}
	}
}
