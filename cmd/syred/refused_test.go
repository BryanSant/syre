package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker"
)

func refusalHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv(syrehome.StateDirEnv, "")
	t.Setenv(syrehome.Env, home)
	return home
}

var schtasks = &running.Service{Mechanism: running.Schtasks, Name: `\syred-box`}

// An invalid config is a refusal: syred records it with the file's stamp and exits with
// running.ExitRefused; its service's next start declines quietly while the file is
// unchanged, and runs once it was edited.
func TestAnInvalidConfigIsRefusedUntilItChanges(t *testing.T) {
	home := refusalHome(t)
	cfgPath := filepath.Join(home, "syred-box.toml")
	if err := os.WriteFile(cfgPath, []byte("sandbox = \"maybe\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := runOptions{configPath: cfgPath}
	cmd := newRunCmd()
	_, cfgErr := o.resolve(cmd.Flags())
	if cfgErr == nil {
		t.Fatal("the config is valid")
	}
	id := identify(cfgPath, nil)
	if !id.known || id.instance != "box" || id.home != home {
		t.Fatalf("identity %+v", id)
	}
	id.svc = schtasks
	err := refuseConfig(id, cfgPath, cfgErr, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var r running.Refusal
	if !errors.As(err, &r) || r.Err == nil || !strings.Contains(err.Error(), cfgPath) {
		t.Fatalf("refusal %v", err)
	}
	rec, ok := running.ReadRefused(home, running.KindSyred, "box")
	if !ok || rec.Cause != running.RefusedConfig || rec.Key != version || !pathutil.Equal(rec.Data, cfgPath) {
		t.Fatalf("recorded %+v (%v)", rec, ok)
	}

	before, _ := os.ReadFile(filepath.Join(running.RunDir(home), "syred-box.refused"))
	err = declineRefused(id, cfgPath, nil)
	if !errors.As(err, &r) || r.Err != nil {
		t.Fatalf("decline: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(running.RunDir(home), "syred-box.refused")); !bytes.Equal(before, after) {
		t.Fatal("the decline rewrote the refusal")
	}
	// Started by hand, it always tries.
	byHand := id
	byHand.svc = nil
	if err := declineRefused(byHand, cfgPath, nil); err != nil {
		t.Fatalf("declined a start by hand: %v", err)
	}
	// The config was edited: the service's next start runs.
	later := time.Now().Add(time.Minute)
	if err := os.WriteFile(cfgPath, []byte("sandbox = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cfgPath, later, later)
	if err := declineRefused(id, cfgPath, nil); err != nil {
		t.Fatalf("declined an edited config: %v", err)
	}
}

// A read error other than a missing file is not terminal: it is not recorded.
func TestATransientConfigErrorIsNoRefusal(t *testing.T) {
	err := &os.PathError{Op: "read", Path: "x", Err: errors.New("i/o error")}
	if terminalConfigError(err) {
		t.Fatal("an I/O error is terminal")
	}
	if !terminalConfigError(&os.PathError{Op: "open", Path: "x", Err: os.ErrNotExist}) || !terminalConfigError(errors.New("parse")) {
		t.Fatal("a missing or invalid config is not terminal")
	}
}

// Without a credential for a hub that requires one, the refusal stands until a
// credential file appears (`syred join`) or the config names another hub.
func TestNoCredentialIsRefusedUntilJoin(t *testing.T) {
	home := refusalHome(t)
	cfgPath := filepath.Join(home, "syred-box.toml")
	cfg := config.DefaultWorkerConfig()
	cfg.Name = "box"
	cfg.WorkerID = "0190a5d2-0000-7000-8000-000000000001"
	cfg.ControllerURL = "wss://hub.example/ws/worker"
	id := identify(cfgPath, &cfg)
	id.svc = schtasks
	err := refuse(id, running.Refused{Cause: running.RefusedNoCredential, Reason: worker.ErrCredentialRequired.Error(),
		Key: cfg.ControllerURL, Data: credentialPath(cfg)}, worker.ErrCredentialRequired, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !running.IsRefusal(err) || !errors.Is(err, worker.ErrCredentialRequired) || !strings.Contains(err.Error(), "syred join") {
		t.Fatalf("refusal %v", err)
	}
	if err := declineRefused(id, cfgPath, &cfg); !running.IsRefusal(err) {
		t.Fatalf("no decline while there is no credential: %v", err)
	}
	other := cfg
	other.ControllerURL = "wss://other.example/ws/worker"
	if err := declineRefused(id, cfgPath, &other); err != nil {
		t.Fatalf("declined for another hub: %v", err)
	}
	if err := worker.SaveCredential("", cfg.WorkerID, "secret-credential"); err != nil {
		t.Fatal(err)
	}
	if err := declineRefused(id, cfgPath, &cfg); err != nil {
		t.Fatalf("declined after join saved a credential: %v", err)
	}
	// syred status says why while it stands, and what changed once it does not.
	var out bytes.Buffer
	writeRefusal(&out, home, "box")
	if !strings.Contains(out.String(), "Refused") || !strings.Contains(out.String(), "has changed since") {
		t.Fatalf("status:\n%s", out.String())
	}
}

// `syred run` with an invalid config exits as a refusal and records it.
func TestRunWithAnInvalidConfigExitsRefused(t *testing.T) {
	home := refusalHome(t)
	cfgPath := filepath.Join(home, "syred.toml")
	if err := os.WriteFile(cfgPath, []byte("isolation = \"teleport\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := newRootCmd()
	root.SetArgs([]string{"run", "--config", cfgPath, "--log-file", filepath.Join(home, "logs", "syred.log")})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	if !running.IsRefusal(err) {
		t.Fatalf("run: %v", err)
	}
	if r, ok := running.ReadRefused(home, running.KindSyred, ""); !ok || r.Cause != running.RefusedConfig {
		t.Fatalf("refusal %+v %v", r, ok)
	}
	log, _ := os.ReadFile(filepath.Join(home, "logs", "syred.log"))
	if !strings.Contains(string(log), "syred exits:") {
		t.Fatalf("log: %s", log)
	}
}

// A run that ends with an error records why in its home (running.Exited), so `syred
// status`, `syre setup` and the hub that started it can say so; a refusal does not.
func TestRunThatFailsRecordsItsExit(t *testing.T) {
	home := refusalHome(t)
	cfgPath := filepath.Join(home, "syred.toml")
	if err := os.WriteFile(cfgPath, []byte("name = \"box\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(home, "logs-is-a-dir")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := newRootCmd()
	root.SetArgs([]string{"run", "--config", cfgPath, "--log-file", logDir})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	if err == nil || running.IsRefusal(err) {
		t.Fatalf("run: %v", err)
	}
	e, ok := running.ReadExited(home, running.KindSyred, "")
	if !ok || e.Code != 1 || !strings.Contains(e.Reason, "--log-file") || e.PID != os.Getpid() {
		t.Fatalf("exit %+v %v", e, ok)
	}
	var out bytes.Buffer
	writeFailure(&out, home, "", running.Failure{At: e.At, Code: e.Code, Reason: e.Reason})
	if !strings.Contains(out.String(), "Last exit  : status 1") {
		t.Fatalf("status:\n%s", out.String())
	}
}
