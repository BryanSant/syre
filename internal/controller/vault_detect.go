package controller

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Subscriptions find themselves: every machine that connects is asked for the sign-in
// of each agent CLI it has, and a sign-in the fleet doesn't have yet becomes a
// subscription. Nobody imports one by hand to start; Settings is for adding more.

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
		if !isValidVaultProvider(agent) {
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

// onDetectedSignIn keeps a sign-in a machine reported: as a new subscription named for
// its account (else for the machine it came from), or to revive the same subscription
// when it no longer works. A working subscription of the same name is left as it is: the
// hub refreshes its own tokens, and a second copy would only race it.
func (h *Hub) onDetectedSignIn(ctx context.Context, a autoHarvest, res protocol.CredentialHarvestResult) {
	if res.Error != "" || !providers.BundleSignedIn(res.Provider, res.Bundle) {
		h.logger.Debug("no sign-in to detect", "worker_id", a.workerID, "provider", res.Provider, "err", res.Error)
		return
	}
	name := detectedSubscriptionName(res.Provider, providers.BundleAccount(res.Provider, res.Bundle), a.machine)
	if p, err := h.store.GetCredentialProfile(ctx, name); err == nil && p.Status == store.CredStatusActive {
		return
	}
	if _, err := h.saveHarvestedCredential(ctx, name, res.Provider, res.AuthType, res.Bundle, res.ExpiresAt, res.RefreshSupported, 0); err != nil {
		h.logger.Warn("could not keep a detected subscription", "worker_id", a.workerID, "provider", res.Provider, "err", err)
		return
	}
	h.logger.Info("detected a subscription", "worker_id", a.workerID, "provider", res.Provider, "name", name)
	h.assignKeepersSoon()
}

// detectedSubscriptionName names a detected sign-in: "<agent> · <account>", or
// "<agent> · <machine>" when its files don't name the account.
func detectedSubscriptionName(provider, account, machine string) string {
	if account != "" {
		return provider + " · " + account
	}
	return provider + " · " + machine
}
