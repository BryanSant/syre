package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func writeMB(t *testing.T, path string, mb int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, mb<<20)
	for i := range buf {
		buf[i] = byte(i) // not all zeros: no sparse file
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSyreDiskTargetsNestedAndMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "home", ".syre")
	inner := filepath.Join(state, "work", ".syre") // a work root inside the state dir
	other := filepath.Join(dir, "src", ".syre")
	for _, d := range []string{inner, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	all := func(string) bool { return true }
	got := syreDiskTargets([]string{inner, state, other, other, filepath.Join(dir, "missing", ".syre"), ""}, all)
	if want := []string{state, other}; !slices.Equal(got, want) && !slices.Equal(got, []string{other, state}) {
		t.Fatalf("targets %v, want %v", got, want)
	}
	if got := syreDiskTargets([]string{state}, func(string) bool { return false }); len(got) != 0 {
		t.Fatalf("off the root volume: %v", got)
	}
}

func TestMeasureSyreDiskSumsFilesOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMB(t, filepath.Join(dir, "checkouts", "s1", "repo", "a.bin"), 3)
	writeMB(t, filepath.Join(dir, "clones", "r1", "b.bin"), 2)
	if runtime.GOOS != "windows" {
		// A clone's hard-linked objects take their space once.
		if err := os.Link(filepath.Join(dir, "clones", "r1", "b.bin"), filepath.Join(dir, "checkouts", "s1", "b.bin")); err != nil {
			t.Fatal(err)
		}
	}
	r := measureSyreDisk(context.Background(), []string{dir}, syreDiskBudget)
	if r.partial || r.mb < 5 || r.mb > 6 {
		t.Fatalf("reading %+v, want 5 MB", r)
	}
	// Out of budget at once: a lower bound, marked partial.
	for i := range 600 {
		if err := os.WriteFile(filepath.Join(dir, "clones", "r1", "f"+string(rune('a'+i%26))+string(rune('a'+i/26))), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if r := measureSyreDisk(context.Background(), []string{dir}, 0); !r.partial {
		t.Fatalf("no budget: %+v", r)
	}
}
