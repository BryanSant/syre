//go:build linux

package check

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// The checks against a real systemd user unit: its journal is read by cursor (a failing
// line, redacted, with its signature), its state is judged by systemctl, and its health
// URL is probed; stopping it fails its unit check. Skips unless this machine has a
// systemd user manager (the unit is transient: it needs no lingering).
func TestChecksOfARealUnit(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a real unit under systemd")
	}
	if err := exec.Command("systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skipf("no systemd user manager: %v", err)
	}
	const pw = "hunter2-very-secret"
	unit := fmt.Sprintf("syre-check-test-%d.service", time.Now().UnixNano())
	script := `i=0; while true; do i=$((i+1)); echo "tick $i"; echo "panic: boom $i at /tmp/run$i/x password ` + pw + `"; sleep 0.3; done`
	if out, err := exec.Command("systemd-run", "--user", "--unit="+unit, "--quiet", "/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Skipf("systemd-run: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("systemctl", "--user", "stop", unit).Run() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)

	deps := []wdeploy.Deployed{{Dir: t.TempDir(), Project: "shop", Environment: "staging", ReleaseID: "rel-1", ReleaseSID: "rl1",
		Since: time.Now().Add(-time.Second), Services: []wdeploy.DeployedService{{
			DeployService: protocol.DeployService{Name: "api", Logs: []string{"panic:"},
				Health: &protocol.DeployHealth{HTTP: srv.URL, IntervalMS: 2000, TimeoutMS: 1000}},
			Unit: unit, SecretValues: []string{pw}}}}}
	var mu sync.Mutex
	var sent []protocol.CheckReport
	c := NewChecker(func() ([]wdeploy.Deployed, error) { return deps, nil }, wdeploy.NewRunner(), func(r protocol.CheckReport) {
		mu.Lock()
		sent = append(sent, r)
		mu.Unlock()
	}, slog.New(slog.DiscardHandler))
	find := func(ok func(protocol.CheckReport) bool) (protocol.CheckReport, bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range sent {
			if ok(r) {
				return r, true
			}
		}
		return protocol.CheckReport{}, false
	}
	waitReport := func(what string, ok func(protocol.CheckReport) bool) protocol.CheckReport {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			c.Tick(context.Background(), time.Now())
			if r, found := find(ok); found {
				return r
			}
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("no %s report; sent %+v", what, sent)
		return protocol.CheckReport{}
	}

	logFail := waitReport("log failing", func(r protocol.CheckReport) bool {
		return r.Kind == protocol.CheckLog && r.State == protocol.CheckFailing
	})
	if logFail.Signature != "panic: boom <n> at /tmp/*/x password "+redact.Mark || !strings.HasPrefix(logFail.Detail, "panic: boom ") ||
		strings.Contains(logFail.Detail+logFail.LogTail+logFail.Signature, pw) || !strings.Contains(logFail.LogTail, "panic: boom ") {
		t.Fatalf("log failure %+v", logFail)
	}
	c.mu.Lock()
	cursor := c.envs[deps[0].Dir].Cursors[unit]
	c.mu.Unlock()
	if cursor == "" {
		t.Fatal("journalctl --show-cursor gave no cursor to read on from")
	}
	waitReport("unit ok", func(r protocol.CheckReport) bool { return r.Kind == protocol.CheckUnit && r.State == protocol.CheckOK })
	waitReport("health ok", func(r protocol.CheckReport) bool {
		return r.Kind == protocol.CheckHealth && r.State == protocol.CheckOK
	})
	// The same failure printed again is not reported again.
	for range 5 {
		c.Tick(context.Background(), time.Now())
		time.Sleep(150 * time.Millisecond)
	}
	mu.Lock()
	n := 0
	for _, r := range sent {
		if r.Kind == protocol.CheckLog && r.State == protocol.CheckFailing {
			n++
		}
	}
	mu.Unlock()
	if n != 1 {
		t.Fatalf("one failure reported %d times", n)
	}

	if out, err := exec.Command("systemctl", "--user", "stop", unit).CombinedOutput(); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	down := waitReport("unit failing", func(r protocol.CheckReport) bool {
		return r.Kind == protocol.CheckUnit && r.State == protocol.CheckFailing
	})
	if !strings.Contains(down.Detail, unit+" is ") || strings.Contains(down.LogTail, pw) {
		t.Fatalf("unit down %+v", down)
	}
	waitReport("log ok", func(r protocol.CheckReport) bool { return r.Kind == protocol.CheckLog && r.State == protocol.CheckOK })
}
