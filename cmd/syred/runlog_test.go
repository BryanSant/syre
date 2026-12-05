package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/running"
)

// A daemon under a logon task or service has no visible stderr: an error that ends it
// during startup (here, another syred already holding its socket) must be in the log.
func TestWithRunLogLogsTheErrorThatEndsSyred(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "syred.log")
	o := &runOptions{logFile: path}
	boom := errors.New(`another syred is already listening on C:\x\run\w.sock`)
	err := withRunLog(o, func(logger *slog.Logger) error {
		logger.Info("guardrails")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	log := string(raw)
	if !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "syred exits: another syred is already listening") {
		t.Fatalf("log lacks the error:\n%s", log)
	}
	if i, j := strings.Index(log, "guardrails"), strings.Index(log, "syred exits"); i < 0 || j < i {
		t.Fatalf("log order:\n%s", log)
	}
}

func TestWithRunLogCleanExitLogsNoError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "syred.log")
	if err := withRunLog(&runOptions{logFile: path}, func(logger *slog.Logger) error {
		logger.Info(stopLine(nil))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "ERROR") || !strings.Contains(string(raw), "syred stopped") {
		t.Fatalf("log:\n%s", raw)
	}
}

func TestStopLineSaysWhy(t *testing.T) {
	cases := map[error]string{
		nil:                                      "syred stopped",
		context.Canceled:                         "syred stopped",
		running.ErrStopRequested:                 "syred stopped: a stop was requested",
		errors.New("terminated signal received"): "syred stopped: terminated signal received",
	}
	for cause, want := range cases {
		if got := stopLine(cause); !strings.HasPrefix(got, want) || (cause == nil && got != want) {
			t.Errorf("stopLine(%v) = %q, want %q", cause, got, want)
		}
	}
}
