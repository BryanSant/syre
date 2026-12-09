package controller

import (
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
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

// detectSubscriptions asks the machine that just connected for the sign-in of each agent
// it has whose subscriptions the hub can hold.
func (h *Hub) detectSubscriptions(wc *workerConn, agents []string) {
	if h.secretBox == nil {
		return
	}
	for _, agent := range agents {
		if !isValidSubscriptionProvider(agent) {
			continue
		}
		reqID := ids.UUID()
		h.mu.Lock()
		if h.autoHarvests == nil {
			h.autoHarvests = map[string]autoHarvest{}
		}
		h.autoHarvests[reqID] = autoHarvest{workerID: wc.id, machine: wc.name}
		h.mu.Unlock()
		if !h.sendWorkerJSON(wc, protocol.MsgCredentialHarvestRequest, protocol.CredentialHarvestRequest{RequestID: reqID, Provider: agent}) {
			h.takeAutoHarvest(reqID)
			continue
		}
		time.AfterFunc(autoHarvestTimeout, func() { h.takeAutoHarvest(reqID) })
	}
}

// takeAutoHarvest removes and returns the detection a result answers.
func (h *Hub) takeAutoHarvest(reqID string) (autoHarvest, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, ok := h.autoHarvests[reqID]
	delete(h.autoHarvests, reqID)
	return a, ok
}

// onDetectedSignIn keeps every sign-in or API key a machine reported: as a new
// subscription named for its account (else for the machine and source dir it came from),
// or to revive the same subscription when its sign-in expired. Any other subscription of
// the same name is left as it is: a working one because the hub refreshes its own tokens
// and a second copy would only race it, a disabled one because a person turned it off,
// and a cooling-down one because its limit is the account's, not the token's.
func (h *Hub) onDetectedSignIn(ctx context.Context, a autoHarvest, res protocol.CredentialHarvestResult) {
	if res.Error != "" || len(res.Found) == 0 {
		h.logger.Debug("no sign-in to detect", "worker_id", a.workerID, "provider", res.Provider, "err", res.Error)
		return
	}
	savedAny := false
	for _, item := range res.Found {
		if !providers.BundleSignedIn(res.Provider, item.Bundle) {
			continue
		}
		name := detectedSubscriptionName(res.Provider, providers.BundleAccount(res.Provider, item.Bundle), a.machine, item.Source)
		_, err := h.saveHarvestedSubscription(ctx, name, res.Provider, item.AuthType, item.Bundle, item.ExpiresAt, item.RefreshSupported, 0, harvestReviveExpired)
		if errors.Is(err, errSubscriptionKept) {
			continue
		}
		if err != nil {
			h.logger.Warn("could not keep a detected subscription", "worker_id", a.workerID, "provider", res.Provider, "name", name, "err", err)
			continue
		}
		h.logger.Info("detected a subscription", "worker_id", a.workerID, "provider", res.Provider, "name", name)
		savedAny = true
	}
	if savedAny {
		h.assignKeepersSoon()
	}
}

// detectedSubscriptionName names a detected sign-in: "<agent> · <account>", or
// "<agent> · <machine> (<source>)" / "<agent> · <machine>" when its files don't name the account.
func detectedSubscriptionName(provider, account, machine, source string) string {
	if account != "" {
		return provider + " · " + account
	}
	if source != "" {
		return provider + " · " + machine + " (" + source + ")"
	}
	return provider + " · " + machine
}
