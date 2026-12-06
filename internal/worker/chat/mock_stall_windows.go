//go:build windows

package chat

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// mockHelperCommand is the command a stall directive runs: "inert" waits with no CPU and
// no I/O (waitfor on a signal nobody sends; its name is unique, as two waitfor processes
// cannot wait on one signal), "polling" pings the loopback (I/O).
func mockHelperCommand(kind string) string {
	if kind == "polling" {
		return "ping -n 3600 127.0.0.1"
	}
	return fmt.Sprintf("waitfor /t 3600 SyreMock%d", mockSignalN.Add(1)+int64(os.Getpid())*1000)
}

var mockSignalN atomic.Int64

// mockHelperArgv runs the command in a shell under an outer one: the outer cmd stands in
// for the agent process (the root syred samples under), the inner one is its command.
func mockHelperArgv(command string) []string {
	return append([]string{"cmd", "/c", "cmd", "/c"}, strings.Fields(command)...)
}
