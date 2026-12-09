package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestPickCheapestModelAndEffort(t *testing.T) {
	t.Parallel()
	acct := protocol.AgentAccount{
		Agent:        "claude",
		DefaultModel: "claude-opus-4",
		Models: []protocol.AgentModel{
			{
				ID:            "claude-opus-4",
				DisplayName:   "Opus 4",
				DefaultEffort: "high",
				Efforts:       []protocol.AgentEffort{{ID: "low"}, {ID: "high"}},
			},
			{
				ID:            "claude-haiku-4-5",
				DisplayName:   "Haiku 4.5",
				DefaultEffort: "medium",
				Efforts:       []protocol.AgentEffort{{ID: "low"}, {ID: "medium"}},
			},
		},
	}
	model, effort := pickCheapestModelAndEffort(acct)
	if model != "claude-haiku-4-5" || effort != "low" {
		t.Fatalf("pickCheapestModelAndEffort = (%q, %q), want (claude-haiku-4-5, low)", model, effort)
	}

	acct2 := protocol.AgentAccount{
		Agent:        "gemini",
		DefaultModel: "gemini-2.5-pro",
		Models: []protocol.AgentModel{
			{ID: "gemini-2.5-pro", DisplayName: "Pro"},
			{ID: "gemini-2.5-flash-lite", DisplayName: "Flash Lite", Efforts: []protocol.AgentEffort{{ID: "minimal"}, {ID: "medium"}}},
		},
	}
	model2, effort2 := pickCheapestModelAndEffort(acct2)
	if model2 != "gemini-2.5-flash-lite" || effort2 != "minimal" {
		t.Fatalf("pickCheapestModelAndEffort(gemini) = (%q, %q), want (gemini-2.5-flash-lite, minimal)", model2, effort2)
	}

	// "mini" is a word of gpt-5-mini, not a part of gemini: with only Pro and Flash, Flash.
	acct3 := protocol.AgentAccount{
		Agent:        "gemini",
		DefaultModel: "gemini-2.5-pro",
		Models:       []protocol.AgentModel{{ID: "gemini-2.5-pro", DisplayName: "Pro"}, {ID: "gemini-2.5-flash", DisplayName: "Flash"}},
	}
	if model3, _ := pickCheapestModelAndEffort(acct3); model3 != "gemini-2.5-flash" {
		t.Fatalf("pickCheapestModelAndEffort(gemini pro/flash) = %q, want gemini-2.5-flash", model3)
	}
	acct4 := protocol.AgentAccount{Agent: "codex", Models: []protocol.AgentModel{{ID: "gpt-5"}, {ID: "gpt-5-mini"}}}
	if model4, _ := pickCheapestModelAndEffort(acct4); model4 != "gpt-5-mini" {
		t.Fatalf("pickCheapestModelAndEffort(codex) = %q, want gpt-5-mini", model4)
	}
}

func TestDiscoveryClassifyAIMultiRepoGroupingAndNoMutation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	facts, _ := json.Marshal(protocol.MachineFacts{
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/src/acme-api", RemoteURL: "https://github.com/acme/acme-api.git", SuggestedName: "acme-api", Summary: "Acme backend API"},
			{Path: "/src/acme-web", RemoteURL: "https://github.com/acme/acme-web.git", SuggestedName: "acme-web", Summary: "Acme web frontend"},
			{Path: "/src/notes", RemoteURL: "https://github.com/me/notes.git", SuggestedName: "Notes", Summary: "Personal markdown notes"},
		},
	})
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w1", Name: "box", HostGroup: "box", OS: "linux", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(facts), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Mock classifier groups acme-api + acme-web -> "Acme" and omits "notes" to verify
	// missed repos are preserved deterministically.
	cs.srv.discoveryClassifier = func(ctx context.Context, systemPrompt, userPrompt string) (string, string, string, error) {
		return "```json\n" + `{
			"groups": [
				{
					"project_name": "Acme",
					"repo_keys": ["github.com/acme/acme-api", "github.com/acme/acme-web"],
					"rationale": "Backend API and web frontend for Acme"
				}
			]
		}` + "\n```", "claude-haiku-4-5", "low", nil
	}

	code, raw := doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/classify", nil)
	if code != http.StatusOK {
		t.Fatalf("POST classify = %d: %s", code, raw)
	}
	var resp ProjectDiscoveryClassifyResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal classify: %v", err)
	}
	if resp.Mode != "ai" || resp.Model != "claude-haiku-4-5" || resp.Effort != "low" {
		t.Fatalf("unexpected classify metadata: %+v", resp)
	}
	if len(resp.Groups) != 2 {
		t.Fatalf("expected 2 groups (Acme + preserved Notes), got %+v", resp.Groups)
	}
	if resp.Groups[0].ProjectName != "Acme" || len(resp.Groups[0].Repos) != 2 || resp.Groups[0].Rationale == "" {
		t.Fatalf("first group = %+v, want Acme with 2 repos and rationale", resp.Groups[0])
	}
	if resp.Groups[1].ProjectName != "Notes" || len(resp.Groups[1].Repos) != 1 {
		t.Fatalf("second group = %+v, want preserved Notes", resp.Groups[1])
	}

	// Verify DB was NOT mutated (confirm-before-apply invariant).
	projects, err := cs.st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || !projects[0].IsDefault {
		t.Fatalf("classify must not create projects before confirmation, got %+v", projects)
	}
}

func TestDiscoveryClassifyGracefulFallback(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	facts, _ := json.Marshal(protocol.MachineFacts{
		Checkouts: []protocol.ReportedCheckout{
			{Path: "/src/alpha", RemoteURL: "https://github.com/org/alpha.git", SuggestedName: "Alpha"},
		},
	})
	_ = cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w1", Name: "box", HostGroup: "box", OS: "linux", Arch: "amd64",
		Status: store.WorkerOnline, FactsJSON: string(facts), LastSeenAt: now,
	})

	t.Run("no agent/model configured", func(t *testing.T) {
		cs.srv.discoveryClassifier = nil
		code, raw := doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/classify", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d: %s", code, raw)
		}
		var resp ProjectDiscoveryClassifyResponse
		_ = json.Unmarshal(raw, &resp)
		if resp.Mode != "deterministic" || resp.FallbackReason == "" || len(resp.Groups) != 1 || resp.Groups[0].ProjectName != "Alpha" {
			t.Fatalf("unexpected fallback response: %+v", resp)
		}
	})

	t.Run("classifier error falls back", func(t *testing.T) {
		cs.srv.discoveryClassifier = func(context.Context, string, string) (string, string, string, error) {
			return "", "haiku", "low", errors.New("timeout exceeded")
		}
		code, raw := doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/classify", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d: %s", code, raw)
		}
		var resp ProjectDiscoveryClassifyResponse
		_ = json.Unmarshal(raw, &resp)
		if resp.Mode != "deterministic" || len(resp.Groups) != 1 {
			t.Fatalf("expected deterministic fallback, got %+v", resp)
		}
	})

	t.Run("malformed JSON falls back", func(t *testing.T) {
		cs.srv.discoveryClassifier = func(context.Context, string, string) (string, string, string, error) {
			return "sorry, I cannot do that", "haiku", "low", nil
		}
		code, raw := doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/classify", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d: %s", code, raw)
		}
		var resp ProjectDiscoveryClassifyResponse
		_ = json.Unmarshal(raw, &resp)
		if resp.Mode != "deterministic" || len(resp.Groups) != 1 {
			t.Fatalf("expected deterministic fallback on bad JSON, got %+v", resp)
		}
	})
}

func TestDiscoveryDisambiguateSharedRepo(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Create two projects sharing one repo.
	p1 := store.Project{ID: ids.UUID(), SID: "pbill1", Name: "Billing", CreatedAt: now}
	p2 := store.Project{ID: ids.UUID(), SID: "pauth1", Name: "Auth", CreatedAt: now}
	if err := cs.st.CreateProject(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, p2); err != nil {
		t.Fatal(err)
	}
	shared := store.Repo{
		ID: ids.UUID(), SID: "rshrd1", ProjectIDs: []string{p1.ID, p2.ID},
		Name: "platform-lib", RemoteURL: "https://github.com/acme/platform-lib.git", CreatedAt: now,
	}
	if err := cs.st.CreateRepo(ctx, shared); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.LinkRepoToProject(ctx, p2.ID, shared.ID); err != nil {
		t.Fatal(err)
	}

	// 1. Mocked AI disambiguation selects Billing.
	cs.srv.discoveryClassifier = func(ctx context.Context, systemPrompt, userPrompt string) (string, string, string, error) {
		out, _ := json.Marshal(map[string]string{
			"project_id": p1.ID,
			"confidence": "high",
			"rationale":  "Branch and prompt mention invoice tax calculation",
		})
		return string(out), "claude-haiku-4-5", "low", nil
	}
	code, raw := doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/disambiguate", map[string]any{
		"repo_id": shared.ID,
		"branch":  "feat/invoice-tax",
		"prompt":  "Fix VAT rounding in invoice totals",
	})
	if code != http.StatusOK {
		t.Fatalf("POST disambiguate = %d: %s", code, raw)
	}
	var resp SharedRepoDisambiguateResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Mode != "ai" || resp.ProjectID != p1.ID || resp.ProjectName != "Billing" || resp.Confidence != "high" {
		t.Fatalf("unexpected disambiguate response: %+v", resp)
	}

	// 2. Error falls back cleanly without failing the HTTP call.
	cs.srv.discoveryClassifier = func(context.Context, string, string) (string, string, string, error) {
		return "", "claude-haiku-4-5", "low", errors.New("unavailable")
	}
	code, raw = doDiscoveryAPI(t, cs, http.MethodPost, "/api/projects/discovery/disambiguate", map[string]any{
		"remote_url": "github.com/acme/platform-lib",
		"prompt":     "Update logging",
	})
	if code != http.StatusOK {
		t.Fatalf("POST disambiguate fallback = %d: %s", code, raw)
	}
	var fallbackResp SharedRepoDisambiguateResponse
	if err := json.Unmarshal(raw, &fallbackResp); err != nil {
		t.Fatal(err)
	}
	if fallbackResp.Mode != "deterministic" || fallbackResp.ProjectID != "" || fallbackResp.FallbackReason == "" {
		t.Fatalf("expected clean fallback, got %+v", fallbackResp)
	}
}

// The classifier turn reads untrusted repo text, so it opens in the account's
// least-privileged approval mode, not its default.
func TestDiscoveryClassifierTurnOpensReadOnly(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	acct := claudeAccount("claude", true)
	acct.Approvals = []protocol.AgentApprovalMode{{ID: "default", Label: "Ask", Risk: 2}, {ID: "plan", Label: "Plan", Risk: 1}, {ID: "auto", Label: "Auto", Risk: 3}}
	acct.DefaultApproval = "auto"
	w := cs.connectAgentWorker(t, "worker-classify", "classify-box", acct)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _, _ = cs.h.runEphemeralClassifierTurn(ctx, "system", "untrusted repo text")
	}()
	open, err := protocol.DecodePayload[protocol.AgentChatOpen](w.expect(protocol.MsgAgentChatOpen, 5*time.Second))
	if err != nil || open.ApprovalMode != "plan" {
		t.Fatalf("the classifier opened with %+v (err %v)", open, err)
	}
	cancel()
	<-done
}
