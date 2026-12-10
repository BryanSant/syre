package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/install"
)

// argsRunner records the commands it is asked to run.
type argsRunner struct{ calls []string }

func (r *argsRunner) Run(_ context.Context, _ string, name string, args ...string) (string, error) {
	r.calls = append(r.calls, strings.Join(append([]string{name}, args...), " "))
	return "", nil
}

// `syre uninstall --purge` removes every syred identity on this account, as
// `syred uninstall --all` does, not only the one named after this host.
func TestSystemSyredPurgeRemovesEveryIdentity(t *testing.T) {
	t.Parallel()
	exe := filepath.Join(t.TempDir(), "syred")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &argsRunner{}
	s := SystemSyred{Installer: &install.Installer{Runner: r}, Runner: r, Exe: exe, Hostname: "box"}
	if err := s.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || r.calls[0] != exe+" uninstall --all" {
		t.Fatalf("ran %q, want %s uninstall --all", r.calls, exe)
	}
}
