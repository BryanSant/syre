// Package mcpbridge serves a Streamable HTTP MCP server's tools over stdio. Agents that
// only accept stdio MCP servers (Antigravity over ACP) launch `syred mcp-bridge`, which
// forwards tool calls to the hub's per-chat endpoint (ask_user, fleet tools).
//
// The target URL and headers come from the environment (EnvURL, EnvHeaders) rather than
// argv, so the per-chat bearer token is not visible in process listings.
package mcpbridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// EnvURL is the Streamable HTTP MCP endpoint to bridge to.
	EnvURL = "SYRE_MCP_BRIDGE_URL"
	// EnvHeaders is a JSON object of extra HTTP headers (e.g. Authorization).
	EnvHeaders = "SYRE_MCP_BRIDGE_HEADERS"
)

// Config is where to forward.
type Config struct {
	URL     string
	Headers map[string]string
}

// ConfigFromEnv reads EnvURL / EnvHeaders.
func ConfigFromEnv() (Config, error) {
	cfg := Config{URL: os.Getenv(EnvURL)}
	if cfg.URL == "" {
		return cfg, fmt.Errorf("%s is not set", EnvURL)
	}
	if raw := os.Getenv(EnvHeaders); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.Headers); err != nil {
			return cfg, fmt.Errorf("%s: %w", EnvHeaders, err)
		}
	}
	return cfg, nil
}

// headerTransport adds fixed headers to every request.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

// Run connects to cfg.URL, mirrors its tools, resources, server instructions, and
// list-changed notifications, and serves them on transport (stdio in production) until
// ctx ends or the client disconnects.
func Run(ctx context.Context, cfg Config, transport mcp.Transport) error {
	if cfg.URL == "" {
		return errors.New("no MCP URL to bridge to")
	}
	// No overall timeout: ask_user blocks until the user answers (up to the hub's limit).
	hc := &http.Client{Transport: headerTransport{base: http.DefaultTransport, headers: cfg.Headers}}

	st := &bridgeState{
		toolNames:    map[string]struct{}{},
		resourceURIs: map[string]struct{}{},
		templateURIs: map[string]struct{}{},
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "syred-mcp-bridge", Version: "1"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			go func() {
				sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				_ = st.syncTools(sctx)
			}()
		},
		ResourceListChangedHandler: func(_ context.Context, _ *mcp.ResourceListChangedRequest) {
			go func() {
				sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				_ = st.syncResources(sctx)
			}()
		},
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req == nil || req.Params == nil {
				return
			}
			uri := req.Params.URI
			go func() {
				st.mu.Lock()
				srv := st.server
				st.mu.Unlock()
				if srv != nil {
					_ = srv.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: uri})
				}
			}()
		},
	})

	// Pass the long-lived ctx (not a short-lived timeout context): StreamableClientTransport
	// binds its standalone SSE notification stream to the Connect context.
	upstream, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: cfg.URL, HTTPClient: hc}, nil)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", cfg.URL, err)
	}
	defer func() { _ = upstream.Close() }()

	initRes := upstream.InitializeResult()
	var srvOpts *mcp.ServerOptions
	if initRes != nil {
		opts := &mcp.ServerOptions{Instructions: initRes.Instructions}
		if initRes.Capabilities != nil && initRes.Capabilities.Resources != nil && initRes.Capabilities.Resources.Subscribe {
			opts.SubscribeHandler = func(sctx context.Context, req *mcp.SubscribeRequest) error {
				return upstream.Subscribe(sctx, &mcp.SubscribeParams{URI: req.Params.URI})
			}
			opts.UnsubscribeHandler = func(sctx context.Context, req *mcp.UnsubscribeRequest) error {
				return upstream.Unsubscribe(sctx, &mcp.UnsubscribeParams{URI: req.Params.URI})
			}
		}
		if opts.Instructions != "" || opts.SubscribeHandler != nil {
			srvOpts = opts
		}
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "syre", Version: "1"}, srvOpts)
	st.mu.Lock()
	st.upstream = upstream
	st.server = server
	st.hasResources = initRes != nil && initRes.Capabilities != nil && initRes.Capabilities.Resources != nil
	st.mu.Unlock()

	lctx, lcancel := context.WithTimeout(ctx, 30*time.Second)
	err = st.syncTools(lctx)
	if err == nil && st.hasResources {
		err = st.syncResources(lctx)
	}
	lcancel()
	if err != nil {
		return err
	}
	return server.Run(ctx, transport)
}

type bridgeState struct {
	mu           sync.Mutex
	upstream     *mcp.ClientSession
	server       *mcp.Server
	hasResources bool
	toolNames    map[string]struct{}
	resourceURIs map[string]struct{}
	templateURIs map[string]struct{}
}

func (s *bridgeState) syncTools(ctx context.Context) error {
	s.mu.Lock()
	upstream := s.upstream
	server := s.server
	s.mu.Unlock()
	if upstream == nil || server == nil {
		return nil
	}
	listed, err := upstream.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	next := make(map[string]struct{}, len(listed.Tools))
	for _, t := range listed.Tools {
		name := t.Name
		next[name] = struct{}{}
		server.AddTool(t, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args any
			if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
					return nil, fmt.Errorf("invalid arguments for %s: %w", name, err)
				}
			}
			return upstream.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		})
	}
	s.mu.Lock()
	var removed []string
	for old := range s.toolNames {
		if _, ok := next[old]; !ok {
			removed = append(removed, old)
		}
	}
	s.toolNames = next
	s.mu.Unlock()
	if len(removed) > 0 {
		server.RemoveTools(removed...)
	}
	return nil
}

func (s *bridgeState) syncResources(ctx context.Context) error {
	s.mu.Lock()
	upstream := s.upstream
	server := s.server
	hasResources := s.hasResources
	s.mu.Unlock()
	if upstream == nil || server == nil || !hasResources {
		return nil
	}

	readHandler := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return upstream.ReadResource(ctx, &mcp.ReadResourceParams{URI: req.Params.URI})
	}

	listed, err := upstream.ListResources(ctx, nil)
	if err != nil {
		return fmt.Errorf("list resources: %w", err)
	}
	nextRes := make(map[string]struct{}, len(listed.Resources))
	for _, r := range listed.Resources {
		nextRes[r.URI] = struct{}{}
		server.AddResource(r, readHandler)
	}

	nextTmpl := map[string]struct{}{}
	if tmpls, tErr := upstream.ListResourceTemplates(ctx, nil); tErr == nil && tmpls != nil {
		for _, tmpl := range tmpls.ResourceTemplates {
			nextTmpl[tmpl.URITemplate] = struct{}{}
			server.AddResourceTemplate(tmpl, readHandler)
		}
	}

	s.mu.Lock()
	var removedRes, removedTmpl []string
	for old := range s.resourceURIs {
		if _, ok := nextRes[old]; !ok {
			removedRes = append(removedRes, old)
		}
	}
	for old := range s.templateURIs {
		if _, ok := nextTmpl[old]; !ok {
			removedTmpl = append(removedTmpl, old)
		}
	}
	s.resourceURIs = nextRes
	s.templateURIs = nextTmpl
	s.mu.Unlock()

	if len(removedRes) > 0 {
		server.RemoveResources(removedRes...)
	}
	if len(removedTmpl) > 0 {
		server.RemoveResourceTemplates(removedTmpl...)
	}
	return nil
}
