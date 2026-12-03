//go:build windows

package observe

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
	"golang.org/x/sys/windows"
)

const fileHolderHelperEnv = "SYRE_TEST_HOLD_LOCK_PATH"

// TestFileHolderHelperProcess is a helper subprocess invoked by TestFileHolderPIDs
// to hold an exclusive Win32 lock on a file until stdin closes.
func TestFileHolderHelperProcess(t *testing.T) {
	path := os.Getenv(fileHolderHelperEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open: %v\n", err)
		os.Exit(2)
	}
	defer f.Close()
	var ov windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
		fmt.Fprintf(os.Stderr, "lock: %v\n", err)
		os.Exit(3)
	}
	fmt.Println("READY")
	// Block until parent closes stdin.
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
	os.Exit(0)
}

func startLockHolder(t *testing.T, lockPath string) (int, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFileHolderHelperProcess$")
	cmd.Env = append(os.Environ(), fileHolderHelperEnv+"="+lockPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	cleanup := func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "READY\n" && line != "READY\r\n" {
		cleanup()
		t.Fatalf("helper not ready (line=%q err=%v)", line, err)
	}
	return cmd.Process.Pid, cleanup
}

type staticProcs struct {
	list []shells.Proc
}

func (s staticProcs) Snapshot() ([]shells.Proc, error) { return s.list, nil }
func (s staticProcs) Details(*shells.Proc)             {}
func (s staticProcs) Argv(int) []string                { return nil }

func TestFileHolderPIDs(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.lock")
	if got := fileHolderPIDs(missing); len(got) != 0 {
		t.Fatalf("missing file: got %v, want empty", got)
	}

	// File opened only by self should return empty (self PID is filtered out).
	selfOnly := filepath.Join(dir, "self.lock")
	f, err := os.Create(selfOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := fileHolderPIDs(selfOnly); len(got) != 0 {
		t.Fatalf("self-only file: got %v, want empty", got)
	}

	// Spawn two helper processes holding two distinct lock files in the same repo.
	agyDir := filepath.Join(dir, "agy")
	convDir := filepath.Join(agyDir, "conversations")
	presDir := filepath.Join(agyDir, "presence")
	if err := os.MkdirAll(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(presDir, 0o700); err != nil {
		t.Fatal(err)
	}

	lock1 := filepath.Join(presDir, "sess-1.lock")
	lock2 := filepath.Join(presDir, "sess-2.lock")
	pid1, stop1 := startLockHolder(t, lock1)
	defer stop1()
	pid2, stop2 := startLockHolder(t, lock2)
	defer stop2()

	if got := fileHolderPIDs(lock1); !slices.Contains(got, pid1) || slices.Contains(got, pid2) {
		t.Fatalf("lock1 holders: got %v, want %d (not %d)", got, pid1, pid2)
	}
	if got := fileHolderPIDs(lock2); !slices.Contains(got, pid2) || slices.Contains(got, pid1) {
		t.Fatalf("lock2 holders: got %v, want %d (not %d)", got, pid2, pid1)
	}

	// End-to-end AgySource.Discover with two agy.exe processes sharing the same CWD:
	// without OpenFiles, fileHolderPIDs must attribute each session to its exact PID.
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "sess-1.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "sess-2.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	src := &AgySource{
		Dirs: func() []AgyDir { return []AgyDir{{Dir: agyDir}} },
		Procs: staticProcs{list: []shells.Proc{
			{PID: pid1, Name: "agy.exe"},
			{PID: pid2, Name: "agy.exe"},
		}},
		Cwd:     func(int) string { return repoDir },
		ProcTTL: -1,
	}
	sessions, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	gotPID := map[string]int{}
	for _, s := range sessions {
		if !s.Alive {
			t.Fatalf("session %s expected Alive=true", s.ID)
		}
		gotPID[s.ID] = s.PID
	}
	if gotPID["sess-1"] != pid1 {
		t.Fatalf("sess-1 PID = %d, want %d", gotPID["sess-1"], pid1)
	}
	if gotPID["sess-2"] != pid2 {
		t.Fatalf("sess-2 PID = %d, want %d", gotPID["sess-2"], pid2)
	}
}
