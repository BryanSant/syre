package tray

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// The prebuilt mactray/syre-tray is built from mactray/tray.m on a Mac (`make mac-tray`), which records the
// source's SHA-256 beside it: a source change without a rebuild fails here.
func TestPrebuiltTrayMatchesSource(t *testing.T) {
	src, err := os.ReadFile("mactray/tray.m")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n")))
	want, err := os.ReadFile("mactray/syre-tray.source-sha256")
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(sum[:]); got != strings.TrimSpace(string(want)) {
		t.Fatal("mactray/tray.m changed since mactray/syre-tray was built: run `make mac-tray` on a Mac and commit both")
	}
}
