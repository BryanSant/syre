//go:build !windows

package chat

// mockHelperCommand is the command a stall directive runs: "inert" waits with no CPU and
// no I/O, "polling" keeps reading a file (I/O without CPU). The polling loop keeps a long
// sleep running beside it: between one probe's sleep and the next the shell would have no
// command, and a sample taken in that gap would see its node go idle and back to running,
// a job state change the hub counts as progress.
func mockHelperCommand(kind string) string {
	if kind == "polling" {
		return "sleep 3600 & while :; do read l < /proc/self/stat; sleep 1; done"
	}
	return "sleep 3600; true"
}

// mockHelperArgv runs the command in a shell under an outer one: the outer shell stands
// in for the agent process (the root syred samples under), the inner one is its command.
func mockHelperArgv(command string) []string {
	return []string{"sh", "-c", "sh -c '" + command + "'; true"}
}
