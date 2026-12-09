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

func TestSyreMCPBridgesHubWithMCPCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hubCfg := config.DefaultControllerConfig()
	// The hub keeps signals.db next to its database: both in a temp dir, not the cwd.
	hubCfg.DBPath = filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlite.Open(ctx, hubCfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hubCfg.RecoveryKey = "admin-tok"
	srv, err := controller.NewServer(hubCfg, st, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	tok, hash, err := auth.NewDeviceSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateDevice(ctx, store.Device{
		Name:       "syre-mcp-client",
		Kind:       store.DeviceKindMCP,
		SecretHash: hash,
		CreatedAt:  now,
		CreatedBy:  "local",
		LastUsedAt: now,
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	cfg := mcpBridgeConfig(hubTarget{URL: ts.URL, Token: tok})
	if cfg.URL != ts.URL+"/mcp" {
		t.Fatalf("cfg.URL = %q, want %q", cfg.URL, ts.URL+"/mcp")
	}
	serverT, clientT := mcp.NewInMemoryTransports()
	go func() { _ = mcpbridge.Run(ctx, cfg, serverT) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-cli-mcp", Version: "1"}, nil)
	sess, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("connect syre mcp bridge: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "fleet_status"}); err != nil {
		t.Fatalf("CallTool(fleet_status): %v", err)
	}
	pulse, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI})
	if err != nil || len(pulse.Contents) == 0 || !strings.HasPrefix(pulse.Contents[0].Text, "[SYRE PULSE |") {
		t.Fatalf("ReadResource(syre://pulse) = %+v, %v", pulse, err)
	}
}
