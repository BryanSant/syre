package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// launchdScript is a launchctl whose bootstrap fails for the first bootstrapFails calls
// (as launchd does while it is still unloading the previous job) and whose print reports
// the label loaded for the first loadedPrints calls after each bootout.
type launchdScript struct {
	calls          []string
	bootstrapFails int
	loadedPrints   int
	printsLeft     int
}

func (l *launchdScript) Run(_ context.Context, _ string, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	l.calls = append(l.calls, line)
	switch {
	case strings.HasPrefix(line, "launchctl bootstrap"):
		if l.bootstrapFails > 0 {
			l.bootstrapFails--
			return "Bootstrap failed: 5: Input/output error", errors.New("exit status 5: Bootstrap failed: 5: Input/output error")
		}
	case strings.HasPrefix(line, "launchctl bootout"):
		l.printsLeft = l.loadedPrints
	case strings.HasPrefix(line, "launchctl print"):
		if l.printsLeft > 0 {
			l.printsLeft--
			return "state = running", nil
		}
		return "", errors.New("exit status 113: Could not find service")
	}
	return "", nil
}

func (l *launchdScript) count(prefix string) int {
	n := 0
	for _, c := range l.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func scriptedInstaller(t *testing.T, l *launchdScript) (*Installer, *[]time.Duration) {
	t.Helper()
	in, _ := testInstaller(t)
	in.Runner = l
	var slept []time.Duration
	in.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	return in, &slept
}

func TestLaunchdBootstrapLoadsAtOnceWhenLaunchdIsReady(t *testing.T) {
	l := &launchdScript{}
	in, slept := scriptedInstaller(t, l)
	if err := in.launchdBootstrap(context.Background(), "dev.syre.hub", "/p/dev.syre.hub.plist"); err != nil {
		t.Fatal(err)
	}
	if len(l.calls) != 1 || len(*slept) != 0 {
		t.Fatalf("calls %v, slept %v", l.calls, *slept)
	}
}

func TestLaunchdBootstrapRetriesWhileThePreviousJobIsStillUnloading(t *testing.T) {
	// SYR-APH9M: bootstrap fails with 5 twice while launchd still holds the label for
	// three polls; the third bootstrap loads it.
	l := &launchdScript{bootstrapFails: 2, loadedPrints: 3}
	in, slept := scriptedInstaller(t, l)
	if err := in.launchdBootstrap(context.Background(), "dev.syre.hub", "/p/dev.syre.hub.plist"); err != nil {
		t.Fatal(err)
	}
	if got := l.count("launchctl bootstrap gui/"); got != 3 {
		t.Fatalf("bootstraps %d: %v", got, l.calls)
	}
	if l.count("launchctl bootout gui/") != 2 || l.count("launchctl print gui/") < 4 {
		t.Fatalf("did not unload and wait before retrying: %v", l.calls)
	}
	// Each retry waited for the label to go (polls) and then backed off.
	if len(*slept) == 0 {
		t.Fatal("no backoff")
	}
	if !strings.Contains(in.Out.(interface{ String() string }).String(), "on attempt 3") {
		t.Errorf("output: %s", in.Out)
	}
}

func TestLaunchdBootstrapGivesUpWithAClearError(t *testing.T) {
	l := &launchdScript{bootstrapFails: 99}
	in, _ := scriptedInstaller(t, l)
	err := in.launchdBootstrap(context.Background(), "dev.syre.hub", "/p/dev.syre.hub.plist")
	if err == nil || !strings.Contains(err.Error(), "Bootstrap failed: 5") || !strings.Contains(err.Error(), "tried 5 times") {
		t.Fatalf("err %v", err)
	}
	if got := l.count("launchctl bootstrap gui/"); got != launchdBootstrapAttempts {
		t.Fatalf("bootstraps %d", got)
	}
}

func TestLaunchdBootstrapStopsWhenCancelled(t *testing.T) {
	l := &launchdScript{bootstrapFails: 99, loadedPrints: 1000}
	in, _ := scriptedInstaller(t, l)
	ctx, cancel := context.WithCancel(context.Background())
	in.Sleep = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }
	err := in.launchdBootstrap(ctx, "dev.syre.hub", "/p/dev.syre.hub.plist")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestHubLogonServiceSurvivesABootstrapRace(t *testing.T) {
	l := &launchdScript{bootstrapFails: 1, loadedPrints: 2}
	in, _ := scriptedInstaller(t, l)
	in.GOOS = "darwin"
	if err := in.InstallLogonService(context.Background(), hubService(in.Env.Home)); err != nil {
		t.Fatal(err)
	}
	if l.count("launchctl bootstrap gui/") != 2 {
		t.Fatalf("calls %v", l.calls)
	}
}
