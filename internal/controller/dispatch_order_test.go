package controller

import (
	"errors"
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// TestHubPartLinkHookOrder pins the order the hub parts' link hooks run in, which is the
// order NewHub calls the parts' init. A linked machine's syred version is recorded
// (update) before the subscriptions it keeps start over and the agents it lacks are
// installed; on a disconnect, its sign-ins and kept subscriptions end before its install
// attempts and pending adoptions. Every hub part's hook runs before any domain's.
func TestHubPartLinkHookOrder(t *testing.T) {
	th := newTestHub(t)
	var linked, current, disconnected, owners []hubPart
	sawDomain := false
	for _, kw := range th.h.dispatch.watching() {
		if kw.owner == "" {
			sawDomain = true
			continue
		}
		if sawDomain {
			t.Fatalf("hub part %q registers its link hooks after a domain", kw.owner)
		}
		owners = append(owners, kw.owner)
		if kw.w.Linked != nil {
			linked = append(linked, kw.owner)
		}
		if kw.w.Current != nil {
			current = append(current, kw.owner)
		}
		if kw.w.Disconnected != nil {
			disconnected = append(disconnected, kw.owner)
		}
	}
	if !sawDomain {
		t.Fatal("no domain registered link hooks: the test hub no longer composes the domains")
	}
	for _, c := range []struct {
		what      string
		got, want []hubPart
	}{
		{"parts", owners, []hubPart{partUpdate, partSubscription, partAgentUpdate, partObserved}},
		{"linked", linked, []hubPart{partUpdate, partSubscription, partAgentUpdate}},
		{"current", current, []hubPart{partUpdate}},
		{"disconnected", disconnected, []hubPart{partSubscription, partAgentUpdate, partObserved}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s hooks run in the order %q, want %q", c.what, c.got, c.want)
		}
	}
}

// TestFleetDispatcherLinks checks the dispatcher's fleet.Links against a machine that is
// not linked: it is not Linked, a Request fails as RequestWorker does, and its Label is
// its id.
func TestFleetDispatcherLinks(t *testing.T) {
	th := newTestHub(t)
	var links fleet.Links = th.h.dispatch
	if links.Linked("m-gone") {
		t.Fatal("an unknown machine is linked")
	}
	if _, err := links.Request(t.Context(), "m-gone", protocol.MsgGitInspect, nil); !errors.Is(err, errWorkerNotConnected) {
		t.Fatalf("Request to an unlinked machine = %v, want errWorkerNotConnected", err)
	}
	if got := links.Label(t.Context(), "m-gone"); got != "m-gone" {
		t.Fatalf("Label = %q, want the id", got)
	}
}
