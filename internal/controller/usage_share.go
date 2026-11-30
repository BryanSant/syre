package controller

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// One subscription is often signed in on several machines (a laptop and a few build
// boxes). Each machine polls its own accounts' usage on its own random schedule; when
// one reads fresh numbers, the hub passes them to every other machine signed in to the
// same subscription (SYR-SJ418). They take them as a rider, which pushes their own poll
// out, so in practice whichever machine is due first polls for all of them, and every
// machine shows the same numbers.

// usageShareFresh is how much older than an account's newest window another window may
// be and still count as part of the same reading.
const usageShareFresh = 2 * time.Minute

// usageShares remembers, per subscription, the newest reading already passed on, so a
// reading echoed back in the receivers' own reports isn't passed on again.
type usageShares struct {
	mu   sync.Mutex
	sent map[string]time.Time
}

// claim reports whether a reading of key observed at obs is newer than the last one
// passed on, and records it.
func (s *usageShares) claim(key string, obs time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent == nil {
		s.sent = map[string]time.Time{}
	}
	if !obs.After(s.sent[key]) {
		return false
	}
	s.sent[key] = obs
	return true
}

// usageShareKey names the subscription an account is signed in to: its agent, plan and
// email. "" for accounts that can't be matched safely (not signed in, no email, an API
// key, whose usage is per key).
func usageShareKey(a protocol.AgentAccount) string {
	email := strings.ToLower(strings.TrimSpace(a.Auth.Email))
	if a.Auth.State != protocol.AuthOK || email == "" || a.Auth.Method == "api_key" {
		return ""
	}
	return a.Agent + "\x00" + strings.ToLower(strings.TrimSpace(a.Plan)) + "\x00" + email
}

// newestReading returns the time of an account's newest usage window, and the windows
// read within usageShareFresh of it (the reading itself, not older carried windows).
func newestReading(a protocol.AgentAccount) (time.Time, []protocol.AgentRateLimit) {
	var newest time.Time
	for _, u := range a.Usage {
		if u.ObservedAt != nil && u.ObservedAt.After(newest) {
			newest = *u.ObservedAt
		}
	}
	if newest.IsZero() {
		return newest, nil
	}
	var out []protocol.AgentRateLimit
	for _, u := range a.Usage {
		if u.ObservedAt != nil && newest.Sub(*u.ObservedAt) <= usageShareFresh {
			out = append(out, u)
		}
	}
	return newest, out
}

// shareUsage passes the fresh readings in a worker's capabilities report to the other
// connected workers signed in to the same subscriptions.
func (h *Hub) shareUsage(ctx context.Context, from string, accounts []protocol.AgentAccount) {
	type reading struct {
		at    time.Time
		usage []protocol.AgentRateLimit
	}
	fresh := map[string]reading{}
	for _, a := range accounts {
		key := usageShareKey(a)
		if key == "" {
			continue
		}
		at, usage := newestReading(a)
		if len(usage) == 0 || !h.usageShare.claim(key, at) {
			continue
		}
		fresh[key] = reading{at: at, usage: usage}
	}
	if len(fresh) == 0 {
		return
	}
	recs, err := h.store.ListAgentAccounts(ctx, "")
	if err != nil {
		return
	}
	for _, rec := range recs {
		if rec.WorkerID == from {
			continue
		}
		a, ok := decodeAccount(rec)
		if !ok {
			continue
		}
		r, ok := fresh[usageShareKey(a)]
		if !ok {
			continue
		}
		if at, _ := newestReading(a); !r.at.After(at) {
			continue // that machine's own reading is as new
		}
		h.sendWorkerJSONTo(rec.WorkerID, protocol.MsgAgentUsageShared, protocol.AgentUsageShared{
			AccountID: a.ID, Usage: r.usage, FromWorker: from,
		})
	}
}
