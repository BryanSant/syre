package chat

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeImageBlock(t *testing.T) {
	dir := t.TempDir()
	// Minimal valid 1x1 PNG header + bytes (http.DetectContentType sniffs image/png from magic bytes).
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	pngPath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(pngPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	block, ok := claudeImageBlock(pngPath)
	if !ok {
		t.Fatalf("expected PNG to produce an image block")
	}
	if block["type"] != "image" {
		t.Fatalf("block type = %v, want image", block["type"])
	}
	src, _ := block["source"].(map[string]any)
	if src["type"] != "base64" || src["media_type"] != "image/png" {
		t.Fatalf("unexpected source: %#v", src)
	}
	if src["data"] != base64.StdEncoding.EncodeToString(pngBytes) {
		t.Fatalf("base64 data mismatch")
	}

	txtPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := claudeImageBlock(txtPath); ok {
		t.Fatalf("expected text file not to produce an image block")
	}

	if _, ok := claudeImageBlock(filepath.Join(dir, "missing.png")); ok {
		t.Fatalf("expected missing file not to produce an image block")
	}
}
