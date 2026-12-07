package runbook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestParseOSRelease(t *testing.T) {
	id, like, v := ParseOSRelease([]byte("NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n"))
	if id != "ubuntu" || !slices.Equal(like, []string{"debian"}) || v != "24.04" {
		t.Fatalf("got %q %v %q", id, like, v)
	}
}

// TestLocalAppliesARunbook applies a small runbook on this machine with /bin/sh: a
// non-privileged step, then (when sudo -n works here) a privileged one that writes as
// root; then again, all satisfied. Linux only (runbook targets are).
func TestLocalAppliesARunbook(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runbook targets are Linux machines")
	}
	if testing.Short() {
		t.Skip("runs shell commands")
	}
	work := t.TempDir()
	marker := filepath.Join(work, "made")
	steps := []protocol.RunbookStep{
		step("make-file", "test -f "+marker, "host/make.sh"),
		{Kind: protocol.RunbookStepScript, Name: "times-out", Check: "test -f " + marker + ".slow", Apply: "host/slow.sh", TimeoutMS: 60_000},
	}
	scripts := []protocol.RunbookScript{
		script("host/make.sh", "#!/bin/sh\nset -e\necho \"step $"+EnvStep+" in $"+EnvDir+"\"\ntouch "+marker+"\n"),
		script("host/slow.sh", "touch "+marker+".slow\n"),
	}
	rootMarker := ""
	if err := exec.Command("sudo", "-n", "true").Run(); err == nil {
		rootMarker = filepath.Join(work, "root-made")
		steps = append(steps, protocol.RunbookStep{Kind: protocol.RunbookStepScript, Name: "as-root", Check: "test -f " + rootMarker + " && test \"$(stat -c %U " + rootMarker + ")\" = root",
			Apply: "host/root.sh", Privileged: true, TimeoutMS: 60_000})
		scripts = append(scripts, script("host/root.sh", "#!/bin/sh\nset -e\nid -u\ntouch "+rootMarker+"\n"))
		t.Cleanup(func() { _ = exec.Command("sudo", "-n", "rm", "-f", rootMarker).Run() }) // best effort: the temp dir goes anyway
	} else {
		t.Log("sudo -n is not allowed here: the privileged step is not exercised")
	}

	dir := filepath.Join(work, "scripts")
	res := Apply(context.Background(), &Local{Dir: dir}, steps, scripts, nil)
	if res.Outcome != protocol.RunbookSucceeded {
		t.Fatalf("result = %+v", res)
	}
	for _, s := range res.Steps {
		if s.Outcome != protocol.RunbookStepApplied {
			t.Fatalf("first pass: %+v", s)
		}
	}
	if !strings.Contains(res.Steps[0].Tail, "step make-file in "+dir) {
		t.Fatalf("tail = %q", res.Steps[0].Tail)
	}
	if rootMarker != "" && !strings.HasPrefix(res.Steps[2].Tail, "0\n") {
		t.Fatalf("root step did not run as root: %q", res.Steps[2].Tail)
	}
	st, err := os.Stat(filepath.Join(dir, "host", "make.sh"))
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("script mode = %v, %v", st, err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, %v", st, err)
	}

	res = Apply(context.Background(), &Local{Dir: dir}, steps, scripts, nil)
	for _, s := range res.Steps {
		if s.Outcome != protocol.RunbookStepSatisfied {
			t.Fatalf("second pass: %+v", s)
		}
	}

	// A privileged step where sudo would ask for a password fails before any step, and
	// says how to allow it.
	fakeSudo := filepath.Join(work, "sudo")
	if err := os.WriteFile(fakeSudo, []byte("#!/bin/sh\necho 'sudo: a password is required' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	priv := []protocol.RunbookStep{step("plain", "false", "host/make.sh"), {Kind: protocol.RunbookStepScript, Name: "root", Check: "false", Apply: "host/make.sh", Privileged: true, TimeoutMS: 1000}}
	res = Apply(context.Background(), &Local{Dir: dir, Sudo: fakeSudo}, priv, scripts[:1], nil)
	if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Error, "passwordless sudo") || !strings.Contains(res.Error, "/etc/sudoers.d/") {
		t.Fatalf("no sudo: %+v", res)
	}
	if res.Steps[0].Outcome != protocol.RunbookStepSkipped {
		t.Fatalf("a step ran without sudo: %+v", res.Steps[0])
	}
}

// TestLocalTimeout kills a script that runs over its timeout.
func TestLocalTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	l := &Local{Dir: dir}
	if err := l.Prepare(context.Background(), []protocol.RunbookScript{script("s.sh", "sleep 30\n")}); err != nil {
		t.Fatal(err)
	}
	out := l.Run(context.Background(), Cmd{Script: "s.sh", Timeout: 300_000_000})
	if !out.TimedOut || out.Exit != -1 {
		t.Fatalf("out = %+v", out)
	}
}
