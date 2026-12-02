package chat

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/worker/shellenv"
)

func TestChatEnvInheritsShellEnv(t *testing.T) {
	restore := shellenv.SetDefault(shellenv.New(shellenv.Options{
		Base: func() []string {
			return []string{"PATH=/usr/bin", "SYRE_STATE_DIR=/daemon/state"}
		},
		Probe: func(_ context.Context) (map[string]string, string, error) {
			return map[string]string{
				"PATH":           "/opt/homebrew/bin:/usr/bin",
				"JAVA_HOME":      "/jdks/25",
				"SYRE_STATE_DIR": "/rc/should-not-win",
			}, "test", nil
		},
	}))
	defer restore()

	// ccBuildEnv (claude & codex) inherits shellenv and applies account overrides on top.
	env := ccBuildEnv(map[string]string{"JAVA_HOME": "/acct/jdk", "CLAUDE_CONFIG_DIR": "/acct/cfg"}, nil)
	if got := shellenv.LookupEnv(env, "PATH"); got != "/opt/homebrew/bin:/usr/bin" {
		t.Errorf("ccBuildEnv PATH = %q", got)
	}
	if got := shellenv.LookupEnv(env, "JAVA_HOME"); got != "/acct/jdk" {
		t.Errorf("ccBuildEnv JAVA_HOME = %q, want account override", got)
	}
	if got := shellenv.LookupEnv(env, "SYRE_STATE_DIR"); got != "/daemon/state" {
		t.Errorf("ccBuildEnv SYRE_STATE_DIR = %q, want daemon value", got)
	}
	if got := ccEnvValue(nil, "JAVA_HOME"); got != "/jdks/25" {
		t.Errorf("ccEnvValue JAVA_HOME = %q, want /jdks/25", got)
	}

	// MergeEnv(shellenv.Environ(), ...) (used by StartProc / ACP agents) inherits shellenv.
	acpEnv := MergeEnv(shellenv.Environ(), map[string]string{"SYRE_TASK_ID": "chat:1"})
	if got := shellenv.LookupEnv(acpEnv, "JAVA_HOME"); got != "/jdks/25" {
		t.Errorf("ACP env JAVA_HOME = %q, want /jdks/25", got)
	}
	if got := shellenv.LookupEnv(acpEnv, "SYRE_TASK_ID"); got != "chat:1" {
		t.Errorf("ACP env SYRE_TASK_ID = %q", got)
	}
}
