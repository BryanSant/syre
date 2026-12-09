package controller

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/agentupdate"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

// The Add Agent install: the hub asks the machine, relays its progress to browsers, and
// once the machine reports its new agent, the fleet records it and its sign-in is
// detected like one found at connect.
func TestAgentInstallFlow(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if th.h.secretBox == nil {
		t.Skip("no secret box")
	}
	ctx := context.Background()
	info := testWorkerInfo("w-i", "inst")
	info.Agents = []string{"claude"}
	fw := th.dialWorker(t, info, nil)
	harvest := fw.expect(protocol.MsgCredentialHarvestRequest, 5*time.Second)
	req, _ := protocol.DecodePayload[protocol.CredentialHarvestRequest](harvest)
	fw.send(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{RequestID: req.RequestID, Provider: req.Provider, Error: "not signed in"})
	br := th.dialBrowser(t)

	if err := th.h.agentUpdates.InstallAgent(ctx, "w-i", "cursor"); err == nil {
		t.Fatal("an agent Syre doesn't know was sent to install")
	}
	if err := th.h.agentUpdates.InstallAgent(ctx, "w-i", protocol.AgentCLICodex); err != nil {
		t.Fatal(err)
	}
	env := fw.expect(protocol.MsgWorkerAgentInstall, 5*time.Second)
	if r, _ := protocol.DecodePayload[protocol.WorkerAgentInstall](env); r.Agent != protocol.AgentCLICodex {
		t.Fatalf("asked to install %q", r.Agent)
	}

	fw.send(protocol.MsgWorkerAgentInstallStatus, protocol.WorkerAgentInstallStatus{Agent: protocol.AgentCLICodex, State: protocol.AgentInstallInstalled, Version: "0.50.0", Method: protocol.AgentUpdateInstaller})
	got, err := protocol.DecodePayload[agentupdate.AgentInstallStatus](br.expect(agentupdate.MsgAgentInstallStatus, 5*time.Second))
	if err != nil || got.WorkerID != "w-i" || got.State != protocol.AgentInstallInstalled || got.Version != "0.50.0" {
		t.Fatalf("browser got %+v (%v)", got, err)
	}

	// The machine's new agents: codex is recorded, and only its sign-in is asked for.
	fw.send(protocol.MsgWorkerAgents, protocol.WorkerAgents{Agents: []string{"claude", "codex"}})
	harvest = fw.expect(protocol.MsgCredentialHarvestRequest, 5*time.Second)
	req, _ = protocol.DecodePayload[protocol.CredentialHarvestRequest](harvest)
	if req.Provider != "codex" {
		t.Fatalf("asked for %s's sign-in", req.Provider)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"dev@example.com"}`))
	fw.send(protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{
		RequestID: req.RequestID, Provider: "codex",
		Found: []protocol.HarvestedCredential{{
			AuthType: protocol.SubscriptionAuthOAuthBundle,
			Bundle:   &protocol.CredentialBundle{Files: map[string][]byte{"auth.json": []byte(`{"tokens":{"id_token":"h.` + payload + `.s"}}`)}},
		}},
	})
	waitFor(t, 5*time.Second, "the codex subscription", func() bool {
		ps, _ := th.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
		return len(ps) == 1 && strings.HasPrefix(ps[0].Name, "codex · dev@example.com")
	})
	w, err := th.st.GetWorker(ctx, "w-i")
	if err != nil || !slices.Equal(w.Agents, []string{"claude", "codex"}) {
		t.Fatalf("worker agents %v (%v)", w.Agents, err)
	}
}

func TestAutoProvisionFleetAgents(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if th.h.secretBox == nil {
		t.Skip("no secret box")
	}
	ctx := context.Background()

	// Seed an active claude subscription and a disabled muse subscription.
	mustSeedSub := func(name, provider string, status protocol.SubscriptionStatus) {
		t.Helper()
		id := store.NewSubscriptionID()
		sealed, err := th.h.subscriptions.SealCredentialBundle(id, &protocol.CredentialBundle{EnvVars: map[string]string{"KEY": "secret-1234567890"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := th.st.CreateSubscription(ctx, store.Subscription{
			ID:                 id,
			Name:               name,
			Provider:           provider,
			AuthType:           protocol.SubscriptionAuthAPIKey,
			EncryptedPayload:   sealed,
			Status:             status,
			MaxConcurrentSlots: 2,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mustSeedSub("claude · personal", "claude", protocol.SubscriptionStatusActive)
	mustSeedSub("muse · off", "muse", protocol.SubscriptionStatusDisabled)

	// Worker A already has claude -> should NOT be asked to install claude or disabled muse.
	a := testWorkerInfo("w-a", "alpha")
	a.Agents = []string{"claude"}
	fwA := th.dialWorker(t, a, nil)

	// Worker B has only grok -> should automatically be asked to install claude (and not muse or grok).
	b := testWorkerInfo("w-b", "beta")
	b.Agents = []string{"grok"}
	fwB := th.dialWorker(t, b, nil)

	installB := fwB.expect(protocol.MsgWorkerAgentInstall, 5*time.Second)
	if r, _ := protocol.DecodePayload[protocol.WorkerAgentInstall](installB); r.Agent != protocol.AgentCLIClaude {
		t.Fatalf("worker B auto-install = %q, want claude", r.Agent)
	}
	if extra := fwA.drain(protocol.MsgWorkerAgentInstall, 150*time.Millisecond); len(extra) != 0 {
		t.Fatalf("worker A got unexpected auto-installs: %d", len(extra))
	}

	// Adding a new codex subscription auto-provisions codex on both workers, while NOT
	// re-requesting claude on worker B.
	if _, err := th.h.subscriptions.SaveHarvested(ctx, "codex · dev@example.com", "codex", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthAPIKey, Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"OPENAI_API_KEY": "sk-1234567890abcdef"}}}, 2, subscription.HarvestReplace); err != nil {
		t.Fatal(err)
	}
	installA := fwA.expect(protocol.MsgWorkerAgentInstall, 5*time.Second)
	if r, _ := protocol.DecodePayload[protocol.WorkerAgentInstall](installA); r.Agent != protocol.AgentCLICodex {
		t.Fatalf("worker A auto-install = %q, want codex", r.Agent)
	}
	installB2 := fwB.expect(protocol.MsgWorkerAgentInstall, 5*time.Second)
	if r, _ := protocol.DecodePayload[protocol.WorkerAgentInstall](installB2); r.Agent != protocol.AgentCLICodex {
		t.Fatalf("worker B second auto-install = %q, want codex", r.Agent)
	}
	if extra := fwB.drain(protocol.MsgWorkerAgentInstall, 150*time.Millisecond); len(extra) != 0 {
		t.Fatalf("worker B got duplicate auto-installs: %d", len(extra))
	}
}
