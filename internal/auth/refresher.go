package auth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

const (
	// DefaultRefreshInterval is how often the hub checks for expiring OAuth credentials
	// and expired cooldowns.
	DefaultRefreshInterval = 2 * time.Minute
	// DefaultRefreshWindow refreshes tokens expiring within 45 minutes so long-running
	// turns never race an imminent access-token expiry.
	DefaultRefreshWindow = 45 * time.Minute
	// DefaultExpiringAlertWindow warns about non-refreshable credentials expiring within 24h.
	DefaultExpiringAlertWindow = 24 * time.Hour
)

// Refresher owns the hub's single-threaded / per-profile-locked OAuth token refresh loop
// and cooldown expiration recovery so worker nodes never race on single-use refresh tokens.
type Refresher struct {
	store     store.Store
	box       *secrets.Box
	logger    *slog.Logger
	interval  time.Duration
	window    time.Duration
	now                func() time.Time
	onUpdated          func(ctx context.Context)
	onProfileRefreshed func(ctx context.Context, profileID string)
	onProfileExpired   func(ctx context.Context, profileID, provider, name, reason string)
	onProfileExpiring  func(ctx context.Context, profileID, provider, name string, expiresAt time.Time)

	// providerOverride allows tests to inject mock CredentialProvider implementations.
	providerOverride map[string]providers.CredentialProvider

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex
}

// RefresherOptions configures a Refresher.
type RefresherOptions struct {
	Store            store.Store
	Box              *secrets.Box
	Logger           *slog.Logger
	Interval         time.Duration
	Window           time.Duration
	Now                func() time.Time
	OnUpdated          func(ctx context.Context)
	OnProfileRefreshed func(ctx context.Context, profileID string)
	OnProfileExpired   func(ctx context.Context, profileID, provider, name, reason string)
	OnProfileExpiring  func(ctx context.Context, profileID, provider, name string, expiresAt time.Time)
	ProviderOverride   map[string]providers.CredentialProvider
}

// NewRefresher creates a Refresher.
func NewRefresher(opts RefresherOptions) *Refresher {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultRefreshInterval
	}
	if opts.Window <= 0 {
		opts.Window = DefaultRefreshWindow
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Refresher{
		store:            opts.Store,
		box:              opts.Box,
		logger:           opts.Logger,
		interval:         opts.Interval,
		window:           opts.Window,
		now:                opts.Now,
		onUpdated:          opts.OnUpdated,
		onProfileRefreshed: opts.OnProfileRefreshed,
		onProfileExpired:   opts.OnProfileExpired,
		onProfileExpiring:  opts.OnProfileExpiring,
		providerOverride:   opts.ProviderOverride,
		locks:            map[string]*sync.Mutex{},
	}
}

func (r *Refresher) profileLock(id string) *sync.Mutex {
	r.locksMu.Lock()
	defer r.locksMu.Unlock()
	mu, ok := r.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		r.locks[id] = mu
	}
	return mu
}

func (r *Refresher) providerFor(name string) (providers.CredentialProvider, bool) {
	if r.providerOverride != nil {
		if p, ok := r.providerOverride[name]; ok {
			return p, true
		}
	}
	return providers.Get(name)
}

// Run loops until ctx is canceled, executing Tick on each interval.
func (r *Refresher) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.Tick(ctx)
		}
	}
}

// Tick recovers any expired profile cooldowns and refreshes active OAuth profiles
// expiring within r.window.
func (r *Refresher) Tick(ctx context.Context) {
	if r == nil || r.store == nil || r.box == nil {
		return
	}
	now := r.now()
	changed := false
	if recovered, err := r.store.RecoverExpiredCredentialCooldowns(ctx, now); err == nil && recovered > 0 {
		changed = true
	}

	profiles, err := r.store.ListCredentialProfiles(ctx, store.CredentialProfileFilter{Status: store.CredStatusActive})
	if err != nil {
		r.logger.Warn("credential refresher: list profiles failed", "err", err)
		return
	}
	cutoff := now.Add(r.window)
	expiringCutoff := now.Add(DefaultExpiringAlertWindow)
	for _, p := range profiles {
		if p.ExpiresAt == nil {
			continue
		}
		if !p.RefreshSupported {
			if !p.ExpiresAt.After(expiringCutoff) && r.onProfileExpiring != nil {
				r.onProfileExpiring(ctx, p.ID, p.Provider, p.Name, *p.ExpiresAt)
			}
			continue
		}
		if p.ExpiresAt.After(cutoff) {
			continue
		}
		if updated, err := r.RefreshProfile(ctx, p.ID); err != nil {
			r.logger.Warn("credential refresh failed", "profile", p.Name, "provider", p.Provider, "err", err)
		} else if updated {
			changed = true
		}
	}
	if changed && r.onUpdated != nil {
		r.onUpdated(ctx)
	}
}

// RefreshProfile acquires the per-profile mutex, decrypts the bundle, calls the provider's
// Refresh method, and persists the rotated bundle (or marks the profile expired on auth
// failure). The write is applied to the row as it is then, not as it was read before the
// network call: a rename, a status change or a slot change made meanwhile is kept, and
// when the bundle itself was replaced meanwhile (a new login) the refresh result is
// dropped in favour of the new bundle.
func (r *Refresher) RefreshProfile(ctx context.Context, profileID string) (bool, error) {
	mu := r.profileLock(profileID)
	mu.Lock()
	defer mu.Unlock()

	p, err := r.store.GetCredentialProfile(ctx, profileID)
	if err != nil {
		return false, err
	}
	if !p.RefreshSupported || p.Status != store.CredStatusActive {
		return false, nil
	}
	prov, ok := r.providerFor(p.Provider)
	if !ok {
		return false, nil
	}
	rec := secrets.CredentialProfile(p.ID)
	pt, err := r.box.Open(rec, p.EncryptedPayload)
	if err != nil {
		return false, err
	}
	var bundle protocol.CredentialBundle
	if err := json.Unmarshal([]byte(pt), &bundle); err != nil {
		return false, err
	}

	// sameBundle reports whether the row still holds the bundle this refresh started from.
	read := p.EncryptedPayload
	sameBundle := func(cur *store.CredentialProfile) bool { return cur.EncryptedPayload == read }

	refreshed, newExp, err := prov.Refresh(ctx, &bundle)
	if errors.Is(err, providers.ErrUnsupported) {
		return false, nil
	}
	if err != nil {
		// If the vendor rejected the refresh token (400/401/403), mark expired so
		// the scheduler stops dispatching onto it until the user re-authenticates.
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "(400)") || strings.Contains(msg, "(401)") || strings.Contains(msg, "(403)") || strings.Contains(msg, "invalid_grant") {
			_, merr := store.MutateCredentialProfile(ctx, r.store, p.ID, func(cur *store.CredentialProfile) (bool, error) {
				if !sameBundle(cur) || cur.Status == store.CredStatusExpired {
					return false, nil
				}
				cur.Status = store.CredStatusExpired
				cur.CooldownReason = err.Error()
				cur.UpdatedAt = r.now()
				return true, nil
			})
			if merr == nil && r.onProfileExpired != nil {
				r.onProfileExpired(ctx, p.ID, p.Provider, p.Name, err.Error())
			}
			return merr == nil, err
		}
		return false, err
	}

	raw, err := json.Marshal(refreshed)
	if err != nil {
		return false, err
	}
	sealed, err := r.box.Seal(rec, string(raw))
	if err != nil {
		return false, err
	}
	changed := false
	_, err = store.MutateCredentialProfile(ctx, r.store, p.ID, func(cur *store.CredentialProfile) (bool, error) {
		if changed = sameBundle(cur); !changed {
			return false, nil
		}
		cur.EncryptedPayload = sealed
		if newExp != nil {
			cur.ExpiresAt = newExp
		}
		cur.UpdatedAt = r.now()
		return true, nil
	})
	if err != nil {
		return false, err
	}
	if changed && r.onProfileRefreshed != nil {
		r.onProfileRefreshed(ctx, p.ID)
	}
	return changed, nil
}
