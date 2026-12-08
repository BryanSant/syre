package controller

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

func connectMCPHTTP(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "settings-test", Version: "1.0"}, nil)
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token, base: http.DefaultTransport}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func getSettings(t *testing.T, baseURL, adminToken string) (settingsResponse, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/settings", nil)
	if adminToken != "" {
		req.Header.Set("Authorization", "Bearer "+adminToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings: %d %s", resp.StatusCode, raw)
	}
	var out settingsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, string(raw)
}

func TestMCPSettingsToolsRemovedAndRESTNeverLeaksKey(t *testing.T) {
	t.Parallel()
	_, ts := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = false
		c.RecoveryKey = "admin-tok"
		c.EnableMCPHTTP = true
		c.Orchestrator.APIKey = "sk-original-secret"
	})

	scoped := connectMCPHTTP(t, ts.URL, mintMCPCredential(t, ts.URL, "admin-tok"))
	for _, removed := range []string{"get_settings", "update_settings"} {
		res, err := scoped.CallTool(context.Background(), &mcp.CallToolParams{Name: removed})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("expected removed tool %q to fail on /mcp, got %+v", removed, res)
		}
	}

	// GET /api/settings never echoes the API key.
	got, raw := getSettings(t, ts.URL, "admin-tok")
	if !got.LLMAPIKeySet || strings.Contains(raw, "sk-original-secret") {
		t.Fatalf("GET /api/settings leaked or hid key state: %s", raw)
	}
}

func TestRESTSettingsValidation(t *testing.T) {
	t.Parallel()
	_, ts := newSecurityTestServer(t, nil)
	for _, body := range []string{
		`{"llm_provider":"antropic"}`,
		`{"llm_base_url":"not a url"}`,
		`{"llm_base_url":"file:///etc/passwd"}`,
	} {
		resp := doReq(t, http.MethodPut, ts.URL+"/api/settings", strings.NewReader(body),
			map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", body, resp.StatusCode)
		}
	}
	got, _ := getSettings(t, ts.URL, "")
	if got.LLMProvider != "openai" || got.LLMBaseURL != "" {
		t.Fatalf("rejected update must not change settings: %+v", got)
	}

	resp := doReq(t, http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"llm_provider":"gemini","llm_api_key":"g-secret"}`),
		map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid update: got %d", resp.StatusCode)
	}
	got, raw := getSettings(t, ts.URL, "")
	if got.LLMProvider != "gemini" || !got.LLMAPIKeySet || strings.Contains(raw, "g-secret") {
		t.Fatalf("unexpected settings after valid update: %s", raw)
	}
}

func TestInvalidSavedProviderFailsStartup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSettings(ctx, map[string]string{"llm_provider": "antropic", "llm_model": "m"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	if srv, err := NewServer(cfg, st, nil, "test"); err == nil {
		srv.Hub().Close()
		t.Fatal("NewServer accepted an unsupported saved provider")
	}
}

// TestCreateChatSessionDuringSettingsUpdate exercises the cfgMu read in
// handleCreateChatSession against concurrent writers (run with -race).
func TestCreateChatSessionDuringSettingsUpdate(t *testing.T) {
	t.Parallel()
	_, ts := newSecurityTestServer(t, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"llm_model":"m"}`))
			req.Header.Set("Content-Type", "application/json")
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		go func() {
			defer wg.Done()
			if resp, err := http.Post(ts.URL+"/api/chats", "application/json", strings.NewReader(`{}`)); err == nil {
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
}

func TestConfigProvidersMatchOrchestrator(t *testing.T) {
	t.Parallel()
	if !slices.Equal(config.SupportedProviders, orchestrator.SupportedProviders) {
		t.Fatalf("config.SupportedProviders %v != orchestrator.SupportedProviders %v", config.SupportedProviders, orchestrator.SupportedProviders)
	}
	for _, p := range append(slices.Clone(orchestrator.SupportedProviders), "", "OpenAI", "antropic") {
		if (config.ValidateProvider(p) == nil) != (orchestrator.ValidateProvider(p) == nil) {
			t.Errorf("provider %q: config and orchestrator validation disagree", p)
		}
	}
}

func TestEffectiveModelHasNoBuiltInDefault(t *testing.T) {
	t.Parallel()
	if got := effectiveModel(config.OrchestratorConfig{Provider: "anthropic"}); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := effectiveModel(config.OrchestratorConfig{Provider: "openai", Model: "x"}); got != "x" {
		t.Fatalf("got %q", got)
	}
}

// settingWrite is what one write of a fleet setting left behind: the stored value and
// the audit entries and fleet events recorded after it (attribution aside).
type settingWrite struct {
	Stored string
	Audits []string // action + meta
	Events []string // kind + action + meta
}

// captureSettingWrite runs write and returns the stored value of key and the audit
// entries and fleet events it recorded.
func captureSettingWrite(t *testing.T, cs *chatServer, key string, write func()) settingWrite {
	t.Helper()
	ctx := context.Background()
	prevAudit := int64(0)
	before, err := cs.st.ListAudit(ctx, store.AuditFilter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range before {
		prevAudit = max(prevAudit, a.ID)
	}
	prevEvent, err := cs.st.MaxFleetEventID(ctx)
	if err != nil {
		t.Fatal(err)
	}

	write()

	var out settingWrite
	saved, err := cs.st.GetAllSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out.Stored = saved[key]
	audits, err := cs.st.ListAudit(ctx, store.AuditFilter{AfterID: prevAudit, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range audits {
		out.Audits = append(out.Audits, a.Action+" "+a.MetaJSON)
	}
	slices.Sort(out.Audits)
	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{AfterID: prevEvent, Kind: store.EventKindAction, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		out.Events = append(out.Events, e.Kind+" "+e.Action+" "+e.MetaJSON)
	}
	slices.Sort(out.Events)
	return out
}

// Global Autopilot and the fleet routing policy each have one Hub writer: whichever
// surface writes them, the stored value, the audit entry and the fleet event are the same.
func TestFleetSettingWritersMatchAcrossSurfaces(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	mcpSrv := NewMCPServer(serverControlPlane{FleetService: cs.svc}, "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()
	sess, err := mcp.NewClient(&mcp.Implementation{Name: "settings-test", Version: "1.0"}, nil).Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	remote := NewRemoteFleetClient(cs.ts.URL, "")

	mustAPI := func(method, path string, body any) {
		t.Helper()
		if code, raw := cs.api(t, method, path, body); code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, path, code, raw)
		}
	}

	// Global Autopilot: REST settings, the MCP control tool and RemoteFleetClient.
	autopilotSurfaces := []struct {
		name  string
		write func()
	}{
		{"PUT /api/settings", func() { mustAPI(http.MethodPut, "/api/settings", map[string]any{"autopilot_global": true}) }},
		{"MCP control", func() {
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{
				Name:      "control",
				Arguments: map[string]any{"scope": "fleet", "action": "autopilot_play"},
			})
			if err != nil || res.IsError {
				t.Fatalf("MCP control autopilot_play: err=%v res=%+v", err, res)
			}
		}},
		{"RemoteFleetClient", func() {
			if _, err := remote.Autopilot(ctx, AutopilotInput{Action: "play"}); err != nil {
				t.Fatalf("RemoteFleetClient.Autopilot: %v", err)
			}
		}},
	}
	var want settingWrite
	for i, s := range autopilotSurfaces {
		if _, err := cs.h.SetGlobalAutopilot(ctx, false); err != nil {
			t.Fatal(err)
		}
		got := captureSettingWrite(t, cs, autopilotGlobalSetting, s.write)
		if i == 0 {
			want = got
			if got.Stored != "true" || len(got.Audits) != 1 || !strings.HasPrefix(got.Audits[0], AuditAutopilotPlay+" ") ||
				len(got.Events) != 1 || !strings.Contains(got.Events[0], " autopilot_global_play ") {
				t.Fatalf("%s: unexpected write %+v", s.name, got)
			}
			continue
		}
		if !slices.Equal(got.Audits, want.Audits) || !slices.Equal(got.Events, want.Events) || got.Stored != want.Stored {
			t.Fatalf("%s wrote %+v, %s wrote %+v", s.name, got, autopilotSurfaces[0].name, want)
		}
	}

	// Fleet routing policy: REST settings and the Autopilot policy endpoint.
	rp := map[string]any{"stages": map[string]any{
		" Implement ": []map[string]any{{"name": "primary", "pool": []map[string]any{{"agent": "claude", "model": "opus"}}}},
	}}
	routingSurfaces := []struct {
		name  string
		write func()
	}{
		{"PUT /api/settings", func() { mustAPI(http.MethodPut, "/api/settings", map[string]any{"routing_policy": rp}) }},
		{"PUT /api/autopilot/policy", func() { mustAPI(http.MethodPut, "/api/autopilot/policy", map[string]any{"routing_policy": rp}) }},
	}
	for i, s := range routingSurfaces {
		if err := cs.h.SetFleetRoutingPolicy(ctx, nil); err != nil {
			t.Fatal(err)
		}
		got := captureSettingWrite(t, cs, routingPolicySetting, s.write)
		if i == 0 {
			want = got
			if !strings.Contains(got.Stored, `"implement"`) ||
				!slices.Equal(got.Audits, []string{AuditSettingsUpdate + ` {"keys":["routing_policy"]}`}) ||
				!slices.Equal(got.Events, []string{store.EventKindAction + " " + fleetSettingAction + ` {"key":"routing_policy"}`}) {
				t.Fatalf("%s: unexpected write %+v", s.name, got)
			}
			continue
		}
		if !slices.Equal(got.Audits, want.Audits) || !slices.Equal(got.Events, want.Events) || got.Stored != want.Stored {
			t.Fatalf("%s wrote %+v, %s wrote %+v", s.name, got, routingSurfaces[0].name, want)
		}
	}
}
