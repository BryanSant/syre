package setup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveBinariesDiscoversCrossSyred(t *testing.T) {
	// ResolveBinaries finds syred next to the real syre (symlinks resolved), and the
	// temp dir may be under one (macOS: /var -> /private/var).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	distDir := filepath.Join(root, "dist")
	installDir := filepath.Join(root, "installed")
	if err = os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}

	self := filepath.Join(binDir, "syre.exe")
	if err := os.WriteFile(self, []byte("syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "syred.exe"), []byte("syred"), 0o755); err != nil {
		t.Fatal(err)
	}
	// One next to syre (takes precedence), one in sibling dist/, one unrelated file (ignored).
	if err := os.WriteFile(filepath.Join(binDir, "syred-linux-amd64"), []byte("from-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "syred-linux-amd64"), []byte("from-dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "syred-darwin-arm64"), []byte("mac-arm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "syred-random.log"), []byte("ignore"), 0o644); err != nil {
		t.Fatal(err)
	}

	origDetect := DetectManaged
	DetectManaged = func(Layout, string) (Binaries, bool) { return Binaries{}, false }
	t.Cleanup(func() { DetectManaged = origDetect })

	b, err := ResolveBinaries(Layout{GOOS: "windows", BinDir: installDir}, self)
	if err != nil {
		t.Fatalf("ResolveBinaries: %v", err)
	}
	if len(b.Extra) != 2 {
		t.Fatalf("got %d extra binaries, want 2: %+v", len(b.Extra), b.Extra)
	}
	if b.Extra[0].From != filepath.Join(distDir, "syred-darwin-arm64") || b.Extra[0].To != filepath.Join(installDir, "syred-darwin-arm64") {
		t.Fatalf("Extra[0] = %+v", b.Extra[0])
	}
	if b.Extra[1].From != filepath.Join(binDir, "syred-linux-amd64") || b.Extra[1].To != filepath.Join(installDir, "syred-linux-amd64") {
		t.Fatalf("Extra[1] = %+v (expected bin/ to win over dist/)", b.Extra[1])
	}
}
