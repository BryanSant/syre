package controller

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestStagedImageCache(t *testing.T) {
	t.Parallel()
	var c stagedImageCache
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
	mt, ok := c.Stage("/tmp/a.png", "a.png", png)
	if !ok || mt != "image/png" {
		t.Fatalf("Stage PNG = (%q, %v), want (image/png, true)", mt, ok)
	}
	if _, ok := c.Stage("/tmp/notes.txt", "notes.txt", []byte("hello")); ok {
		t.Fatalf("expected text file not to be staged as image")
	}
	imgs := c.Lookup([]string{"/tmp/notes.txt", "/tmp/a.png"})
	if len(imgs) != 1 {
		t.Fatalf("Lookup len = %d, want 1", len(imgs))
	}
	if imgs[0].ID == "" || imgs[0].MediaType != "image/png" || imgs[0].Name != "a.png" || len(imgs[0].Data) != len(png) {
		t.Fatalf("unexpected staged image: %+v", imgs[0])
	}

	// Oversized image is recorded as TooLarge without keeping its bytes in memory.
	big := make([]byte, protocol.ChatImageMax+1)
	copy(big, png)
	if _, ok := c.Stage("/tmp/big.png", "big.png", big); !ok {
		t.Fatalf("expected oversized PNG to stage metadata")
	}
	bigImgs := c.Lookup([]string{"/tmp/big.png"})
	if len(bigImgs) != 1 || !bigImgs[0].TooLarge || len(bigImgs[0].Data) != 0 {
		t.Fatalf("expected TooLarge=true and empty Data, got %+v", bigImgs)
	}
}
