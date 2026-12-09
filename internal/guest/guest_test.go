package guest

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Concurrent guest operations each keep the others' entries.
func TestUpdateRegistryConcurrent(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			errs <- UpdateRegistry(dir, func(r *Registry) error {
				r.Put(Entry{WorkerID: fmt.Sprintf("0195c8a2-0000-7000-8000-%012d", i), Kind: KindDocker, Target: fmt.Sprint(i)})
				return nil
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("UpdateRegistry: %v", err)
		}
	}
	reg, err := LoadRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(reg.All()); got != n {
		t.Fatalf("guests.json holds %d entries, want %d", got, n)
	}
}

func TestRegistryRoundTrip(t *testing.T) {
	dir := t.TempDir()
	reg, err := LoadRegistry(dir)
	if err != nil {
		t.Fatalf("LoadRegistry empty: %v", err)
	}
	if len(reg.All()) != 0 {
		t.Fatalf("expected empty registry, got %d", len(reg.All()))
	}

	e := Entry{
		WorkerID: "0195c8a2-0000-7000-8000-000000000001",
		Kind:     KindWSL,
		Target:   "Ubuntu-24.04",
		Exe:      "/home/bryan/.local/bin/syred",
		Name:     "pc-ubuntu",
		AddedAt:  time.Now().UTC().Truncate(time.Second),
	}
	reg.Put(e)
	if err := reg.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := filepath.Glob(filepath.Join(dir, "guests.json")); err != nil {
		t.Fatalf("glob: %v", err)
	}

	loaded, err := LoadRegistry(dir)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	got, ok := loaded.Get(e.WorkerID)
	if !ok {
		t.Fatalf("expected entry for %s", e.WorkerID)
	}
	if got.Kind != KindWSL || got.Target != "Ubuntu-24.04" || got.Exe != e.Exe {
		t.Fatalf("unexpected entry: %+v", got)
	}
	if byTarget, ok := loaded.FindByTarget(KindWSL, "ubuntu-24.04"); !ok || byTarget.WorkerID != e.WorkerID {
		t.Fatalf("FindByTarget failed: %+v, %v", byTarget, ok)
	}
	if !loaded.Delete(e.WorkerID) {
		t.Fatalf("expected Delete to return true")
	}
	if loaded.Delete(e.WorkerID) {
		t.Fatalf("expected second Delete to return false")
	}
}

func TestParseUname(t *testing.T) {
	cases := []struct {
		in       string
		wantOS   string
		wantArch string
		wantErr  bool
	}{
		{"Linux\nx86_64\n", "linux", "amd64", false},
		{"Linux\r\naarch64\r\n", "linux", "arm64", false},
		{"Darwin\narm64\n", "darwin", "arm64", false},
		{"Linux\n", "", "", true},
		{"FreeBSD\nx86_64\n", "", "", true},
		{"Linux\narmv7l\n", "", "", true},
	}
	for _, tc := range cases {
		goos, goarch, err := ParseUname(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseUname(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if goos != tc.wantOS || goarch != tc.wantArch {
			t.Errorf("ParseUname(%q) = (%q, %q), want (%q, %q)", tc.in, goos, goarch, tc.wantOS, tc.wantArch)
		}
	}
}

func TestIsInternalWSLDistro(t *testing.T) {
	if !isInternalWSLDistro("docker-desktop") || !isInternalWSLDistro("docker-desktop-data") || !isInternalWSLDistro("") {
		t.Fatal("expected internal docker-desktop distros and empty string to be filtered")
	}
	if isInternalWSLDistro("Ubuntu-24.04") || isInternalWSLDistro("Arch") {
		t.Fatal("expected user distros not to be filtered")
	}
}
