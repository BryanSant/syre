package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/syrehome"
)

func TestListenURL(t *testing.T) {
	for addr, want := range map[string]string{
		":8421":          "http://127.0.0.1:8421",
		"0.0.0.0:9000":   "http://127.0.0.1:9000",
		"[::]:9000":      "http://127.0.0.1:9000",
		"127.0.0.1:8422": "http://127.0.0.1:8422",
		"8420":           "",
	} {
		if got := listenURL(addr); got != want {
			t.Errorf("listenURL(%q) = %q, want %q", addr, got, want)
		}
	}
}

func portOf(t *testing.T, base string) int {
	t.Helper()
	_, ps, err := net.SplitHostPort(strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(ps)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestSystemPortsTellsWhoHoldsAPort checks the real probe setup uses to pick the
// hub's port (SYR-X3J64).
func TestSystemPortsTellsWhoHoldsAPort(t *testing.T) {
	dir := isolateConfig(t)
	ctx := context.Background()
	mine := filepath.Join(dir, "hub", tokensFileName)
	if err := writeTokensFile(mine, persistedTokens{RecoveryKey: "rk-test"}); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(dir, "other", tokensFileName)
	if err := writeTokensFile(theirs, persistedTokens{RecoveryKey: "rk-someone-else"}); err != nil {
		t.Fatal(err)
	}
	_, base := authHub(t) // a hub whose recovery key is rk-test
	hubPort := portOf(t, base)

	// Our hub: it accepts our recovery key.
	if got := (systemPorts{tokensFiles: []string{filepath.Join(dir, "missing.json"), mine}}).Holder(ctx, hubPort); got != setup.PortOwnHub {
		t.Errorf("own hub: %v", got)
	}
	// The same hub seen by a user with another key (or none): another user's hub.
	if got := (systemPorts{tokensFiles: []string{theirs}}).Holder(ctx, hubPort); got != setup.PortOtherHub {
		t.Errorf("other user's hub: %v", got)
	}
	if got := (systemPorts{}).Holder(ctx, hubPort); got != setup.PortOtherHub {
		t.Errorf("hub without a key: %v", got)
	}

	// Something that is not a Syre hub.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	other := ln.Addr().(*net.TCPAddr).Port
	if got := (systemPorts{tokensFiles: []string{mine}}).Holder(ctx, other); got != setup.PortOther {
		t.Errorf("other program: %v", got)
	}
	_ = ln.Close()

	// Free once it is closed.
	if got := (systemPorts{tokensFiles: []string{mine}}).Holder(ctx, other); got != setup.PortFree {
		t.Errorf("free port: %v", got)
	}
}

// TestLocalHubHealthyIgnoresAnotherUsersHub: with nothing recorded, the hub on the
// default port counts as this user's only when it accepts this user's recovery key;
// otherwise `syre setup --status` on a fresh account reported another user's hub as
// running.
func TestLocalHubHealthyIgnoresAnotherUsersHub(t *testing.T) {
	dir := isolateConfig(t)
	ctx := context.Background()
	mine := filepath.Join(dir, "hub", tokensFileName)
	if err := writeTokensFile(mine, persistedTokens{RecoveryKey: "rk-test"}); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(dir, "other", tokensFileName)
	if err := writeTokensFile(theirs, persistedTokens{RecoveryKey: "rk-someone-else"}); err != nil {
		t.Fatal(err)
	}
	_, base := authHub(t) // a hub whose recovery key is rk-test

	own := localHubAPI{ports: systemPorts{tokensFiles: []string{mine}}}
	other := localHubAPI{ports: systemPorts{tokensFiles: []string{theirs}}}
	if !own.healthyAt(ctx, base, false) {
		t.Error("own hub on the default port: not healthy")
	}
	if other.healthyAt(ctx, base, false) {
		t.Error("another user's hub on the default port counted as this user's")
	}
	if !other.healthyAt(ctx, base, true) {
		t.Error("a hub at the address hub.toml records: not healthy")
	}
	if own.healthyAt(ctx, "http://127.0.0.1:1", false) {
		t.Error("nothing listening: healthy")
	}
}

// TestSetupHubURLPrefersSetupsPort: once setup pinned a port, the CLI and `syre open`
// go there, not to the hub (another user's) on the default port.
func TestSetupHubURLPrefersSetupsPort(t *testing.T) {
	dir := isolateConfig(t)
	cfg := setupHubConfig(dir)
	if got := setupHubURL(cfg); got != defaultHubURL {
		t.Fatalf("no config: %q", got)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("db_path = \"x.db\"\nlisten_addr = \":8421\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveHub("", "", ""); got.URL != "http://127.0.0.1:8421" {
		t.Fatalf("CLI without a recorded hub: %q", got.URL)
	}
	// A stale record of a hub on the default port does not win over the config.
	if err := recordLocalHub(":8420", filepath.Join(dir, "hub", tokensFileName)); err != nil {
		t.Fatal(err)
	}
	if got := setupHubURL(cfg); got != "http://127.0.0.1:8421" {
		t.Fatalf("with config: %q", got)
	}
}

// TestOpenUsesSetupsHubNotTheDefaultPort: after setup moved the hub off the default
// port, `syre open` finds it there, and starts it with setup's config when it is down,
// even while another user's hub answers on the recorded/default address.
func TestOpenUsesSetupsHubNotTheDefaultPort(t *testing.T) {
	dir := isolateConfig(t)
	cwd := t.TempDir() // wherever open runs from, the hub runs in its data dir (SYR-M11SV)
	t.Chdir(cwd)
	_, otherBase := authHub(t) // "another user's" hub, recorded as if it were ours
	if err := recordLocalHub(strings.TrimPrefix(otherBase, "http://"), filepath.Join(dir, "other", tokensFileName)); err != nil {
		t.Fatal(err)
	}
	// Setup's config pins a port where nothing runs yet.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg := setupHubConfig(dir)
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("listen_addr = \"127.0.0.1:"+strconv.Itoa(freePort)+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var startedIn, startedWith string
	stubOpen(t, func(d string, args []string, _ string) error {
		startedIn = d
		startedWith = strings.Join(args, " ")
		// Stand in for the hub coming up on setup's port: point the config there.
		_, base := authHub(t)
		tokens := filepath.Join(dir, tokensFileName)
		if err := writeTokensFile(tokens, persistedTokens{RecoveryKey: "rk-test"}); err != nil {
			t.Fatal(err)
		}
		if err := recordLocalHub(strings.TrimPrefix(base, "http://"), tokens); err != nil {
			t.Fatal(err)
		}
		return os.WriteFile(cfg, []byte("listen_addr = \""+strings.TrimPrefix(base, "http://")+"\"\n"), 0o600)
	})
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{noBrowser: true}); err != nil {
		t.Fatalf("open: %v\n%s", err, out.String())
	}
	// A plain serve reads the home's hub.toml, as the logon service does.
	if startedWith != "serve" || startedIn != syrehome.StartDir() {
		t.Fatalf("hub started in %q with %q, want %q with \"serve\" (the other user's hub was taken for ours)", startedIn, startedWith, syrehome.StartDir())
	}
	if strings.Contains(out.String(), otherBase) {
		t.Fatalf("opened the other hub:\n%s", out.String())
	}
	emptyDir(t, cwd)
}
