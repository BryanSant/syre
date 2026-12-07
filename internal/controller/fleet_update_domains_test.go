package controller

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// The snapshot, review and epic domains broadcast their records (browserUpdates); each
// kind reaches browsers with its record under its own key, which the web app reads.
func TestDomainFleetUpdatesCarryTheirRecord(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	browser := th.dialBrowser(t)
	for kind, key := range map[protocol.FleetKind]string{
		"turn_snapshot":  "turn_snapshot",
		"review_round":   "review_round",
		"review_comment": "review_comment",
		"review_guide":   "review_guide",
		"epic_merge":     "epic_merge",
		"epic_sync":      "epic_sync",
		"epic_final":     "epic_final",
	} {
		browserUpdates{h: th.h}.Broadcast(kind, map[string]string{"id": "rec-" + string(kind)})
		expectWhere(t, browser, protocol.MsgFleetUpdate, 3*time.Second, func(env protocol.Envelope) bool {
			var p map[string]jsontext.Value
			if err := json.Unmarshal(env.Payload, &p); err != nil {
				return false
			}
			var rec struct {
				ID string `json:"id"`
			}
			return string(p["kind"]) == `"`+string(kind)+`"` && json.Unmarshal(p[key], &rec) == nil && rec.ID == "rec-"+string(kind)
		})
	}
}
