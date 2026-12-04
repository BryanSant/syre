package install

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/running"
)

func TestServiceSuffixNamesServices(t *testing.T) {
	t.Setenv(ServiceSuffixEnv, "")
	if LaunchdLabel("") != "dev.syre.syred" || TaskName("x") != `\syred-x` || SystemdUnit("") != "syred.service" {
		t.Fatal("names changed without a suffix")
	}
	t.Setenv(ServiceSuffixEnv, " T9/k2 ")
	if got := LaunchdLabel(""); got != "dev.syre.syred.t9k2" {
		t.Fatalf("label %q", got)
	}
	if got := LaunchdLabel("box"); got != "dev.syre.syred.box.t9k2" {
		t.Fatalf("label %q", got)
	}
	if got := TaskName(""); got != `\syred-t9k2` {
		t.Fatalf("task %q", got)
	}
	if got := SystemdUnit("box"); got != "syred-box-t9k2.service" {
		t.Fatalf("unit %q", got)
	}
	if name, label := HubServiceNames(); name != "syre-hub-t9k2" || label != "dev.syre.hub.t9k2" {
		t.Fatalf("hub %q %q", name, label)
	}
	// The config file keeps its name: only service names change.
	in := &Installer{Env: Env{ConfigDir: "/h"}}
	if got := in.ConfigPath(""); got != filepath.Join("/h", "syred.toml") {
		t.Fatalf("config %q", got)
	}
	// Definitions pass the suffix on, so a hub run by its service names syred the same.
	if env := serviceEnv(map[string]string{}); env[ServiceSuffixEnv] != "t9k2" {
		t.Fatalf("env %v", env)
	}
}

func TestTaskRunsCommand(t *testing.T) {
	def := `<Task><Actions><Exec><Command>C:\Windows\System32\conhost.exe</Command>` +
		`<Arguments>--headless "C:\Program Files\Syre\syred.exe" run --config C:\Users\a\.syre\syred.toml</Arguments></Exec></Actions></Task>`
	exe := `C:\Program Files\Syre\syred.exe`
	if !taskRunsCommand(def, exe, []string{"run", "--config", `c:\users\a\.syre\syred.toml`}) {
		t.Fatal("the task's own command was not recognised")
	}
	// Another home's syred under the same task name.
	if taskRunsCommand(def, exe, []string{"run", "--config", `C:\var\dev\syred.toml`}) {
		t.Fatal("another home's syred was taken for the task's")
	}
	if taskRunsCommand(def, "", nil) || taskRunsCommand("<Task/>", exe, nil) {
		t.Fatal("matched without a command")
	}
}

// tableRunner answers commands from a table.
type tableRunner map[string]string

func (f tableRunner) Run(_ context.Context, _ string, name string, args ...string) (string, error) {
	key := name
	for _, a := range args {
		key += " " + a
	}
	out, ok := f[key]
	if !ok {
		return "", errNotFound
	}
	return out, nil
}

type notFound struct{}

func (notFound) Error() string { return "not found" }

var errNotFound = notFound{}

func TestServiceControlRunsMatchesPID(t *testing.T) {
	in := &Installer{Env: Env{UID: 501}, Runner: tableRunner{
		"launchctl print gui/501/dev.syre.hub":                         "state = running\n\tpid = 4242\n",
		"systemctl --user show syre-hub.service --property=MainPID":    "MainPID=77\n",
		"systemctl --user show syred-other.service --property=MainPID": "MainPID=0\n",
	}}
	c := ServiceControl{In: in}
	e := running.Entry{Record: running.Record{PID: 4242}}
	if !c.Runs(context.Background(), running.Service{Mechanism: running.Launchd, Name: "dev.syre.hub"}, e) {
		t.Fatal("launchd job running pid 4242 not recognised")
	}
	if c.Runs(context.Background(), running.Service{Mechanism: running.Launchd, Name: "dev.syre.syred"}, e) {
		t.Fatal("a job that is not loaded runs nothing")
	}
	e.PID = 77
	if !c.Runs(context.Background(), running.Service{Mechanism: running.Systemd, Name: "syre-hub.service"}, e) {
		t.Fatal("systemd MainPID not recognised")
	}
	if c.Runs(context.Background(), running.Service{Mechanism: running.Systemd, Name: "syred-other.service"}, e) {
		t.Fatal("an inactive unit runs nothing")
	}
}
