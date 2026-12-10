//go:build !windows

package launch

import (
	"bufio"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A tree is waited for until every process of it has exited, not only its leader: a
// helper the leader started still runs (and holds its files) after the leader is gone,
// until Kill reaches it.
func TestTreeWaitsForEveryProcessOfTheTree(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & echo $!; wait")
	SetGroup(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	helper, _ := strconv.Atoi(strings.TrimSpace(line))
	t.Cleanup(func() { _ = syscall.Kill(helper, syscall.SIGKILL) })
	tree := TreeOf(cmd)

	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if tree.Wait(200 * time.Millisecond) {
		t.Fatal("Wait returned with the leader's helper still running")
	}
	tree.Kill()
	if !tree.Wait(5 * time.Second) {
		t.Fatal("the tree still runs after Kill")
	}
	if err := syscall.Kill(helper, 0); err == nil {
		t.Fatalf("helper %d still exists after Wait", helper)
	}
}
