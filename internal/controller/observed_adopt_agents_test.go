package controller

import (
	"testing"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/worker"
)

// TestAdoptEligibleAgentMatchesTheWorker: the hub accepts an Adopt only for an agent
// whose machine will carry it out (worker.AdoptEligibleAgent). An agent with no observer
// (opencode, kiro, pi) has no observed session id to resume, so neither side offers it.
func TestAdoptEligibleAgentMatchesTheWorker(t *testing.T) {
	t.Parallel()
	for _, agent := range append(providers.All(), "mock", "cursor", "shell") {
		hub, _ := adoptEligibleAgent(agent)
		machine, _ := worker.AdoptEligibleAgent(agent)
		if hub != machine {
			t.Errorf("%s: the hub says adoptable=%v, the machine %v", agent, hub, machine)
		}
	}
}
