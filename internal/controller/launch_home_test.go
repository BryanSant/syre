//go:build !windows

package controller

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/syrehome"
)

// fakeSyredScript records each command's arguments and environment in $FAKE_SYRED_OUT/<subcommand>
// and answers `syred id` with localID.
const fakeSyredScript = `#!/bin/sh
{ printf 'ARGS'; for a in "$@"; do printf ' %s' "$a"; done; echo; env; } > "$FAKE_SYRED_OUT/$1"
[ "$1" = id ] && echo ` + localID + `
exit 0
`

// A hub started with its own home (SYRE_HOME=<dev>) queries, installs and runs this
// machine's syred without it: no $SYRE_HOME, $SYRE_CONFIG_DIR or --home, so syred keeps
// ~/.syre (SYR-9CXHJ). Only the explicit syred home (hub.yaml syred_home / $SYRED_HOME)
// reaches it, as its $SYRE_HOME.
func TestLocalSyredNeverGetsTheHubsHome(t *testing.T) {
	for _, tc := range []struct {
		name, syredHome string
	}{
		{"default", ""},
		{"explicit syred home", filepath.Join(t.TempDir(), "syred-home")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			exe := filepath.Join(bin, "syred")
			if err := os.WriteFile(exe, []byte(fakeSyredScript), 0o755); err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			t.Setenv("FAKE_SYRED_OUT", out)
			hubHome := filepath.Join(t.TempDir(), "dev-hub")
			t.Setenv(syrehome.Env, hubHome)
			t.Setenv(syrehome.ConfigDirEnv, hubHome)
			t.Setenv(syrehome.SyredHomeEnv, "/must/not/leak")

			lt := newLaunchTest(t)
			// The real launcher's runner and child start (what `syre serve` uses), with the
			// fake syred binary.
			real := newLauncher(tc.syredHome)
			l := lt.srv.launch
			l.runner, l.startChild, l.syredHome = real.runner, real.startChild, real.syredHome
			l.findSyred = func() string { return exe }
			l.dryRun = true
			l.connectTimeout = 300 * time.Millisecond

			if code, body := lt.do(t, http.MethodPost, "/api/workers/local"); code != http.StatusAccepted {
				t.Fatalf("add local: %d %s", code, body)
			}
			for _, sub := range []string{"id", "install", "run"} {
				path := filepath.Join(out, sub)
				waitFor(t, 5*time.Second, "syred "+sub, func() bool { _, err := os.Stat(path); return err == nil })
				var rec string
				waitFor(t, 5*time.Second, "syred "+sub+" record", func() bool {
					b, _ := os.ReadFile(path)
					rec = string(b)
					return strings.Contains(rec, "FAKE_SYRED_OUT=")
				})
				args, env, _ := strings.Cut(rec, "\n")
				if strings.Contains(args, "--home") {
					t.Errorf("syred %s got --home: %s", sub, args)
				}
				var home []string
				for _, kv := range strings.Split(env, "\n") {
					switch {
					case strings.HasPrefix(kv, syrehome.Env+"="):
						home = append(home, kv)
					case strings.HasPrefix(kv, syrehome.ConfigDirEnv+"="), strings.HasPrefix(kv, syrehome.SyredHomeEnv+"="):
						t.Errorf("syred %s got the hub's %s", sub, kv)
					}
				}
				var want []string
				if tc.syredHome != "" {
					want = []string{syrehome.Env + "=" + tc.syredHome}
				}
				if strings.Join(home, ",") != strings.Join(want, ",") {
					t.Errorf("syred %s: %q, want %q", sub, home, want)
				}
			}
		})
	}
}
