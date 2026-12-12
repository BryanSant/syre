package subscription

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// fakeBrowser records the sign-in events a browser connection is sent.
type fakeBrowser struct {
	mu     sync.Mutex
	events []protocol.AgentLoginEvent
}

func (b *fakeBrowser) Send(msgType string, payload any) {
	if msgType != protocol.MsgAgentLoginEvent {
		return
	}
	ev, ok := payload.(protocol.AgentLoginEvent)
	if !ok {
		return
	}
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
}

func (b *fakeBrowser) got() []protocol.AgentLoginEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]protocol.AgentLoginEvent(nil), b.events...)
}

// signingIn records a sign-in of browser b on machine w-a for subscription claude-mine
// of provider, as startLogin does.
func signingIn(r *rig, b Browser, provider string) {
	r.s.mu.Lock()
	r.s.logins["login-1"] = &login{loginID: "login-1", machine: "w-a", provider: provider, subscriptionName: "claude-mine", browser: b}
	r.s.mu.Unlock()
}

func shipHarvest(t *testing.T, r *rig) {
	t.Helper()
	r.fleet.Deliver(t, "w-a", protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
		LoginID: "login-1", Provider: "claude",
		Found: []protocol.HarvestedCredential{{AuthType: protocol.SubscriptionAuthAPIKey,
			Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-mine-0000000000"}}}},
	})
}

func sendDone(t *testing.T, r *rig) {
	t.Helper()
	r.fleet.Deliver(t, "w-a", protocol.MsgAgentLoginEvent, protocol.AgentLoginEvent{LoginID: "login-1", Kind: protocol.LoginEventDone})
}

// onlyEvent is the one event b was sent, of kind want.
func onlyEvent(t *testing.T, b *fakeBrowser, want protocol.LoginEventKind) protocol.AgentLoginEvent {
	t.Helper()
	got := b.got()
	if len(got) != 1 || got[0].Kind != want {
		t.Fatalf("browser got %+v, want one %s event", got, want)
	}
	return got[0]
}

func loginGone(t *testing.T, r *rig) {
	t.Helper()
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if _, ok := r.s.logins["login-1"]; ok {
		t.Fatal("the finished sign-in is still recorded")
	}
}

// Done that arrives before the harvest is held until the credential is saved.
func TestLoginDoneWaitsForTheHarvest(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	b := &fakeBrowser{}
	signingIn(r, b, "claude")

	sendDone(t, r)
	if got := b.got(); len(got) != 0 {
		t.Fatalf("done reached the browser before the harvest was saved: %+v", got)
	}
	shipHarvest(t, r)
	if _, err := r.st.GetSubscription(context.Background(), "claude-mine"); err != nil {
		t.Fatalf("claude-mine was not saved: %v", err)
	}
	if ev := onlyEvent(t, b, protocol.LoginEventDone); ev.WorkerID != "w-a" {
		t.Fatalf("done names machine %q, want w-a", ev.WorkerID)
	}
	loginGone(t, r)
}

// Done that arrives after the harvest is saved is relayed at once.
func TestLoginDoneAfterTheHarvestIsRelayed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	b := &fakeBrowser{}
	signingIn(r, b, "claude")

	shipHarvest(t, r)
	if got := b.got(); len(got) != 0 {
		t.Fatalf("the harvest alone told the browser %+v", got)
	}
	sendDone(t, r)
	onlyEvent(t, b, protocol.LoginEventDone)
	loginGone(t, r)
}

// The harvest and done handled at once still end in one done.
func TestLoginDoneAndHarvestConcurrently(t *testing.T) {
	t.Parallel()
	for range 20 {
		r := newRig(t)
		b := &fakeBrowser{}
		signingIn(r, b, "claude")
		var wg sync.WaitGroup
		wg.Go(func() { shipHarvest(t, r) })
		wg.Go(func() { sendDone(t, r) })
		wg.Wait()
		onlyEvent(t, b, protocol.LoginEventDone)
		loginGone(t, r)
	}
}

// A harvest that failed on the machine, or that the hub could not save, turns done into
// an error that says the sign-in was not saved.
func TestLoginHarvestFailureIsAnError(t *testing.T) {
	t.Parallel()
	t.Run("harvest error", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		b := &fakeBrowser{}
		signingIn(r, b, "claude")
		sendDone(t, r)
		r.fleet.Deliver(t, "w-a", protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{LoginID: "login-1", Provider: "claude", Error: "no credentials in stage"})
		ev := onlyEvent(t, b, protocol.LoginEventError)
		if !strings.HasPrefix(ev.Message, "Signed in, but Syre couldn't save the new sign-in: ") || !strings.Contains(ev.Message, "no credentials in stage") {
			t.Fatalf("message %q", ev.Message)
		}
		loginGone(t, r)
	})
	t.Run("save error", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		b := &fakeBrowser{}
		signingIn(r, b, "no-such-agent") // SaveHarvested refuses the provider
		shipHarvest(t, r)
		sendDone(t, r)
		ev := onlyEvent(t, b, protocol.LoginEventError)
		if !strings.Contains(ev.Message, "couldn't save the new sign-in: unsupported provider") {
			t.Fatalf("message %q", ev.Message)
		}
		loginGone(t, r)
	})
}

// Done whose harvest never comes ends in an error after the bounded wait, not a hang.
func TestLoginDoneWithoutHarvestFails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.s.harvestWait = 20 * time.Millisecond
	b := &fakeBrowser{}
	signingIn(r, b, "claude")

	sendDone(t, r)
	deadline := time.Now().Add(5 * time.Second)
	for len(b.got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ev := onlyEvent(t, b, protocol.LoginEventError)
	if !strings.Contains(ev.Message, "the machine never sent it") {
		t.Fatalf("message %q", ev.Message)
	}
	loginGone(t, r)
}

// A held done dies with its browser or machine: the browser that left is told nothing
// more, and a machine that left fails the sign-in once.
func TestLoginHeldDoneCleanup(t *testing.T) {
	t.Parallel()
	t.Run("browser gone", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.s.harvestWait = 20 * time.Millisecond
		b := &fakeBrowser{}
		signingIn(r, b, "claude")
		sendDone(t, r)
		r.s.BrowserGone(b)
		shipHarvest(t, r)
		time.Sleep(60 * time.Millisecond)
		if got := b.got(); len(got) != 0 {
			t.Fatalf("a gone browser was sent %+v", got)
		}
		loginGone(t, r)
	})
	t.Run("machine gone", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.s.harvestWait = 20 * time.Millisecond
		b := &fakeBrowser{}
		signingIn(r, b, "claude")
		sendDone(t, r)
		r.s.Disconnected(context.Background(), "w-a")
		time.Sleep(60 * time.Millisecond)
		if ev := onlyEvent(t, b, protocol.LoginEventError); ev.Message != "worker disconnected" {
			t.Fatalf("message %q", ev.Message)
		}
		loginGone(t, r)
	})
}
