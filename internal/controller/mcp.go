package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *FleetService) SaveMemory(ctx context.Context, scope, key, summary string) error {
	return s.store.UpsertMemory(ctx, store.MemoryEntry{Scope: scope, Key: key, Summary: summary})
}

func (s *FleetService) RecallMemory(ctx context.Context, scope string, limit int) ([]store.MemoryEntry, error) {
	return s.store.ListMemory(ctx, scope, limit)
}

type askOrchestratorInput struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"Optional Orchestrator session ID"`
	Prompt    string `json:"prompt" jsonschema:"Question or instruction for Syre Orchestrator"`
}

func jsonToolResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.Marshal(v, protocol.JSONOptions)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}, v, nil
}

// NewMCPServer constructs the external /mcp (and stdio) MCP server exposing Syre's
// consolidated fleet tool surface. Undoing a user's action (resume/undrain) is refused
// on /mcp and must be done in the UI or confirmed in an Orchestrator chat.
func NewMCPServer(backend fleetapi.FleetBackend, version string, orch ...*orchestrator.Service) *mcp.Server {
	return NewMCPServerWithProfile(backend, version, fleetapi.SurfaceProfile{}, orch...)
}

// NewMCPServerWithProfile constructs an external MCP server shaped by profile.
func NewMCPServerWithProfile(backend fleetapi.FleetBackend, version string, profile fleetapi.SurfaceProfile, orch ...*orchestrator.Service) *mcp.Server {
	var orchSvc *orchestrator.Service
	if len(orch) > 0 {
		orchSvc = orch[0]
	}
	srv := newMCPServerWithProfile(backend, version, orchSvc, nil, profile)
	if pb, ok := backend.(fleetapi.PulseBackend); ok {
		pb.RegisterPulseMCPServer(srv)
	}
	return srv
}

// newMCPServerWithProfile builds the consolidated fleet tool server. confirm is nil for
// external /mcp (refuses resume/undrain) and set to chatConfirm for Orchestrator chats.
func newMCPServerWithProfile(backend fleetapi.FleetBackend, version string, orchSvc *orchestrator.Service, confirm fleetapi.ConfirmFunc, profile fleetapi.SurfaceProfile) *mcp.Server {
	if version == "" {
		version = "1.0.0"
	}

	var opts *mcp.ServerOptions
	if _, ok := backend.(fleetapi.PulseBackend); ok {
		opts = &mcp.ServerOptions{
			SubscribeHandler:   func(context.Context, *mcp.SubscribeRequest) error { return nil },
			UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
		}
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "syre",
		Version: version,
	}, opts)

	if pb, ok := backend.(fleetapi.PulseBackend); ok {
		srv.AddResource(&mcp.Resource{
			URI:         fleetapi.PulseResourceURI,
			Name:        "pulse",
			Title:       "Board pulse",
			Description: "Latest compact Syre board pulse (fleet status, board counts, and actionable triggers).",
			MIMEType:    "text/plain",
		}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			text, err := pb.LatestPulse(ctx)
			if err != nil {
				return nil, err
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{
					URI:      req.Params.URI,
					MIMEType: "text/plain",
					Text:     text,
				}},
			}, nil
		})
	}

	if sb, ok := backend.(fleetapi.SurfaceBackend); ok {
		registerSurfaceTools(srv, sb, confirm)
	}

	if pb, ok := backend.(fleetapi.PolicyBackend); ok && !profile.DisableSetPolicy {
		registerSetPolicyTool(srv, pb)
	}

	// Orchestrator chats (confirm set) get a request_override tied to the chat
	// (addChatControlTools); the external /mcp files requests with no chat.
	if ob, ok := backend.(fleetapi.OverrideBackend); ok && confirm == nil {
		registerRequestOverrideTool(srv, ob)
	}

	if ib, ok := backend.(fleetapi.InspectBackend); ok {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "inspect",
			Description: inspectToolDescription,
			InputSchema: inspectSchema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in fleetapi.InspectRequest) (*mcp.CallToolResult, any, error) {
			res, err := ib.Inspect(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(res)
		})
	}

	if orchSvc != nil {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "ask_orchestrator",
			Description: "Invoke or query Syre Orchestrator programmatically and return its concise response.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in askOrchestratorInput) (*mcp.CallToolResult, any, error) {
			sid := strings.TrimSpace(in.SessionID)
			if sid == "" {
				sid = "mcp-orchestrator"
			}
			var buf strings.Builder
			err := orchSvc.HandleUserMessage(ctx, sid, in.Prompt, orchestrator.StreamCallbacks{
				OnDelta: func(_, d string) { buf.WriteString(d) },
			})
			if err != nil {
				return nil, nil, err
			}
			return jsonToolResult(map[string]any{"session_id": sid, "response": buf.String()})
		})
	}

	return srv
}

// NewMCPHTTPHandler wraps NewMCPServer in the official StreamableHTTPHandler.
func NewMCPHTTPHandler(backend fleetapi.FleetBackend, version string, orch ...*orchestrator.Service) http.Handler {
	srv := NewMCPServer(backend, version, orch...)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, nil)
}

// RunMCPStdio runs the MCP server over stdio until EOF or context cancellation.
func RunMCPStdio(ctx context.Context, backend fleetapi.FleetBackend, version string, orch ...*orchestrator.Service) error {
	srv := NewMCPServer(backend, version, orch...)
	return srv.Run(ctx, &mcp.StdioTransport{})
}
