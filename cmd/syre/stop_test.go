package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
)

// gonePID is a pid no process has (Linux and macOS cap pids far below it).
const gonePID = 1 << 30

func TestStopNotRunning(t *testing.T) {
	dir := isolateConfig(t)
	t.Setenv("SYRE_STATE_DIR", dir)
	var out bytes.Buffer
	if err := runStop(context.Background(), &out, true); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "hub: not running (Syre home "+dir+")") || !strings.Contains(got, "syred: not running") {
		t.Fatalf("output:\n%s", got)
	}
}

func TestStopRemovesRecordOfExitedHub(t *testing.T) {
	dir := isolateConfig(t)
	if _, err := running.Write(running.Record{Kind: running.KindHub, PID: gonePID, Start: "x", Home: dir}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runStop(context.Background(), &out, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no longer running") || !strings.Contains(out.String(), "hub: not running") {
		t.Fatalf("output:\n%s", out.String())
	}
	if l := running.List(dir, running.KindHub); len(l) != 0 {
		t.Fatalf("stale record kept: %+v", l)
	}
}

// fakeServiceControl records service starts.
type fakeServiceControl struct{ started []running.Service }

func (f *fakeServiceControl) Stop(context.Context, running.Service) error { return nil }
func (f *fakeServiceControl) Start(_ context.Context, s running.Service) error {
	f.started = append(f.started, s)
	return nil
}
func (f *fakeServiceControl) Runs(context.Context, running.Service, running.Entry) bool { return false }

// After `syre stop` stopped the hub's logon service, a `syre serve` by hand starts that
// service again instead of a second hub in the terminal.
func TestServeAfterStopStartsTheService(t *testing.T) {
	dir := isolateConfig(t)
	svc := running.Service{Mechanism: running.Launchd, Name: "dev.syre.hub"}
	if err := running.MarkStopped(dir, running.KindHub, svc); err != nil {
		t.Fatal(err)
	}
	fake := &fakeServiceControl{}
	prev := newServiceControl
	newServiceControl = func(io.Writer) (running.Services, error) { return fake, nil }
	t.Cleanup(func() { newServiceControl = prev })
	t.Setenv("XPC_SERVICE_NAME", "") // not run by launchd
	t.Setenv("INVOCATION_ID", "")

	var out bytes.Buffer
	hp, done, note, err := startHubProcessRecord(context.Background(), dir, "", &out)
	if !done || hp != nil || note != "" || err != nil {
		t.Fatalf("done %v hp %v note %q err %v", done, hp, note, err)
	}
	if len(fake.started) != 1 || fake.started[0] != svc || !strings.Contains(out.String(), "LaunchAgent dev.syre.hub") {
		t.Fatalf("started %v, out %q", fake.started, out.String())
	}
	if _, ok := running.ReadStopped(dir, running.KindHub); ok {
		t.Fatal("stop marker kept")
	}

	// Without a stopped service, serve records itself and runs here.
	hp, done, _, _ = startHubProcessRecord(context.Background(), dir, "", &out)
	if done || hp == nil {
		t.Fatal("serve did not run the hub")
	}
	hp.listening("127.0.0.1:9999")
	l := running.List(dir, running.KindHub)
	if len(l) != 1 || l[0].PID != os.Getpid() || l[0].URL != "http://127.0.0.1:9999" || l[0].Service != nil {
		t.Fatalf("record: %+v", l)
	}
	hp.cleanup()
	if l := running.List(dir, running.KindHub); len(l) != 0 {
		t.Fatalf("record kept after exit: %+v", l)
	}
}

// fakeOpenPorts is setup.Ports for runOpen.
type fakeOpenPorts map[int]setup.PortHolder

func (f fakeOpenPorts) Holder(_ context.Context, port int) setup.PortHolder { return f[port] }

// SYR-264ZE: with no hub.toml, `syre open` does not adopt a hub that does not accept
// this user's recovery key (another user's hub on the default port of a shared
// machine). It gives this user's hub the next free port and records it in hub.toml.
func TestOpenDoesNotAdoptAnotherUsersHub(t *testing.T) {
	dir := isolateConfig(t)
	// Another user's hub answers where this home would look for its hub (the default
	// port in real life; here a port the test recorded, since 8420 is not the test's to
	// take), and this user's recovery key does not open it.
	_, theirs := authHub(t)
	if err := writeTokensFile(setupHubTokens(dir), persistedTokens{RecoveryKey: "not-theirs"}); err != nil {
		t.Fatal(err)
	}
	if err := recordLocalHub(strings.TrimPrefix(theirs, "http://"), setupHubTokens(dir)); err != nil {
		t.Fatal(err)
	}
	port := portOfURL(t, theirs)
	prevPorts := openPorts
	openPorts = func(string) setup.Ports {
		return fakeOpenPorts{port: setup.PortOtherHub, setup.DefaultHubPort: setup.PortOtherHub, setup.DefaultHubPort + 1: setup.PortFree}
	}
	t.Cleanup(func() { openPorts = prevPorts })

	// Nothing of this home's answers on the port it moves to (a developer's own hub may
	// really listen on 8421).
	prevHealthy := hubHealthy
	hubHealthy = func(ctx context.Context, u string) bool {
		return !strings.HasSuffix(u, ":8421") && prevHealthy(ctx, u)
	}
	t.Cleanup(func() { hubHealthy = prevHealthy })

	errStub := errors.New("stub: no hub")
	var started bool
	opened := stubOpen(t, func(string, []string, string) error { started = true; return errStub })
	var out bytes.Buffer
	err := runOpen(context.Background(), &out, openOptions{})
	if !errors.Is(err, errStub) || !started {
		t.Fatalf("open should start this user's own hub: err %v started %v\n%s", err, started, out.String())
	}
	if len(*opened) != 0 {
		t.Fatalf("opened another user's hub: %v", *opened)
	}
	raw, rerr := os.ReadFile(setupHubConfig(dir))
	if rerr != nil || !strings.Contains(string(raw), `listen_addr = "127.0.0.1:8421"`) {
		t.Fatalf("hub.toml: %q %v", raw, rerr)
	}
	if !strings.Contains(out.String(), "another Syre hub") || !strings.Contains(out.String(), "127.0.0.1:8421") {
		t.Fatalf("open should say why the hub moved:\n%s", out.String())
	}
}

// This user's own hub on the default port, with no hub.toml, is used as before.
func TestOpenKeepsOwnHubWithoutConfig(t *testing.T) {
	dir := isolateConfig(t)
	base := localAuthHub(t, dir)
	prevPorts := openPorts
	openPorts = func(string) setup.Ports { return fakeOpenPorts{portOfURL(t, base): setup.PortOwnHub} }
	t.Cleanup(func() { openPorts = prevPorts })
	opened := stubOpen(t, nil)
	var out bytes.Buffer
	if err := runOpen(context.Background(), &out, openOptions{}); err != nil {
		t.Fatalf("open: %v\n%s", err, out.String())
	}
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], base+"/pair/") {
		t.Fatalf("opened %v", *opened)
	}
	if _, err := os.Stat(setupHubConfig(dir)); err == nil {
		t.Fatal("hub.toml written for this user's own hub")
	}
}

func setupHubTokens(dir string) string { return dir + string(os.PathSeparator) + tokensFileName }

func portOfURL(t *testing.T, u string) int {
	t.Helper()
	i := strings.LastIndexByte(u, ':')
	n := 0
	for _, c := range u[i+1:] {
		n = n*10 + int(c-'0')
	}
	if n == 0 {
		t.Fatalf("no port in %s", u)
	}
	return n
}
