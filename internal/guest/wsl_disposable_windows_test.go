//go:build windows

package guest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDisposableWSL makes WSL guests of ubuntu:24.04 on this Windows host: the first
// pulls and prepares the base (cold), the second imports the prepared root filesystem.
// SYRE_TEST_WSL_GUEST_CACHE keeps the cache between runs (default: a test temp dir).
func TestDisposableWSL(t *testing.T) {
	if os.Getenv("SYRE_TEST_WSL_GUEST") != "1" {
		t.Skip("SYRE_TEST_WSL_GUEST=1 runs it (needs WSL 2 and network access to Docker Hub)")
	}
	cache := os.Getenv("SYRE_TEST_WSL_GUEST_CACHE")
	if cache == "" {
		cache = t.TempDir()
	}
	p := newWSLProvisioner(cache)
	if !p.Available(context.Background()) {
		t.Skip("no wsl.exe")
	}
	var names []string
	for i := range 2 {
		g := exerciseGuest(t, p, true).(*wslGuest)
		names = append(names, g.name)
		// A change to the shared WSL network (what ufw makes) is gone with the guest.
		ctx := context.Background()
		if i == 0 {
			r := g.Exec(ctx, ExecRequest{Argv: []string{wslNFT, "add", "table", "inet", "syre_proof_test"}})
			if r.Err != nil || r.Exit != 0 {
				t.Fatalf("add a table: %+v %s", r, r.Output)
			}
		} else if r := g.Exec(ctx, ExecRequest{Argv: []string{wslNFT, "list", "tables"}}); strings.Contains(string(r.Output), "syre_proof_test") {
			t.Fatalf("the first guest's table outlived it: %s", r.Output)
		}
		if err := g.Destroy(context.Background()); err != nil {
			t.Fatalf("destroy %d: %v", i, err)
		}
		if err := g.Destroy(context.Background()); err != nil {
			t.Fatalf("second destroy: %v", err)
		}
		if _, err := os.Stat(g.dir); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", g.dir, err)
		}
	}
	out, err := exec.Command("wsl.exe", "-l", "-q").Output()
	if err != nil {
		t.Fatal(err)
	}
	listed := strings.ReplaceAll(string(out), "\x00", "")
	for _, n := range names {
		if strings.Contains(listed, n) {
			t.Fatalf("%s is still registered:\n%s", n, listed)
		}
	}
	if strings.Contains(listed, disposablePrefix) {
		t.Fatalf("a %s* distribution is left:\n%s", disposablePrefix, listed)
	}
	prepared, _ := filepath.Glob(filepath.Join(cache, "prepared-"+preparedKey("docker.io/library/ubuntu:24.04", runtime.GOARCH)+"-*.tar"))
	if len(prepared) != 1 {
		t.Fatalf("the prepared root filesystem: %v", prepared)
	}
}
