package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

func isolateConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SYRE_CONFIG_DIR", dir)
	t.Setenv("SYRE_URL", "")
	t.Setenv("SYRE_TOKEN", "")
	t.Setenv("SYRE_TOKENS_FILE", "")
	return dir
}

func TestResolveHubOrder(t *testing.T) {
	dir := isolateConfig(t)
	// Nothing configured: the default local hub, no credential.
	if got := resolveHub("", "", ""); got.URL != defaultHubURL || got.Token != "" {
		t.Fatalf("defaults: %+v", got)
	}
	// The local hub's recovery key is used for a loopback URL only.
	tokens := filepath.Join(dir, "hub", tokensFileName)
	if err := writeTokensFile(tokens, persistedTokens{RecoveryKey: "local-rk"}); err != nil {
		t.Fatal(err)
	}
	if err := recordLocalHub("[::]:9123", tokens); err != nil {
		t.Fatal(err)
	}
	if got := resolveHub("", "", ""); got.URL != "http://127.0.0.1:9123" || got.Token != "local-rk" || got.Source != "tokens file" {
		t.Fatalf("local hub: %+v", got)
	}
	if got := resolveHub("https://elsewhere.example:8420", "", ""); got.Token != "" {
		t.Fatalf("recovery key offered to a remote hub: %+v", got)
	}
	// A saved login wins for its hub and becomes the default hub.
	creds, path, _ := loadCredentials()
	creds.Hubs["https://elsewhere.example:8420"] = savedCredential{Token: "sdv_saved"}
	creds.Current = "https://elsewhere.example:8420"
	if err := saveCredentials(creds, path); err != nil {
		t.Fatal(err)
	}
	if err := install.CheckPrivate(path); err != nil {
		t.Fatalf("credentials: %v", err)
	}
	if got := resolveHub("", "", ""); got.URL != "https://elsewhere.example:8420" || got.Token != "sdv_saved" {
		t.Fatalf("saved login: %+v", got)
	}
	if got := resolveHub("ELSEWHERE.example:8420/", "", ""); got.URL != "http://elsewhere.example:8420" || got.Token != "" {
		t.Fatalf("scheme matters for the saved credential: %+v", got)
	}
	// Flags and env beat everything.
	t.Setenv("SYRE_TOKEN", "env-tok")
	if got := resolveHub("", "", ""); got.Token != "env-tok" {
		t.Fatalf("env: %+v", got)
	}
	if got := resolveHub("http://x:1", "flag-tok", ""); got.URL != "http://x:1" || got.Token != "flag-tok" {
		t.Fatalf("flags: %+v", got)
	}
}

// authHub runs an auth-enabled hub with a known recovery key.
func authHub(t *testing.T) (*controller.Server, string) {
	t.Helper()
	cfg := config.DefaultControllerConfig()
	// The hub keeps signals.db next to its database: both in a temp dir, not the cwd.
	cfg.DBPath = filepath.Join(t.TempDir(), "syre.db")
	st, err := sqlite.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RecoveryKey = "rk-test"
	srv, err := controller.NewServer(cfg, st, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		ts.Close()
		srv.Hub().Close()
		_ = st.Close()
	})
	return srv, ts.URL
}

func TestLoginApprovedInBrowserSavesCredential(t *testing.T) {
	isolateConfig(t)
	_, base := authHub(t)
	hub, err := normalizeHubURL(base)
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	codeRe := regexp.MustCompile(`Code: ([0-9A-Z]{4}-[0-9A-Z]{4})`)
	approved := make(chan error, 1)
	// The "browser": wait for the printed code, then approve it with a full credential.
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if m := codeRe.FindStringSubmatch(out.String()); m != nil {
				c := newHubClient(hubTarget{URL: hub, Token: "rk-test"}, "test")
				approved <- c.DoJSON(context.Background(), http.MethodPost, "/api/auth/device-code/"+m[1]+"/approve", struct{}{}, nil)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		approved <- context.DeadlineExceeded
	}()
	sleep := func(time.Duration) { time.Sleep(20 * time.Millisecond) }
	if err := runLogin(context.Background(), &out, hub, "build box", sleep); err != nil {
		t.Fatalf("login: %v\n%s", err, out.String())
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "/approve/") || !strings.Contains(out.String(), "Signed in to "+hub+" as build box (dv") {
		t.Fatalf("output:\n%s", out.String())
	}
	// Later commands use the saved credential automatically.
	got := resolveHub("", "", "")
	if got.URL != hub || got.Source != "login" {
		t.Fatalf("after login: %+v", got)
	}
	if _, err := newHubClient(got, "cli").FleetStatus(context.Background()); err != nil {
		t.Fatalf("saved credential rejected: %v", err)
	}

	// syre logout revokes it on the hub and forgets it.
	var lo bytes.Buffer
	cmd := newLogoutCmd()
	cmd.SetOut(&lo)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := newHubClient(got, "cli").FleetStatus(context.Background()); err == nil {
		t.Fatal("credential still works after logout")
	}
	if creds, _, _ := loadCredentials(); len(creds.Hubs) != 0 || creds.Current != "" {
		t.Fatalf("credentials after logout: %+v", creds)
	}
}

func TestPairCommandPrintsOneLine(t *testing.T) {
	isolateConfig(t)
	_, base := authHub(t)
	var out bytes.Buffer
	cmd := newPairCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--url", base, "--token", "rk-test"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(out.String()), "\n")
	if !regexp.MustCompile(`^Sign in: http://\S+/pair/[0-9A-Z]{4}-[0-9A-Z]{4} \(10 min\)$`).MatchString(firstLine) {
		t.Fatalf("pair output %q", out.String())
	}
}

func TestRotateRecoveryKey(t *testing.T) {
	isolateConfig(t)
	dir := t.TempDir()
	tokens := filepath.Join(dir, tokensFileName)
	if err := writeTokensFile(tokens, persistedTokens{RecoveryKey: "old"}); err != nil {
		t.Fatal(err)
	}
	// No hub listening: the file is rotated directly.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + ln.Addr().String()
	_ = ln.Close()
	var out bytes.Buffer
	if err := rotateRecovery(context.Background(), &out, deadURL, tokens); err != nil {
		t.Fatal(err)
	}
	saved, _ := readTokensFile(tokens)
	if saved.RecoveryKey == "old" || saved.RecoveryKey == "" || strings.Contains(out.String(), saved.RecoveryKey) {
		t.Fatalf("offline rotation: %+v / %q", saved, out.String())
	}
	// A remote URL never receives the recovery key.
	if err := rotateRecovery(context.Background(), &out, "https://hub.example", tokens); err == nil {
		t.Fatal("rotation against a remote hub allowed")
	}
}

func TestRunServeAnnouncesSignInLink(t *testing.T) {
	isolateConfig(t)
	dir := t.TempDir()
	cfg := config.DefaultControllerConfig()
	cfg.DBPath = filepath.Join(dir, "syre.db")
	cfg.ListenAddr = "127.0.0.1:0"
	if err := prepareServeConfig(&cfg, discardLogger()); err != nil {
		t.Fatal(err)
	}
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	addrCh := make(chan net.Addr, 1)
	go func() { done <- runServe(ctx, cfg, logger, nil, func(a net.Addr) { addrCh <- a }) }()
	var addr net.Addr
	select {
	case addr = <-addrCh:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runServe: %v", err)
	}
	m := regexp.MustCompile(`msg="Sign in: (http://127\.0\.0\.1:\d+/pair/[0-9A-Z]{4}-[0-9A-Z]{4}) \(10 min, loopback\)"`).FindStringSubmatch(logs.String())
	if m == nil || !strings.Contains(m[1], addr.String()) {
		t.Fatalf("no sign-in line for %s in:\n%s", addr, logs.String())
	}
	// On a terminal the console handler prefixes "15:04:05 INFO ": still one 80-column line.
	if line := "15:04:05 INFO Sign in: " + m[1] + " (10 min, loopback)"; len(line) > 80 {
		t.Fatalf("sign-in line is %d columns: %q", len(line), line)
	}
	if strings.Contains(logs.String(), cfg.RecoveryKey) {
		t.Fatal("a token was logged")
	}
}

func TestPairLoopbackRefusesAndLanEnables(t *testing.T) {
	isolateConfig(t)
	srv, base := authHub(t)
	srv.SetListenAddr("127.0.0.1:8420")

	var reboundTo string
	srv.SetNetworkRebinder(func(target string) (string, error) {
		reboundTo = target
		return "203.0.113.9:8420", nil
	})

	// Without --lan in non-interactive mode: refuses instead of printing a broken 127.0.0.1 QR.
	cmd := newPairCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--url", base, "--token", "rk-test"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "syre pair --lan") {
		t.Fatalf("expected loopback refusal error mentioning --lan, got err=%v out=%q", err, out.String())
	}
	if reboundTo != "" {
		t.Fatalf("rebinder should not have been called without --lan, got %q", reboundTo)
	}

	// With --lan: enables network access, prints reachable URL, and warns on cleartext public IP.
	cmd2 := newPairCmd()
	out.Reset()
	errOut.Reset()
	cmd2.SetOut(&out)
	cmd2.SetErr(&errOut)
	cmd2.SetArgs([]string{"--url", base, "--token", "rk-test", "--lan"})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("syre pair --lan failed: %v (stderr: %s)", err, errOut.String())
	}
	if reboundTo != ":8420" {
		t.Fatalf("expected rebind to :8420, got %q", reboundTo)
	}
	if !strings.Contains(out.String(), "http://203.0.113.9:8420/pair/") {
		t.Fatalf("expected public URL in output, got:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "unencrypted HTTP") {
		t.Fatalf("expected cleartext HTTP warning on stderr, got:\n%s", errOut.String())
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
