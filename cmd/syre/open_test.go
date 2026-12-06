package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/syrehome"
)

// stubOpen replaces the browser and the hub starter for one test.
func stubOpen(t *testing.T, start func(dir string, args []string, logFile string) error) *[]string {
	t.Helper()
	var opened []string
	prevApp := startDesktopApp
	startDesktopApp = func(string, string) (bool, error) { return false, nil }
	t.Cleanup(func() { startDesktopApp = prevApp })
	prevOpen, prevStart := openURL, startHubProcess
	openURL = func(link string) error { opened = append(opened, link); return nil }
	startHubProcess = func(dir string, args []string, logFile string) error {
		if start == nil {
			t.Fatal("the hub was started although it was running")
		}
		return start(dir, args, logFile)
	}
	t.Cleanup(func() { openURL, startHubProcess = prevOpen, prevStart })
	return &opened
}

// localAuthHub runs an auth-enabled hub recorded as this machine's hub.
func localAuthHub(t *testing.T, dir string) string {
	t.Helper()
	_, base := authHub(t)
	tokens := filepath.Join(dir, "hub", tokensFileName)
	if err := writeTokensFile(tokens, persistedTokens{RecoveryKey: "rk-test"}); err != nil {
		t.Fatal(err)
	}
	if err := recordLocalHub(strings.TrimPrefix(base, "http://"), tokens); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestOpenArgsIgnoreASyreURL(t *testing.T) {
	// A desktop's scheme handler passes the syre:// link (Linux %u); it changes nothing.
	for _, ok := range [][]string{nil, {"syre://open"}, {"SYRE://open"}, {"syre://open/x?home=/tmp&no-browser=1"}, {"syre:"}} {
		if err := openArgs(nil, ok); err != nil {
			t.Errorf("openArgs(%q) = %v", ok, err)
		}
	}
	for _, bad := range [][]string{{"http://x"}, {"open"}, {"syre://open", "syre://open"}} {
		if err := openArgs(nil, bad); err == nil {
			t.Errorf("openArgs(%q) accepted", bad)
		}
	}
	// Whatever the URL holds, it stays one argument and sets no flag.
	cmd := newOpenCmd()
	if err := cmd.ParseFlags([]string{"syre://open --no-browser"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := cmd.Flags().GetBool("no-browser"); v || cmd.Flags().NArg() != 1 {
		t.Errorf("a URL set --no-browser (%v) or split (%d args)", v, cmd.Flags().NArg())
	}
}

func TestOpenWithRunningHubOpensSignedInLink(t *testing.T) {
	dir := isolateConfig(t)
	base := localAuthHub(t, dir)
	opened := stubOpen(t, nil)
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{}); err != nil {
		t.Fatalf("open: %v\n%s", err, out.String())
	}
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], base+"/pair/") {
		t.Fatalf("opened %v", *opened)
	}
	// The link signs the browser in once, from this machine.
	code, launch := strings.CutSuffix(strings.TrimPrefix((*opened)[0], base+"/pair/"), "#launch")
	if !launch {
		t.Fatalf("not marked as a launcher link: %s", (*opened)[0])
	}
	redeem := func() int {
		res, err := http.Post(base+"/api/auth/pair", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if got := redeem(); got != http.StatusOK {
		t.Fatalf("redeem: %d", got)
	}
	if got := redeem(); got != http.StatusUnauthorized {
		t.Fatalf("second redeem: %d", got)
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "logs", "open.log")); !strings.Contains(string(log), "opening Syre at") {
		t.Fatalf("open.log: %q", log)
	}
}

func TestOpenNoBrowserPrintsLink(t *testing.T) {
	dir := isolateConfig(t)
	base := localAuthHub(t, dir)
	opened := stubOpen(t, nil)
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{noBrowser: true}); err != nil {
		t.Fatal(err)
	}
	if len(*opened) != 0 || !strings.Contains(out.String(), base+"/pair/") {
		t.Fatalf("opened %v, out %q", *opened, out.String())
	}
}

func TestOpenStartsHubWhenDown(t *testing.T) {
	dir := isolateConfig(t)
	// Started from a throwaway cwd (an e2e temp dir, SYR-M11SV), with a dead hub recorded
	// there by an earlier run: the new hub still runs in the data dir, on loopback.
	cwd := t.TempDir()
	t.Chdir(cwd)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	if err := recordLocalHub(strings.TrimPrefix(deadURL, "http://"), filepath.Join(cwd, tokensFileName)); err != nil {
		t.Fatal(err)
	}
	var startedIn string
	var startArgs []string
	opened := stubOpen(t, func(d string, args []string, logFile string) error {
		startedIn, startArgs = d, args
		localAuthHub(t, dir) // the "hub" comes up and records itself
		return nil
	})
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{}); err != nil {
		t.Fatalf("open: %v\n%s", err, out.String())
	}
	// It runs in the user's home directory: neither the caller's cwd nor the Syre home
	// (a working directory there keeps a purge from removing it on Windows).
	if want := syrehome.StartDir(); startedIn != want || syrehome.Within(startedIn, dir) {
		t.Fatalf("hub started in %q, want the user's home directory %q", startedIn, want)
	}
	// No flags: serve's defaults are the home's hub.toml and loopback.
	if got := strings.Join(startArgs, " "); got != "serve" {
		t.Fatalf("hub args %q, want a plain serve", got)
	}
	if !strings.Contains(out.String(), "listen_addr") || !strings.Contains(out.String(), "127.0.0.1:8420") || !strings.Contains(out.String(), "syre setup --lan") {
		t.Fatalf("open should say how to reach the hub from the LAN or a tailnet:\n%s", out.String())
	}
	if len(*opened) != 1 || !strings.Contains((*opened)[0], "/pair/") {
		t.Fatalf("opened %v", *opened)
	}
	emptyDir(t, cwd)
}

// The desktop app (SYR-MAZXQ) reads one JSON line: the link and the hub's origin. The
// log goes only to open.log.
func TestOpenJSONPrintsTheLinkForTheApp(t *testing.T) {
	dir := isolateConfig(t)
	base := localAuthHub(t, dir)
	opened := stubOpen(t, nil)
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{json: true}); err != nil {
		t.Fatal(err)
	}
	var link struct {
		URL    string `json:"url"`
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &link); err != nil {
		t.Fatalf("not one JSON line: %q (%v)", out.String(), err)
	}
	if !strings.HasPrefix(link.URL, base+"/pair/") || !strings.HasSuffix(link.URL, "#launch") || link.Origin != base || len(*opened) != 0 {
		t.Fatalf("link %+v, opened %v", link, *opened)
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "logs", "open.log")); !strings.Contains(string(log), "signing the Syre app in") {
		t.Fatalf("open.log: %q", log)
	}
}

// With the app installed, syre open starts it (the app signs its own window in) and
// mints no link; inside the app's own syre open, or with --browser, it never does.
func TestOpenStartsTheAppWhenInstalled(t *testing.T) {
	dir := isolateConfig(t)
	localAuthHub(t, dir)
	opened := stubOpen(t, nil)
	apps := 0
	startDesktopApp = func(string, string) (bool, error) { apps++; return true, nil }
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{}); err != nil {
		t.Fatal(err)
	}
	if apps != 1 || len(*opened) != 0 {
		t.Fatalf("apps %d, opened %v", apps, *opened)
	}
	if err := runOpen(context.Background(), &out, openOptions{browser: true}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYRE_APP", "1")
	if err := runOpen(context.Background(), &out, openOptions{}); err != nil {
		t.Fatal(err)
	}
	if apps != 1 || len(*opened) != 2 {
		t.Fatalf("after --browser and inside the app: apps %d, opened %v", apps, *opened)
	}
}

// A hub that refuses its database (made by a different Syre build) makes syre open say
// why at once, instead of waiting out the start timeout.
func TestOpenSaysWhyTheHubRefusedToStart(t *testing.T) {
	dir := isolateConfig(t)
	refusal := fmt.Errorf("%s: %w", filepath.Join(dir, "syre.db"), sqlite.ErrIncompatibleSchema)
	starts := 0
	opened := stubOpen(t, func(string, []string, string) error {
		starts++
		_ = noteHubRefusal(&hubProcess{home: dir}, filepath.Join(dir, "syre.db"), discardLogger(), false, refusal) // what the refusing hub does
		return nil
	})
	var out bytes.Buffer
	begin := time.Now()
	err := runOpen(context.Background(), &out, openOptions{})
	if err == nil || !strings.Contains(err.Error(), "the hub refused to start") || !strings.Contains(err.Error(), "re-run `syre setup`") {
		t.Fatalf("open: %v\n%s", err, out.String())
	}
	if starts != 1 || len(*opened) != 0 || time.Since(begin) > hubStartTimeout/2 {
		t.Fatalf("starts %d, opened %v, took %s", starts, *opened, time.Since(begin))
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "logs", "open.log")); !strings.Contains(string(log), "different Syre build") {
		t.Fatalf("open.log: %q", log)
	}
}

// Only a database refusal is recorded, and it ends syre with running.ExitRefused; a hub
// that then listens clears it, and a refusal older than a start is not taken for that
// start's unless it still stands.
func TestNoteHubRefusal(t *testing.T) {
	dir := t.TempDir()
	hp := &hubProcess{home: dir}
	other := errors.New("listen tcp: address in use")
	if err := noteHubRefusal(hp, "", discardLogger(), false, other); !errors.Is(err, other) {
		t.Fatalf("another error became %v", err)
	}
	if why := hubRefusal(dir, time.Time{}); why != "" {
		t.Fatalf("recorded another error: %q", why)
	}
	before := time.Now()
	err := noteHubRefusal(hp, "", discardLogger(), true, fmt.Errorf("db: %w", sqlite.ErrIncompatibleSchema))
	var ex exitStatus
	if !errors.As(err, &ex) || ex.code != running.ExitRefused || !errors.Is(err, sqlite.ErrIncompatibleSchema) {
		t.Fatalf("refusal exit: %#v", err)
	}
	if why := hubRefusal(dir, before); !strings.Contains(why, "different Syre build") {
		t.Fatalf("refusal %q", why)
	}
	if why := hubRefusal(dir, time.Now().Add(time.Second)); why != "" {
		t.Fatalf("an older refusal counted for a later start: %q", why)
	}
	running.ClearRefused(dir, running.KindHub, "")
	if why := hubRefusal(dir, time.Time{}); why != "" {
		t.Fatalf("refusal not cleared: %q", why)
	}

	// A refusal of a database file that is still there, unchanged, stands for this
	// build: it counts for any start.
	db := filepath.Join(dir, "syre.db")
	if err := os.WriteFile(db, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = noteHubRefusal(hp, db, discardLogger(), false, fmt.Errorf("db: %w", sqlite.ErrIncompatibleSchema)) // the refusal, as the exit status
	if why := hubRefusal(dir, time.Now().Add(time.Second)); why == "" {
		t.Fatal("a standing refusal did not count for a later start")
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if why := hubRefusal(dir, time.Now().Add(time.Second)); why != "" {
		t.Fatalf("a refusal of a removed database counted for a later start: %q", why)
	}
}

// A hub its logon service starts while the refusal stands (same build, same unchanged
// database) exits at once with running.ExitRefused and writes nothing; another
// database, a changed one, or another build starts normally.
func TestDeclineRefusedHub(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "syre.db")
	if err := os.WriteFile(db, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &running.Service{Mechanism: running.Schtasks, Name: `\syre-hub`}
	if err := declineRefusedHub(dir, db, svc); err != nil {
		t.Fatalf("declined without a refusal: %v", err)
	}
	_ = noteHubRefusal(&hubProcess{home: dir}, db, discardLogger(), false, fmt.Errorf("%s: %w", db, sqlite.ErrIncompatibleSchema)) // the refusal, as the exit status
	marker := filepath.Join(running.RunDir(dir), "hub.refused")
	before, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	err = declineRefusedHub(dir, db, svc)
	var ex exitStatus
	if !errors.As(err, &ex) || ex.code != running.ExitRefused || ex.err != nil {
		t.Fatalf("decline: %#v", err)
	}
	if after, _ := os.ReadFile(marker); !bytes.Equal(before, after) {
		t.Fatalf("decline rewrote the refusal:\n%s\n%s", before, after)
	}
	if err := declineRefusedHub(dir, filepath.Join(dir, "other.db"), svc); err != nil {
		t.Fatalf("declined another database: %v", err)
	}
	if err := os.WriteFile(db, []byte("new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := declineRefusedHub(dir, db, svc); err != nil {
		t.Fatalf("declined a replaced database: %v", err)
	}
	// Another build: a refusal recorded under another schema checksum.
	if err := running.MarkRefused(dir, running.KindHub, "", running.Refused{Cause: running.RefusedSchema, Reason: "refused", Key: "another-build", Data: db}); err != nil {
		t.Fatal(err)
	}
	if err := declineRefusedHub(dir, db, svc); err != nil {
		t.Fatalf("declined for another build's refusal: %v", err)
	}
}

// syre status against this home's hub that refuses its database says why.
func TestStatusSaysWhyTheHubRefusedToStart(t *testing.T) {
	dir := isolateConfig(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	if err := recordLocalHub(strings.TrimPrefix(deadURL, "http://"), filepath.Join(dir, tokensFileName)); err != nil {
		t.Fatal(err)
	}
	_ = noteHubRefusal(&hubProcess{home: dir}, "", discardLogger(), false, fmt.Errorf("db: %w", sqlite.ErrIncompatibleSchema)) // the refusal, as the exit status
	_, err := runCmd(t, newStatusCmd())
	if err == nil || !strings.Contains(err.Error(), "it last refused to start") || !strings.Contains(err.Error(), "different Syre build") {
		t.Fatalf("status: %v", err)
	}
}
