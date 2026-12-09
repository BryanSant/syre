package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// The prebuilt maclauncher/syre-launcher is built from maclauncher/launcher.m on a Mac (`make mac-launcher`), which records the
// source's SHA-256 beside it: a source change without a rebuild fails here.
func TestPrebuiltLauncherMatchesSource(t *testing.T) {
	src, err := os.ReadFile("maclauncher/launcher.m")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n")))
	want, err := os.ReadFile("maclauncher/syre-launcher.source-sha256")
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(sum[:]); got != strings.TrimSpace(string(want)) {
		t.Fatal("maclauncher/launcher.m changed since maclauncher/syre-launcher was built: run `make mac-launcher` on a Mac and commit both")
	}
}
