package main

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveMCPBridge(t *testing.T) {
	cfg := config.WorkerConfig{ControllerURL: "wss://hub.example/ws/worker", Credential: "smc_machine"}

	base, tok := resolveMCPBridge(cfg, nil, nil, envMap(nil))
	if base != "https://hub.example" || tok != "" {
		t.Fatalf("defaults: base=%q tok=%q (the machine credential must never be used)", base, tok)
	}
	base, tok = resolveMCPBridge(cfg, nil, nil, envMap(map[string]string{"SYRE_URL": "http://other:1", "SYRE_TOKEN": "adm"}))
	if base != "http://other:1" || tok != "adm" {
		t.Fatalf("env: base=%q tok=%q", base, tok)
	}
	u, f := "http://flag:2/", "flagtok"
	base, tok = resolveMCPBridge(cfg, &u, &f, envMap(map[string]string{"SYRE_URL": "http://other:1", "SYRE_TOKEN": "adm"}))
	if base != "http://flag:2" || tok != "flagtok" {
		t.Fatalf("flags: base=%q tok=%q", base, tok)
	}
}

// syred mcp against an auth-enabled hub: a machine credential is not an /api credential.
func TestMCPBridgeAgainstAuthEnabledHub(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hubCfg := config.DefaultControllerConfig()
	// The hub keeps signals.db next to its database: in a temp dir, not the cwd.
	hubCfg.DBPath = filepath.Join(t.TempDir(), "syre.db")
	hubCfg.RecoveryKey = "admin-tok"
	srv, err := controller.NewServer(hubCfg, st, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	workerCfg := config.WorkerConfig{ControllerURL: "ws" + ts.URL[len("http"):] + "/ws/worker", Credential: "smc_machine"}

	base, tok := resolveMCPBridge(workerCfg, nil, nil, envMap(map[string]string{"SYRE_TOKEN": "admin-tok"}))
	if _, err := controller.NewRemoteFleetClient(base, tok).FleetStatus(ctx); err != nil {
		t.Fatalf("FleetStatus with the credential from SYRE_TOKEN failed: %v", err)
	}

	// A machine credential is rejected by /api, which is why it is never used.
	if _, err := controller.NewRemoteFleetClient(base, workerCfg.Credential).FleetStatus(ctx); err == nil {
		t.Fatal("expected the machine credential to be rejected by /api")
	}
	// Without any admin token the bridge does not silently fall back to the credential.
	if _, tok := resolveMCPBridge(workerCfg, nil, nil, envMap(nil)); tok != "" {
		t.Fatalf("expected no token, got %q", tok)
	}
}

func TestDaemonMCPBridgeFleetAndIssuesWithMCPCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hubCfg := config.DefaultControllerConfig()
	// The hub keeps signals.db next to its database: in a temp dir, not the cwd.
	hubCfg.DBPath = filepath.Join(t.TempDir(), "syre.db")
	hubCfg.RecoveryKey = "admin-tok"
	srv, err := controller.NewServer(hubCfg, st, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	// Mint an MCP-only device credential (rejected on /api/*, accepted on /mcp and /mcp/issues).
	tok, hash, err := auth.NewDeviceSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateDevice(ctx, store.Device{
		Name:       "mcp-client",
		Kind:       store.DeviceKindMCP,
		SecretHash: hash,
		CreatedAt:  now,
		CreatedBy:  "local",
		LastUsedAt: now,
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Fleet mode bridges to /mcp and works with an MCP-only credential.
	fleetCfg, err := daemonMCPBridgeConfig(ts.URL, tok, "fleet", "")
	if err != nil {
		t.Fatalf("daemonMCPBridgeConfig(fleet): %v", err)
	}
	if !strings.HasSuffix(fleetCfg.URL, "/mcp") {
		t.Fatalf("fleet URL = %q, want suffix /mcp", fleetCfg.URL)
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	go func() { _ = mcpbridge.Run(ctx, fleetCfg, serverT) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, nil)
	sess, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect fleet bridge: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "fleet_status"}); err != nil {
		t.Fatalf("CallTool(fleet_status) with MCP credential: %v", err)
	}
	pulse, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI})
	if err != nil || len(pulse.Contents) == 0 || !strings.HasPrefix(pulse.Contents[0].Text, "[SYRE PULSE |") {
		t.Fatalf("ReadResource(syre://pulse) = %+v, %v", pulse, err)
	}

	// Issues mode bridges to /mcp/issues with X-Syre-Actor.
	issueCfg, err := daemonMCPBridgeConfig(ts.URL, tok, "issues", "agent/test")
	if err != nil {
		t.Fatalf("daemonMCPBridgeConfig(issues): %v", err)
	}
	if !strings.HasSuffix(issueCfg.URL, "/mcp/issues") || issueCfg.Headers["X-Syre-Actor"] != "agent/test" {
		t.Fatalf("unexpected issues config: %+v", issueCfg)
	}
	if _, err := daemonMCPBridgeConfig(ts.URL, tok, "bogus", ""); err == nil {
		t.Fatal("expected error for unknown mode")
	}
}
