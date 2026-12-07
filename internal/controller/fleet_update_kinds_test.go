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

// TestFleetUpdateCarriesDomainItems: the kinds the deploy, alert and registry domains
// broadcast reach browsers with their item, not as a bare kind (the web app applies each
// frame's item: a head's external CI, a source's poll, a push's state).
func TestFleetUpdateCarriesDomainItems(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	browser := th.dialBrowser(t)
	for _, tc := range []struct {
		kind         protocol.FleetKind
		member, want string
		item         any
	}{
		{"deploy_head", "deploy_head", `"repo_id":"r-head"`, deploy.Head{RepoID: "r-head", External: deploy.ExternalCheck{State: deploy.ExternalPending}}},
		{"alert_source", "alert_source", `"sid":"al-test"`, alert.AlertSource{ID: "a1", SID: "al-test", Kind: alert.KindAlertmanager}},
		{"registry_push", "registry_push", `"state":"failed"`, registry.ImagePush{ID: "p1", State: registry.PushFailed}},
	} {
		th.h.broadcastFleetUpdate(tc.kind, tc.item)
		expectWhere(t, browser, protocol.MsgFleetUpdate, 3*time.Second, func(env protocol.Envelope) bool {
			p, _ := protocol.DecodePayload[protocol.FleetUpdatePayload](env)
			body := string(env.Payload)
			return p.Kind == tc.kind && strings.Contains(body, `"`+tc.member+`":{`) && strings.Contains(body, tc.want)
		})
	}
}
