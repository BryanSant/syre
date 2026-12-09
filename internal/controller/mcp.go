package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/audit"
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

// RemoteFleetClient implements FleetBackend over the syre REST API (for `syre mcp`, `syred mcp`, & CLI commands).
type RemoteFleetClient struct {
	BaseURL string
	Token   string
	Client  *http.Client
	// Source optionally labels this client ("cli" or "mcp") in the hub's audit
	// log via the X-Syre-Client header. Identity still comes from Token.
	Source string
	// UserAgent, when set, identifies this client (shown in Settings → Devices).
	UserAgent string
}

func NewRemoteFleetClient(baseURL, token string) *RemoteFleetClient {
	return &RemoteFleetClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		Client:  &http.Client{},
	}
}

// APIError is a non-2xx response from the syre REST API.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	// Message is the server's {"error": ...} text, or the raw body if it was not JSON.
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("syre API %s %s failed (HTTP %d): %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// DoJSON sends a JSON request to the hub's REST API and decodes the JSON reply into
// out (when non-nil). A non-2xx reply is an *APIError.
func (c *RemoteFleetClient) DoJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	return c.doJSON(ctx, method, path, reqBody, out)
}

func (c *RemoteFleetClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody, protocol.JSONOptions)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil || (method != http.MethodGet && method != http.MethodHead) {
		// The hub's CSRF guard requires a JSON body type or X-Syre-Request on
		// state-changing /api requests; send both.
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Syre-Request", "1")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Source != "" {
		req.Header.Set(audit.ClientKindHeader, c.Source)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		var eb struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &eb) == nil && eb.Error != "" {
			msg = eb.Error
		}
		return &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Message: msg}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *RemoteFleetClient) FleetStatus(ctx context.Context) (fleetapi.FleetStatusResult, error) {
	var res fleetapi.FleetStatusResult
	err := c.doJSON(ctx, http.MethodGet, "/api/fleet", nil, &res)
	return res, err
}

// WorkerDaemonStatus asks the hub why machine id's syred is not running
// (GET /api/workers/{id}/daemon).
func (c *RemoteFleetClient) WorkerDaemonStatus(ctx context.Context, id string) (fleetapi.MachineDaemonStatus, error) {
	var res fleetapi.MachineDaemonStatus
	err := c.doJSON(ctx, http.MethodGet, "/api/workers/"+url.PathEscape(id)+"/daemon", nil, &res)
	return res, err
}

func (c *RemoteFleetClient) DispatchTask(ctx context.Context, req fleetapi.DispatchRequest) (fleetapi.DispatchResult, error) {
	var res fleetapi.DispatchResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks", req, &res)
	return res, err
}

func (c *RemoteFleetClient) ListTasks(ctx context.Context, statusFilter, workerID string, limit int) ([]fleetapi.TaskListItem, error) {
	q := "/api/tasks?" + url.Values{"status": {statusFilter}, "worker_id": {workerID}, "limit": {strconv.Itoa(limit)}}.Encode()
	var resp struct {
		Tasks []fleetapi.TaskListItem `json:"tasks"`
	}
	err := c.doJSON(ctx, http.MethodGet, q, nil, &resp)
	return resp.Tasks, err
}

func (c *RemoteFleetClient) GetTaskResult(ctx context.Context, taskID string, wait bool, timeoutSeconds int) (fleetapi.TaskResult, error) {
	q := fmt.Sprintf("/api/tasks/%s?wait=%t&timeout=%d", url.PathEscape(taskID), wait, timeoutSeconds)
	var res fleetapi.TaskResult
	err := c.doJSON(ctx, http.MethodGet, q, nil, &res)
	return res, err
}

func (c *RemoteFleetClient) SteerTask(ctx context.Context, taskID, inputText string, appendNewline bool) (fleetapi.ActionResult, error) {
	var res fleetapi.ActionResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/steer", map[string]any{
		"input_text":     inputText,
		"append_newline": appendNewline,
	}, &res)
	return res, err
}

func (c *RemoteFleetClient) CancelTask(ctx context.Context, taskID string) (fleetapi.ActionResult, error) {
	var res fleetapi.ActionResult
	err := c.doJSON(ctx, http.MethodPost, "/api/tasks/"+url.PathEscape(taskID)+"/cancel", nil, &res)
	return res, err
}

// ListAudit implements AuditBackend over GET /api/audit.
func (c *RemoteFleetClient) ListAudit(ctx context.Context, in fleetapi.ListAuditInput) (fleetapi.AuditListResponse, error) {
	var resp fleetapi.AuditListResponse
	err := c.doJSON(ctx, http.MethodGet, "/api/audit?"+url.Values(in.Query()).Encode(), nil, &resp)
	return resp, err
}

func (c *RemoteFleetClient) ListTaskEvents(ctx context.Context, taskID string, afterID int64) ([]store.TaskEvent, error) {
	var resp struct {
		Events []store.TaskEvent `json:"events"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%s/events?after_id=%d", url.PathEscape(taskID), afterID), nil, &resp)
	return resp.Events, err
}

func (c *RemoteFleetClient) SaveMemory(ctx context.Context, scope, key, summary string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/orchestrator/memory", map[string]string{
		"scope":   scope,
		"key":     key,
		"summary": summary,
	}, nil)
}

func (c *RemoteFleetClient) SetPolicy(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
	var res fleetapi.SetPolicyResult
	err := c.doJSON(ctx, http.MethodPost, "/api/policy", in, &res)
	return res, err
}

func (c *RemoteFleetClient) RecallMemory(ctx context.Context, scope string, limit int) ([]store.MemoryEntry, error) {
	var resp struct {
		Entries []store.MemoryEntry `json:"entries"`
	}
	q := url.Values{"scope": {scope}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	err := c.doJSON(ctx, http.MethodGet, "/api/orchestrator/memory?"+q.Encode(), nil, &resp)
	return resp.Entries, err
}
