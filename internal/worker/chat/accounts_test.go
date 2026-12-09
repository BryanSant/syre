package chat

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// fakeBins returns a LookPath that "finds" exactly the given binaries under dir.
func fakeBins(dir string, names ...string) func(string) (string, bool) {
	return func(n string) (string, bool) {
		if slices.Contains(names, n) {
			return filepath.Join(dir, n), true
		}
		return "", false
	}
}

func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// agentLease is a subscription lease of provider with no credentials.
func agentLease(id, label, provider string) protocol.CredentialLease {
	return protocol.CredentialLease{SubscriptionID: id, SubscriptionName: label, Provider: provider}
}

// keptRegistry returns a registry (slots under a temp dir) keeping leases.
func keptRegistry(t *testing.T, lookPath func(string) (string, bool), leases ...protocol.CredentialLease) *AccountRegistry {
	t.Helper()
	r := NewAccountRegistry(AccountOptions{SlotRoot: filepath.Join(t.TempDir(), "keep"), LookPath: lookPath})
	r.Keep(leases)
	t.Cleanup(r.Close)
	return r
}

func accountIDs(r *AccountRegistry) []string {
	ids := []string{}
	for _, e := range r.List() {
		ids = append(ids, e.ID)
	}
	return ids
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestAccountsStartEmptyAndWipeSlotRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keep")
	stale := filepath.Join(root, "old", "auth.json")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewAccountRegistry(AccountOptions{SlotRoot: root, LookPath: fakeBins("/bin", "claude", "codex")})
	if len(r.List()) != 0 {
		t.Fatalf("a new registry keeps %v", accountIDs(r))
	}
	if exists(stale) {
		t.Fatal("a crashed syred's slot was not wiped")
	}
	if _, err := r.Resolve("claude", "claude"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("resolve on an empty registry = %v", err)
	}
	if bin, ok := r.Binary("codex"); !ok || bin != filepath.Join("/bin", "codex") {
		t.Fatalf("Binary(codex) = %q, %v", bin, ok)
	}
	if _, ok := r.Binary("grok"); ok {
		t.Fatal("found a CLI that is not installed")
	}
	if _, ok := r.Binary("nope"); ok {
		t.Fatal("found a CLI Syre does not run")
	}
}

func TestAccountsKeep(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keep")
	r := NewAccountRegistry(AccountOptions{SlotRoot: root, LookPath: fakeBins("/bin")})
	t.Cleanup(r.Close)
	a := *mockLease("mock-a")
	b := *mockLease("mock-b")
	b.SubscriptionName = "A second"

	// Added.
	if !r.Keep([]protocol.CredentialLease{a, b}) {
		t.Fatal("adding subscriptions was not a change")
	}
	if ids := accountIDs(r); !slices.Equal(ids, []string{"mock-b", "mock-a"}) { // by label
		t.Fatalf("ids = %v", ids)
	}
	e, ok := r.Entry("mock-a")
	if !ok || e.Agent != MockAgent || e.Label != "mock-a" || e.Problem != "" || e.Env["SYRE_MOCK_ACCOUNT"] != "mock-a" {
		t.Fatalf("mock-a = %+v", e)
	}
	slotA, slotB := filepath.Join(root, "mock-a"), filepath.Join(root, "mock-b")
	if !exists(slotA) || !exists(slotB) {
		t.Fatal("probe slots not written")
	}
	acct, err := r.Resolve(MockAgent, "mock-b")
	if err != nil || acct.ID != "mock-b" || acct.Label != "A second" || acct.Env["SYRE_MOCK_ACCOUNT"] != "mock-b" {
		t.Fatalf("resolve = %+v, %v", acct, err)
	}
	if _, err := r.Resolve("claude", "mock-b"); err == nil {
		t.Fatal("resolved a subscription for the wrong agent")
	}
	// Entry and List hand out copies: the registry's env can't be changed through them.
	e.Env["SYRE_MOCK_ACCOUNT"] = "changed"
	if e2, _ := r.Entry("mock-a"); e2.Env["SYRE_MOCK_ACCOUNT"] != "mock-a" {
		t.Fatal("Entry returned the registry's own env map")
	}

	// Unchanged.
	if r.Keep([]protocol.CredentialLease{b, a}) {
		t.Fatal("the same set was reported as a change")
	}

	// Changed: re-materialized with the new content.
	a2 := *mockLease("mock-a")
	a2.EnvVars["SYRE_MOCK_ACCOUNT"] = "mock2"
	if !r.Keep([]protocol.CredentialLease{a2, b}) {
		t.Fatal("a changed lease was not a change")
	}
	if e, _ := r.Entry("mock-a"); e.Env["SYRE_MOCK_ACCOUNT"] != "mock2" {
		t.Fatalf("changed lease not re-materialized: %v", e.Env)
	}
	if !exists(slotA) {
		t.Fatal("changed subscription has no slot")
	}

	// Removed: its slot is wiped.
	if !r.Keep([]protocol.CredentialLease{b}) {
		t.Fatal("a removal was not a change")
	}
	if ids := accountIDs(r); !slices.Equal(ids, []string{"mock-b"}) {
		t.Fatalf("ids after removal = %v", ids)
	}
	if exists(slotA) {
		t.Fatal("a removed subscription's slot was kept")
	}
	if !exists(slotB) {
		t.Fatal("a kept subscription's slot was wiped")
	}

	// Close wipes every slot.
	r.Close()
	if len(r.List()) != 0 || exists(slotB) {
		t.Fatalf("after Close: %v, slot kept=%v", accountIDs(r), exists(slotB))
	}
}

func TestAccountsKeepMaterializesCredentialFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "keep")
	r := NewAccountRegistry(AccountOptions{SlotRoot: root, LookPath: fakeBins("/bin", "grok")})
	t.Cleanup(r.Close)
	l := agentLease("grok-1", "Grok", "grok")
	l.Files = map[string][]byte{"auth.json": []byte(`{"v":1}`)}
	r.Keep([]protocol.CredentialLease{l})
	acct, err := r.Resolve("grok", "grok-1")
	if err != nil {
		t.Fatal(err)
	}
	home := acct.Env["GROK_HOME"]
	if !strings.HasPrefix(home, filepath.Join(root, "grok-1")) || acct.Binary != filepath.Join("/bin", "grok") {
		t.Fatalf("grok-1 = %+v", acct)
	}
	if v, ok := acct.Env["XAI_API_KEY"]; !ok || v != "" {
		t.Fatalf("inherited API key not cleared: %v", acct.Env)
	}
	read := func() string {
		b, err := os.ReadFile(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read(); got != `{"v":1}` {
		t.Fatalf("auth.json = %q", got)
	}
	// A refreshed login re-materializes the file.
	l.Files = map[string][]byte{"auth.json": []byte(`{"v":2}`)}
	if !r.Keep([]protocol.CredentialLease{l}) {
		t.Fatal("changed credentials were not a change")
	}
	if got := read(); got != `{"v":2}` {
		t.Fatalf("auth.json after change = %q", got)
	}
	r.Keep(nil)
	if exists(filepath.Join(root, "grok-1")) {
		t.Fatal("slot kept after the subscription was dropped")
	}
}

func TestAccountsProblems(t *testing.T) {
	installed := false
	look := func(n string) (string, bool) {
		if n == "claude" && installed {
			return "/bin/claude", true
		}
		return "", false
	}
	r := keptRegistry(t, look,
		agentLease("c1", "Claude", "claude"),
		agentLease("x1", "Unknown", "nope"),
		protocol.CredentialLease{Provider: MockAgent}, // no profile id: ignored
	)
	if ids := accountIDs(r); !slices.Equal(ids, []string{"c1", "x1"}) {
		t.Fatalf("ids = %v", ids)
	}
	e, _ := r.Entry("c1")
	if !strings.Contains(e.Problem, "not installed") {
		t.Fatalf("c1 = %+v", e)
	}
	if _, err := r.Resolve("claude", "c1"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("resolve uninstalled = %v", err)
	}
	if e, _ := r.Entry("x1"); !strings.Contains(e.Problem, "does not run") {
		t.Fatalf("x1 = %+v", e)
	}

	// Load notices a CLI installed since; and one removed again.
	installed = true
	r.Load()
	if e, _ := r.Entry("c1"); e.Problem != "" || e.Binary != "/bin/claude" {
		t.Fatalf("after install: %+v", e)
	}
	installed = false
	r.Load()
	if _, err := r.Resolve("claude", "c1"); err == nil {
		t.Fatal("resolved a subscription whose CLI was removed")
	}
}

func TestAccountEnv(t *testing.T) {
	acct := Account{Env: map[string]string{"B": "2", "A": "1", "ANTHROPIC_API_KEY": ""}}
	env := EnvList(acct)
	if !slices.Equal(env, []string{"A=1", "ANTHROPIC_API_KEY=", "B=2"}) {
		t.Fatalf("EnvList = %v", env)
	}
	merged := AccountEnviron([]string{"ANTHROPIC_API_KEY=parent", "PATH=/bin", "A=0"}, acct)
	if slices.Contains(merged, "ANTHROPIC_API_KEY=parent") || slices.Contains(merged, "A=0") ||
		!slices.Contains(merged, "PATH=/bin") || !slices.Contains(merged, "A=1") {
		t.Fatalf("AccountEnviron = %v", merged)
	}
	if got := AccountEnviron([]string{"X=1"}, Account{}); !slices.Equal(got, []string{"X=1"}) {
		t.Fatalf("no env = %v", got)
	}
}
