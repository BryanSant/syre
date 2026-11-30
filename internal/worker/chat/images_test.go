package chat

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// tinyPNG is a valid 1x1 PNG header + body for tests.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestClaudeToolResultImages(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(tinyPNG)
	raw := jsontext.Value(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}]`)

	// Read of a PNG inside cwd carries only the path reference, no bytes, and no "[image]".
	text, imgs := claudeToolResult(raw, []string{"/work/repo/shot.png"}, "/work/repo", true)
	if text != "" {
		t.Fatalf("in-cwd text = %q, want empty", text)
	}
	if len(imgs) != 1 || imgs[0].Path != "/work/repo/shot.png" || imgs[0].MediaType != "image/png" || imgs[0].Name != "shot.png" || len(imgs[0].Data) != 0 || imgs[0].ID != "" {
		t.Fatalf("in-cwd imgs = %+v", imgs)
	}

	// Inline image without a path (e.g. MCP screenshot) carries ID and Data for hub caching.
	text, imgs = claudeToolResult(raw, nil, "/work/repo", true)
	if text != "" {
		t.Fatalf("inline text = %q, want empty", text)
	}
	if len(imgs) != 1 || imgs[0].ID == "" || imgs[0].MediaType != "image/png" || !bytes.Equal(imgs[0].Data, tinyPNG) {
		t.Fatalf("inline imgs = %+v", imgs)
	}

	// Oversized inline image sets TooLarge and carries no bytes.
	huge := base64.StdEncoding.EncodeToString(make([]byte, protocol.ChatImageMax+1024))
	hugeRaw := jsontext.Value(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + huge + `"}}]`)
	_, imgs = claudeToolResult(hugeRaw, nil, "/work/repo", true)
	if len(imgs) != 1 || !imgs[0].TooLarge || len(imgs[0].Data) != 0 || imgs[0].ID != "" {
		t.Fatalf("huge imgs = %+v", imgs)
	}
}

func TestACPImageAndResourceLinkContent(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(tinyPNG)

	// Tool call with wrapped ACP image block + image resource_link.
	tc := &protocol.AgentToolCall{ID: "tc1", Name: "screenshot", Kind: "other"}
	mergeToolCall(tc, &acpUpdate{
		ToolCallID: "tc1",
		Content: jsontext.Value(`[
			{"type":"content","content":{"type":"image","mimeType":"image/png","data":"` + b64 + `"}},
			{"type":"content","content":{"type":"resource_link","uri":"file:///work/repo/diagram.png","name":"diagram.png","mimeType":"image/png"}}
		]`),
	})
	if len(tc.Images) != 2 {
		t.Fatalf("tool images = %+v, want 2", tc.Images)
	}
	if tc.Images[0].ID == "" || tc.Images[0].MediaType != "image/png" || !bytes.Equal(tc.Images[0].Data, tinyPNG) {
		t.Fatalf("inline image = %+v", tc.Images[0])
	}
	if tc.Images[1].Path != "/work/repo/diagram.png" || tc.Images[1].Name != "diagram.png" || len(tc.Images[1].Data) != 0 {
		t.Fatalf("resource_link image = %+v", tc.Images[1])
	}

	// Assistant message chunk with image content (ACP agent_message_chunk).
	text, img := blockContent(jsontext.Value(`{"type":"image","mimeType":"image/png","data":"`+b64+`"}`), true)
	if text != "" || img == nil || img.ID == "" || !bytes.Equal(img.Data, tinyPNG) {
		t.Fatalf("message image chunk = %q, %+v", text, img)
	}

	// Non-image resource_link becomes a markdown link instead of being dropped.
	text, img = blockContent(jsontext.Value(`{"type":"resource_link","uri":"file:///work/repo/main.go","name":"main.go","mimeType":"text/plain"}`), true)
	if img != nil || !strings.Contains(text, "main.go") || !strings.Contains(text, "file:///work/repo/main.go") {
		t.Fatalf("non-image resource_link = %q, %+v", text, img)
	}

	// ACPReplay keeps path-based images and never attaches inline bytes.
	rep := NewACPReplay("r")
	rep.Update(jsontext.Value(`{"sessionUpdate":"agent_message_chunk","content":{"type":"resource_link","uri":"file:///work/repo/out.png","mimeType":"image/png"}}`))
	evs := rep.Flush("end_turn")
	if len(evs) != 1 || evs[0].Kind != protocol.EventMessage || len(evs[0].Images) != 1 || evs[0].Images[0].Path != "/work/repo/out.png" || len(evs[0].Images[0].Data) != 0 {
		t.Fatalf("replay events = %+v", evs)
	}
}

func TestCodexImageViewAndMCPImage(t *testing.T) {
	tc := codexToolCall(codexItem{ID: "iv1", Type: "imageView", Path: "/work/repo/screen.png"})
	if tc == nil || tc.Name != "view_image" || len(tc.Images) != 1 || tc.Images[0].Path != "/work/repo/screen.png" || tc.Images[0].MediaType != "image/png" {
		t.Fatalf("imageView = %+v", tc)
	}

	b64 := base64.StdEncoding.EncodeToString(tinyPNG)
	out, imgs := codexMCPResult(jsontext.Value(`{"content":[{"type":"text","text":"Captured"},{"type":"image","mimeType":"image/png","data":"` + b64 + `"}]}`))
	if out != "Captured" || len(imgs) != 1 || imgs[0].ID == "" || !bytes.Equal(imgs[0].Data, tinyPNG) {
		t.Fatalf("mcp result = %q, %+v", out, imgs)
	}
}

func TestFileURIToPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"file:///work/repo/diagram.png", "/work/repo/diagram.png"},
		{"file://localhost/work/repo/diagram.png", "/work/repo/diagram.png"},
		{"file:///C:/work/repo/diagram.png", "C:/work/repo/diagram.png"},
		{"file:///c:/Users/dev/my%20shot.png", "c:/Users/dev/my shot.png"},
		{"file://remote-host/share/diagram.png", ""},
		{"https://example.com/diagram.png", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := fileURIToPath(tc.in); got != tc.want {
			t.Errorf("fileURIToPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
