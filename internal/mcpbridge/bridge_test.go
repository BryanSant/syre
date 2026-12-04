package mcpbridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type askArgs struct {
	Question string `json:"question"`
}

// The bridge mirrors an HTTP MCP server's tools over another transport, forwarding calls
// with the configured headers (the per-chat bearer token).
func TestBridgeForwardsToolCallsWithHeaders(t *testing.T) {
	var gotAuth string
	up := mcp.NewServer(&mcp.Implementation{Name: "hub", Version: "1"}, nil)
	mcp.AddTool(up, &mcp.Tool{Name: "ask_user", Description: "ask"}, func(ctx context.Context, req *mcp.CallToolRequest, in askArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "answer to: " + in.Question}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { gotAuth = r.Header.Get("Authorization"); return up }, nil)
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	serverT, clientT := mcp.NewInMemoryTransports()
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, Config{URL: ts.URL, Headers: map[string]string{"Authorization": "Bearer chat-token"}}, serverT)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil)
	sess, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	tools, err := sess.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "ask_user" {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "ask_user", Arguments: map[string]any{"question": "red or blue?"}})
	if err != nil {
		t.Fatal(err)
	}
	if txt, ok := res.Content[0].(*mcp.TextContent); !ok || txt.Text != "answer to: red or blue?" {
		t.Fatalf("result = %+v", res.Content)
	}
	if gotAuth != "Bearer chat-token" {
		t.Fatalf("upstream Authorization = %q", gotAuth)
	}
}

func TestBridgeForwardsInstructionsResourcesAndToolListChanged(t *testing.T) {
	subCalled := make(chan string, 2)
	up := mcp.NewServer(&mcp.Implementation{Name: "hub", Version: "1"}, &mcp.ServerOptions{
		Instructions: "Follow Syre hub instructions.",
		SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
			subCalled <- req.Params.URI
			return nil
		},
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	})
	mcp.AddTool(up, &mcp.Tool{Name: "alpha", Description: "first"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "alpha-ok"}}}, nil, nil
	})
	up.AddResource(&mcp.Resource{
		URI:      "syre://pulse",
		Name:     "pulse",
		MIMEType: "text/plain",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "text/plain",
				Text:     "[SYRE PULSE | 1 online]",
			}},
		}, nil
	})
	up.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "syre://tickets/{id}",
		Name:        "ticket",
		MIMEType:    "text/plain",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "text/plain",
				Text:     "ticket:" + req.Params.URI,
			}},
		}, nil
	})

	sseReady := make(chan struct{})
	var sseOnce bool
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if r.Method == http.MethodGet && !sseOnce {
			sseOnce = true
			close(sseReady)
		}
		return up
	}, nil)
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	serverT, clientT := mcp.NewInMemoryTransports()
	go func() {
		_ = Run(ctx, Config{URL: ts.URL}, serverT)
	}()

	toolChanged := make(chan struct{}, 4)
	resUpdated := make(chan string, 4)
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
			select {
			case toolChanged <- struct{}{}:
			default:
			}
		},
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req != nil && req.Params != nil {
				select {
				case resUpdated <- req.Params.URI:
				default:
				}
			}
		},
	})
	sess, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()

	if got := sess.InitializeResult().Instructions; got != "Follow Syre hub instructions." {
		t.Fatalf("Instructions = %q, want %q", got, "Follow Syre hub instructions.")
	}

	// Resources + templates.
	resList, err := sess.ListResources(ctx, nil)
	if err != nil || len(resList.Resources) != 1 || resList.Resources[0].URI != "syre://pulse" {
		t.Fatalf("ListResources = %+v, %v", resList, err)
	}
	readRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "syre://pulse"})
	if err != nil || len(readRes.Contents) != 1 || readRes.Contents[0].Text != "[SYRE PULSE | 1 online]" {
		t.Fatalf("ReadResource(pulse) = %+v, %v", readRes, err)
	}
	tmplList, err := sess.ListResourceTemplates(ctx, nil)
	if err != nil || len(tmplList.ResourceTemplates) != 1 || tmplList.ResourceTemplates[0].URITemplate != "syre://tickets/{id}" {
		t.Fatalf("ListResourceTemplates = %+v, %v", tmplList, err)
	}
	readTmpl, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "syre://tickets/SYR-1"})
	if err != nil || len(readTmpl.Contents) != 1 || readTmpl.Contents[0].Text != "ticket:syre://tickets/SYR-1" {
		t.Fatalf("ReadResource(template) = %+v, %v", readTmpl, err)
	}

	// Wait for the bridge's standalone SSE stream to attach before triggering server-initiated notifications.
	select {
	case <-sseReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for standalone SSE GET")
	}
	time.Sleep(25 * time.Millisecond)

	// Subscribe + ResourceUpdated propagation (retry sending while standalone SSE finishes attaching).
	if err := sess.Subscribe(ctx, &mcp.SubscribeParams{URI: "syre://pulse"}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	select {
	case got := <-subCalled:
		if got != "syre://pulse" {
			t.Fatalf("upstream SubscribeHandler URI = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream SubscribeHandler was NOT called")
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	resDeadline := time.After(5 * time.Second)
	_ = up.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "syre://pulse"})
waitRes:
	for {
		select {
		case uri := <-resUpdated:
			if uri != "syre://pulse" {
				t.Fatalf("ResourceUpdated URI = %q", uri)
			}
			break waitRes
		case <-ticker.C:
			_ = up.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "syre://pulse"})
		case <-resDeadline:
			t.Fatal("timed out waiting for ResourceUpdated notification")
		}
	}

	// Dynamic tools/list_changed: add beta, remove alpha.
	mcp.AddTool(up, &mcp.Tool{Name: "beta", Description: "second"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "beta-ok"}}}, nil, nil
	})
	up.RemoveTools("alpha")

	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-toolChanged:
		case <-deadline:
			t.Fatal("timed out waiting for bridged tool list to reflect beta-only")
		}
		listed, err := sess.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Tools) == 1 && listed.Tools[0].Name == "beta" {
			break
		}
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "beta"})
	if err != nil {
		t.Fatalf("CallTool(beta): %v", err)
	}
	if txt, ok := res.Content[0].(*mcp.TextContent); !ok || txt.Text != "beta-ok" {
		t.Fatalf("beta result = %+v", res.Content)
	}
}
