package subscription

import (
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Subscriptions find themselves: every machine that connects is asked for the sign-in
// of each agent CLI it has, and a sign-in the fleet doesn't have yet becomes a
// subscription. Nobody imports one by hand to start; the Subscriptions view is for adding more.

// autoHarvest is a detection asked of a machine, by request id.
type autoHarvest struct {
	workerID, machine string
}

// autoHarvestTimeout is how long a detection's request id is kept for its result.
const autoHarvestTimeout = time.Minute

// Detect asks machine m, which just connected or installed agents, for the sign-in of
// each of agents whose subscriptions the hub can hold.
func (s *Service) Detect(m fleet.Machine, agents []string) {
	if s.secretBox() == nil {
		return
	}
	for _, agent := range agents {
		if !isValidProvider(agent) {
			continue
		}
		reqID := ids.UUID()
		s.mu.Lock()
		s.autoHarvests[reqID] = autoHarvest{workerID: m.ID, machine: m.Name}
		s.mu.Unlock()
		if s.links.Send(m.ID, protocol.MsgCredentialHarvestRequest, protocol.CredentialHarvestRequest{RequestID: reqID, Provider: agent}) != nil {
			s.takeAutoHarvest(reqID)
			continue
		}
		time.AfterFunc(autoHarvestTimeout, func() { s.takeAutoHarvest(reqID) })
	}
}

// takeAutoHarvest removes and returns the detection a result answers.
func (s *Service) takeAutoHarvest(reqID string) (autoHarvest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.autoHarvests[reqID]
	delete(s.autoHarvests, reqID)
	return a, ok
}

// onDetectedSignIn keeps every sign-in or API key a machine reported: as a new
// subscription named for its account (else for the machine and source dir it came from),
// or to revive the same subscription when its sign-in expired. Any other subscription of
// the same name is left as it is: a working one because the hub refreshes its own tokens
// and a second copy would only race it, a disabled one because a person turned it off,
// and a cooling-down one because its limit is the account's, not the token's.
func (s *Service) onDetectedSignIn(ctx context.Context, a autoHarvest, res protocol.CredentialHarvestResult) {
	if res.Error != "" || len(res.Found) == 0 {
		s.logger.Debug("no sign-in to detect", "worker_id", a.workerID, "provider", res.Provider, "err", res.Error)
		return
	}
	savedAny := false
	for _, item := range res.Found {
		if !providers.BundleSignedIn(res.Provider, item.Bundle) {
			continue
		}
		name := detectedName(res.Provider, providers.BundleAccount(res.Provider, item.Bundle), a.machine, item.Source)
		_, err := s.SaveHarvested(ctx, name, res.Provider, item, 0, HarvestReviveExpired)
		if errors.Is(err, ErrKept) {
			continue
		}
		if err != nil {
			s.logger.Warn("could not keep a detected subscription", "worker_id", a.workerID, "provider", res.Provider, "name", name, "err", err)
			continue
		}
		s.logger.Info("detected a subscription", "worker_id", a.workerID, "provider", res.Provider, "name", name)
		savedAny = true
	}
	if savedAny {
		s.AssignKeepersSoon()
	}
}

// detectedName names a detected sign-in: "<agent> · <account>", or
// "<agent> · <machine> (<source>)" / "<agent> · <machine>" when its files don't name the account.
func detectedName(provider, account, machine, source string) string {
	if account != "" {
		return provider + " · " + account
	}
	if source != "" {
		return provider + " · " + machine + " (" + source + ")"
	}
	return provider + " · " + machine
}
