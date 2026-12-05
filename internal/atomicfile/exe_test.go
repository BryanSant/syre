package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// sleeperEnv makes the test binary a process that runs until killed (a copy of it
// started from an aside path keeps that file's image in use).
const sleeperEnv = "SYRE_ATOMICFILE_TEST_SLEEP"

func TestMain(m *testing.M) {
	if os.Getenv(sleeperEnv) != "" {
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestReplaceExecutable(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "new"), filepath.Join(dir, "bin", "syred")
	if err := os.WriteFile(from, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	// What earlier replaces left that nothing uses: swept.
	for _, p := range []string{to + ".old", to + ".old-1a2b", to + ".new-99"} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(filepath.Dir(to), "syred.toml.old")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceExecutable(from, to); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(to); string(got) != "v2" {
		t.Fatalf("got %q", got)
	}
	if left := AsideFiles(to); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("swept another file's aside copy")
	}
}
