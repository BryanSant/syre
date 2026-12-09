package controller

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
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

	if err := th.h.InstallAgent(ctx, "w-i", "cursor"); err == nil {
		t.Fatal("an agent Syre doesn't know was sent to install")
	}
	if err := th.h.InstallAgent(ctx, "w-i", protocol.AgentCLICodex); err != nil {
		t.Fatal(err)
	}
	env := fw.expect(protocol.MsgWorkerAgentInstall, 5*time.Second)
	if r, _ := protocol.DecodePayload[protocol.WorkerAgentInstall](env); r.Agent != protocol.AgentCLICodex {
		t.Fatalf("asked to install %q", r.Agent)
	}

	fw.send(protocol.MsgWorkerAgentInstallStatus, protocol.WorkerAgentInstallStatus{Agent: protocol.AgentCLICodex, State: protocol.AgentInstallInstalled, Version: "0.50.0", Method: protocol.AgentUpdateInstaller})
	got, err := protocol.DecodePayload[AgentInstallStatus](br.expect(MsgAgentInstallStatus, 5*time.Second))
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
		RequestID: req.RequestID, Provider: "codex", AuthType: "oauth_bundle",
		Bundle: &protocol.CredentialBundle{Files: map[string][]byte{"auth.json": []byte(`{"tokens":{"id_token":"h.` + payload + `.s"}}`)}},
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
