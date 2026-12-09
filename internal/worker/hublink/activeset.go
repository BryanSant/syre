package hublink

import (
	"slices"
	"sync"
)

// ActiveSet is the ids of the work a module is running here, which worker.hello reports
// (Registry.ReportActive with IDs). The zero value is empty and ready. Safe for
// concurrent use.
type ActiveSet struct {
	mu  sync.Mutex
	ids map[string]bool
}

// Add records id as running; false when it is already (a repeated message).
func (s *ActiveSet) Add(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids[id] {
		return false
	}
	if s.ids == nil {
		s.ids = map[string]bool{}
	}
	s.ids[id] = true
	return true
}

// Remove records id as no longer running.
func (s *ActiveSet) Remove(id string) {
	s.mu.Lock()
	delete(s.ids, id)
	s.mu.Unlock()
}

// IDs lists the running ids, sorted.
func (s *ActiveSet) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.ids))
	for id := range s.ids {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}
