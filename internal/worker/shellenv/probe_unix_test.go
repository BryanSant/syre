//go:build !windows

package shellenv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShellFromPasswd(t *testing.T) {
	f := filepath.Join(t.TempDir(), "passwd")
	content := "root:x:0:0:root:/root:/bin/sh\nalice:x:1001:1001:Alice:/home/alice:/bin/zsh\n"
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := shellFromPasswd(f, 1001); got != "/bin/zsh" {
		t.Errorf("shellFromPasswd(1001) = %q, want /bin/zsh", got)
	}
	if got := shellFromPasswd(f, 9999); got != "" {
		t.Errorf("shellFromPasswd(9999) = %q, want empty", got)
	}
}

func TestRunShellProbeLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	env, err := runShellProbe(ctx, "/bin/sh", []string{"-c", "export SYRE_PROBE_TEST=ok; " + probeScript("sh")})
	if err != nil {
		t.Fatalf("runShellProbe: %v", err)
	}
	if env["SYRE_PROBE_TEST"] != "ok" {
		t.Errorf("SYRE_PROBE_TEST = %q, want ok", env["SYRE_PROBE_TEST"])
	}
	if _, leaked := env[ProbeEnvVar]; leaked {
		t.Errorf("%s should be stripped from captured env", ProbeEnvVar)
	}
}
