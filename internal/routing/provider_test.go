package routing

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func account(id, agent string, state protocol.AuthState) protocol.AgentAccount {
	return protocol.AgentAccount{ID: id, Agent: agent, ChatSupported: true, Auth: protocol.AgentAuthStatus{State: state}}
}

func held(id string) store.Directive {
	return store.Directive{
		Kind: store.DirectiveProviderDisable, Target: id, Provenance: store.ProvenanceSystem,
		Params: store.DirectiveParams{Scope: store.DirectiveScopeAccount},
	}
}

// Work moves down the person's order: to another account of the same agent first (a
// conversation keeps its agent), then to the first signed-in account of another agent,
// never to one that is held, signed out or of a blocked agent.
func TestNextAccountFollowsThePersonsOrder(t *testing.T) {
	idx := ProviderIndex{
		Now:    time.Now(),
		Agents: map[string]store.Directive{"codex": {Kind: store.DirectiveProviderDisable, Target: "codex"}},
		Accounts: map[string]store.Directive{
			"claude-a": held("claude-a"),
			"grok-b":   held("grok-b"),
		},
		Reported: []protocol.AgentAccount{
			account("codex-a", "codex", protocol.AuthOK),
			account("grok-a", "grok", protocol.AuthLoggedOut),
			account("grok-b", "grok", protocol.AuthOK),
			account("agy-a", "agy", protocol.AuthOK),
			account("claude-a", "claude", protocol.AuthOK),
			account("claude-b", "claude", protocol.AuthUnknown),
			account("claude-c", "claude", protocol.AuthOK),
			account("muse-a", "muse", protocol.AuthOK),
		},
	}
	for _, c := range []struct {
		name, agent, skip string
		anyAgent          bool
		want              string
	}{
		{"a signed-in account of the same agent, before one not checked yet", "claude", "claude-a", true, "claude-c"},
		{"the same agent's not-checked account when no other is signed in", "claude", "claude-c", false, "claude-b"},
		{"another agent's first signed-in account, in order", "grok", "grok-b", true, "agy-a"},
		{"no other agent unless asked", "grok", "grok-b", false, ""},
		{"a blocked agent's account is passed over", "muse", "muse-a", true, "agy-a"},
	} {
		got, ok := idx.NextAccount(c.agent, c.skip, c.anyAgent)
		if got.ID != c.want || ok != (c.want != "") {
			t.Errorf("%s: got %q (%v), want %q", c.name, got.ID, ok, c.want)
		}
	}
}

// Unpinned work on a held account with no other account of its agent moves to the next
// agent in the order; pinned work waits for its agent.
func TestDecideProviderMovesToTheNextAgent(t *testing.T) {
	idx := ProviderIndex{
		Now:      time.Now(),
		Agents:   map[string]store.Directive{},
		Accounts: map[string]store.Directive{"claude-a": held("claude-a")},
		Reported: []protocol.AgentAccount{
			account("claude-a", "claude", protocol.AuthOK),
			account("grok-a", "grok", protocol.AuthOK),
		},
	}
	if d := DecideProvider(idx, "claude", "claude-a", false, nil); d.Agent != "grok" || d.AccountID != "grok-a" || d.Substitution == "" {
		t.Fatalf("unpinned: %+v", d)
	}
	if d := DecideProvider(idx, "claude", "claude-a", true, nil); !d.Wait || d.Agent != "claude" {
		t.Fatalf("pinned: %+v", d)
	}
}
