package observe

import (
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
)

// SharedProcs lets the sources of one discovery pass share a process listing: each
// source caches its own, so a pass over all six used to list the processes up to six
// times (a Toolhelp snapshot each on Windows). A listing is reused for ttl, which must
// stay well under the registry's watch debounce, so a discovery woken by a new agent's
// files never gets a listing older than the agent.
func SharedProcs(p CodexProcs, ttl time.Duration) CodexProcs {
	if p == nil {
		return nil
	}
	return &sharedProcs{CodexProcs: p, ttl: ttl}
}

type sharedProcs struct {
	CodexProcs
	ttl time.Duration

	mu   sync.Mutex
	list []shells.Proc
	at   time.Time
}

func (s *sharedProcs) Snapshot() ([]shells.Proc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list != nil && time.Since(s.at) < s.ttl {
		return slices.Clone(s.list), nil
	}
	list, err := s.CodexProcs.Snapshot()
	if err != nil {
		return nil, err
	}
	s.list, s.at = list, time.Now()
	return slices.Clone(list), nil
}
