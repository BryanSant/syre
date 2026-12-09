package subscription

import (
	"context"
	"encoding/json/v2"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// What an API-key account spent (SYR-BA6HV): pay-per-token accounts have no
// subscription windows, so the usage popover shows the cost their chats reported today
// and this month instead. Summed from the chats' usage events, cached for a few minutes.

const accountSpendTTL = 5 * time.Minute

// AccountSpend is an API-key account's cost so far.
type AccountSpend struct {
	TodayUSD float64   `json:"today_usd"`
	MonthUSD float64   `json:"month_usd"`
	AsOf     time.Time `json:"as_of"`
}

// spendCache is the accounts' spend as last summed, by account id.
type spendCache struct {
	mu sync.Mutex
	m  map[string]AccountSpend
}

// Spend sums the cost of the chats on accountID, on every machine, since the start of
// this month (and of today), in the hub's local time.
func (s *Service) Spend(ctx context.Context, accountID string) AccountSpend {
	key := accountID
	now := time.Now()
	s.spend.mu.Lock()
	if sp, ok := s.spend.m[key]; ok && now.Sub(sp.AsOf) < accountSpendTTL {
		s.spend.mu.Unlock()
		return sp
	}
	s.spend.mu.Unlock()

	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	out := AccountSpend{AsOf: now}
	var chats []store.ChatSession
	if ws, err := s.st.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			cs, _ := s.st.ListChatSessionsByWorker(ctx, w.ID)
			chats = append(chats, cs...)
		}
	}
	for _, cs := range chats {
		if cs.AccountID != accountID || cs.UpdatedAt.Before(monthStart) {
			continue
		}
		evs, err := s.st.ListChatEvents(ctx, cs.ID, 0, 5000)
		if err != nil {
			continue
		}
		for _, e := range evs {
			if e.Kind != protocol.EventUsage || e.CreatedAt.Before(monthStart) {
				continue
			}
			var ev protocol.AgentChatEvent
			if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) != nil || ev.Usage == nil {
				continue
			}
			out.MonthUSD += ev.Usage.CostUSD
			if !e.CreatedAt.Before(dayStart) {
				out.TodayUSD += ev.Usage.CostUSD
			}
		}
	}
	s.spend.mu.Lock()
	if s.spend.m == nil {
		s.spend.m = map[string]AccountSpend{}
	}
	s.spend.m[key] = out
	s.spend.mu.Unlock()
	return out
}
