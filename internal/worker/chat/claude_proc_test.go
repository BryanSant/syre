package chat

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

func TestHelperCCExit(t *testing.T) {
	if os.Getenv("SYRE_FAKE_CC_EXIT") != "1" {
		return
	}
	fmt.Println(`{"type":"system"}`)
	fmt.Println(`{"type":"result","is_error":true,"result":"the classified error"}`)
	os.Exit(3)
}

// A claude/codex process that prints its last lines and exits at once keeps them: they
// are read after the exit is seen (as the engines do when they classify the exit), not
// lost to Wait closing the stdout pipe.
func TestCCExecLaunchKeepsStdoutAfterExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, err := ccExecLaunch(context.Background(), ccSpec{
		Binary: exe,
		Args:   []string{"-test.run=^TestHelperCCExit$"},
		Env:    append(os.Environ(), "SYRE_FAKE_CC_EXIT=1"),
		Dir:    t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := p.Wait(); code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	out, err := io.ReadAll(p.Stdout())
	if err != nil {
		t.Fatalf("reading stdout after the exit: %v", err)
	}
	if !strings.Contains(string(out), "the classified error") {
		t.Fatalf("stdout = %q; want the last lines", out)
	}
}
