package syrehome

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A process started inside the Syre home moves to the user's home directory; one
// started elsewhere stays where it is.
func TestLeaveHome(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	home := filepath.Join(t.TempDir(), ".syre")
	inside := filepath.Join(home, "run")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(inside)
	if to := LeaveHome(home); to != user {
		t.Fatalf("moved to %q, want %q", to, user)
	}
	if cwd, _ := os.Getwd(); !sameDirForTest(cwd, user) {
		t.Fatalf("cwd %q, want %q", cwd, user)
	}
	elsewhere := t.TempDir()
	t.Chdir(elsewhere)
	if to := LeaveHome(home); to != "" {
		t.Fatalf("moved to %q from outside the home", to)
	}
	if cwd, _ := os.Getwd(); !sameDirForTest(cwd, elsewhere) {
		t.Fatalf("cwd %q, want %q", cwd, elsewhere)
	}
}

func TestWithin(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".syre")
	for path, want := range map[string]bool{
		home:                                 true,
		filepath.Join(home, "app", "x"):      true,
		home + "-other":                      false,
		filepath.Dir(home):                   false,
		filepath.Join(home, "..", "sibling"): false,
	} {
		if got := Within(path, home); got != want {
			t.Errorf("Within(%q) = %v, want %v", path, got, want)
		}
	}
	if runtime.GOOS == "windows" && !Within(strings.ToUpper(home), home) {
		t.Error("Windows paths are case-insensitive")
	}
}

// sameDirForTest compares directories through symlinks (macOS's /var is /private/var).
func sameDirForTest(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return strings.EqualFold(ra, rb)
}
