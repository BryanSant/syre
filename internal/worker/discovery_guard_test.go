package worker

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// A daemon that runs no agent CLI of the host (tests, the e2e suite) never reads the
// host's sign-ins, whatever the hub asks: they are the developer's.
func TestDiscoveryOffSharesNoHostSignIn(t *testing.T) {
	t.Setenv(DisableAgentDiscoveryEnv, "1")
	d := &Daemon{logger: discardLogger()}
	d.queues = newConnQueues()
	d.handleCredentialHarvestRequest(protocol.CredentialHarvestRequest{RequestID: "r1", Provider: "claude"})
	msg, ok := d.queues.popControl()
	if !ok {
		t.Fatal("no harvest result sent")
	}
	var env protocol.Envelope
	if err := json.Unmarshal(msg.data, &env); err != nil {
		t.Fatal(err)
	}
	res, err := protocol.DecodePayload[protocol.CredentialHarvestResult](env)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Found) != 0 || !strings.Contains(res.Error, DisableAgentDiscoveryEnv) {
		t.Fatalf("harvest result %+v: want a refusal and no bundle", res)
	}
}
