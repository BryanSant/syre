package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/registry"
)

// TestFleetUpdateCarriesDomainItems: the kinds the domains broadcast (browserUpdates)
// reach browsers with their item under the kind's own key, not as a bare kind: the web
// app applies each frame's item (a head's external CI, a source's poll, a push's state,
// a review round, an epic merge).
func TestFleetUpdateCarriesDomainItems(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	browser := th.dialBrowser(t)
	rec := func(id string) map[string]string { return map[string]string{"id": id} }
	for _, tc := range []struct {
		kind protocol.FleetKind
		item any
		want string
	}{
		{"deploy_head", deploy.Head{RepoID: "r-head", External: deploy.ExternalCheck{State: deploy.ExternalPending}}, `"repo_id":"r-head"`},
		{"alert_source", alert.AlertSource{ID: "a1", SID: "al-test", Kind: alert.KindAlertmanager}, `"sid":"al-test"`},
		{"registry_push", registry.ImagePush{ID: "p1", State: registry.PushFailed}, `"state":"failed"`},
		{"turn_snapshot", rec("rec-snap"), `"id":"rec-snap"`},
		{"review_round", rec("rec-round"), `"id":"rec-round"`},
		{"review_comment", rec("rec-comment"), `"id":"rec-comment"`},
		{"review_guide", rec("rec-guide"), `"id":"rec-guide"`},
		{"epic_merge", rec("rec-merge"), `"id":"rec-merge"`},
		{"epic_sync", rec("rec-sync"), `"id":"rec-sync"`},
		{"epic_final", rec("rec-final"), `"id":"rec-final"`},
	} {
		browserUpdates{h: th.h}.Broadcast(tc.kind, tc.item)
		expectWhere(t, browser, protocol.MsgFleetUpdate, 3*time.Second, func(env protocol.Envelope) bool {
			p, _ := protocol.DecodePayload[protocol.FleetUpdatePayload](env)
			body := string(env.Payload)
			return p.Kind == tc.kind && strings.Contains(body, `"`+string(tc.kind)+`":{`) && strings.Contains(body, tc.want)
		})
	}
}
