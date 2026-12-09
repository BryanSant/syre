package procstat

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const line = "4242 (my (odd) cmd) S 1 4242 4242 34816 4250 4194560 100 0 0 0 250 50 0 0 20 0 3 0 987654 123456789 321 18446744073709551615"

func TestParse(t *testing.T) {
	s, ok := Parse([]byte(line + "\n"))
	if !ok {
		t.Fatal("not parsed")
	}
	want := Stat{PID: 4242, Comm: "my (odd) cmd", State: 'S', PPID: 1, PGID: 4242, TTY: 34816, TPGID: 4250,
		UTime: 250, STime: 50, StartTicks: 987654, RSSPages: 321}
	if s != want {
		t.Fatalf("Parse = %+v, want %+v", s, want)
	}
	if s.CPU() != 3*time.Second || s.Exited() {
		t.Fatalf("CPU %v exited %v", s.CPU(), s.Exited())
	}
	boot := time.Unix(1_700_000_000, 0)
	if got := s.Start(boot); !got.Equal(boot.Add(9876540 * time.Millisecond)) {
		t.Fatalf("Start = %v", got)
	}
	if !s.Start(time.Time{}).IsZero() {
		t.Fatal("Start without a boot time is not zero")
	}
	z, ok := Parse([]byte("1234 (syre) Z 1 1234 1234 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 9 0 987654"))
	if !ok || !z.Exited() || z.RSSPages != 0 || z.TPGID != -1 {
		t.Fatalf("zombie = %+v %v", z, ok)
	}
	for _, bad := range []string{"", "1 (short) S 0", "x (c) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5", "1 c S"} {
		if _, ok := Parse([]byte(bad)); ok {
			t.Errorf("Parse(%q) ok", bad)
		}
	}
}

func TestReadAndBootTime(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "4242", "stat"), []byte(line), 0o644)
	_ = os.WriteFile(filepath.Join(root, "stat"), []byte("cpu  1 2 3\nbtime 1700000000\nprocesses 9\n"), 0o644)
	if s, err := Read(root, 4242); err != nil || s.PID != 4242 {
		t.Fatalf("Read = %+v, %v", s, err)
	}
	if _, err := Read(root, 1); !os.IsNotExist(err) {
		t.Fatalf("Read of a missing pid = %v", err)
	}
	if got := BootTime(root); !got.Equal(time.Unix(1_700_000_000, 0)) {
		t.Fatalf("BootTime = %v", got)
	}
	if !BootTime(filepath.Join(root, "none")).IsZero() {
		t.Fatal("BootTime without a stat file is not zero")
	}
}
