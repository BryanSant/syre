//go:build windows

package drivers

import (
	"os/exec"
	"strings"
	"testing"
)

// The cmd.exe mock echoes the line it read, not the unexpanded %USER_IN%.
func TestMockWindowsEchoesTheInputItRead(t *testing.T) {
	spec := (&MockDriver{}).BuildCommand(LaunchOptions{Prompt: "WAIT_INPUT"})
	cmd := exec.Command(spec.Binary, spec.Args...)
	cmd.Stdin = strings.NewReader("ship it\r\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mock: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "[MOCK:MILESTONE] Received input: ship it") {
		t.Fatalf("output lacks the input it read:\n%s", out)
	}
}

// BG_SHELL starts a background cmd.exe that runs a command.
func TestMockWindowsBackgroundShell(t *testing.T) {
	spec := (&MockDriver{}).BuildCommand(LaunchOptions{Prompt: "BG_SHELL=1"})
	script := strings.Join(spec.Args, " ")
	if !strings.Contains(script, `start /B cmd /c ping -n 2 127.0.0.1 >nul`) {
		t.Fatalf("no background shell in %q", script)
	}
	out, err := exec.Command(spec.Binary, spec.Args...).CombinedOutput()
	if err != nil {
		t.Fatalf("mock: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "[MOCK:TOOL] Started a background shell") || !strings.Contains(string(out), "[MOCK:SUMMARY]") {
		t.Fatalf("output:\n%s", out)
	}
}
