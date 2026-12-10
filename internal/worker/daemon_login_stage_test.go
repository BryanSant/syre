package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

func mkStage(t *testing.T, dir string) string {
	t.Helper()
	stage, err := os.MkdirTemp(dir, loginStagePattern)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "credentials.json"), []byte(`{"token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return stage
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A sign-in ended by shutdown sends no event; its staging directory (which can hold
// OAuth tokens) is removed anyway.
func TestShutdownLoginRemovesStagingDirs(t *testing.T) {
	dir := t.TempDir()
	d := &Daemon{logger: discardLogger(), cfg: config.WorkerConfig{StateDir: dir}}
	stage := mkStage(t, dir)
	d.subscriptionStages.put(subscriptionStage{loginID: "l1", accountID: "a1", stageDir: stage})

	d.shutdownLogin()

	if exists(stage) {
		t.Fatal("the staging directory survived shutdown")
	}
	if _, ok := d.subscriptionStages.getByAccount("a1"); ok {
		t.Fatal("the stage is still registered")
	}
}

// exitedPID is the id of a process that has exited.
func exitedPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// stageAndSlot makes a sign-in stage and a task's credential slot in a run's directory,
// as that run's syred makes them.
func stageAndSlot(t *testing.T, run string) []string {
	t.Helper()
	stage, slot := filepath.Join(run, ".syre-auth-login-1"), filepath.Join(run, ".syre-auth-t1-2")
	for _, d := range []string{stage, slot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "credentials.json"), []byte(`{"token":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{stage, slot}
}

// Two syreds share one state directory (a host and a container sharing its home). One
// that starts keeps the other's sign-in stages and credential slots, live or left by a
// killed run; a killed run's are removed at its own identity's next start, and a live
// run's never.
func TestSyredsSharingAStateDirKeepEachOthersStagesAndSlots(t *testing.T) {
	state := t.TempDir()
	parentA, parentB := filepath.Join(state, "tmp", "m-a"), filepath.Join(state, "tmp", "m-b")
	liveB := stageAndSlot(t, filepath.Join(parentB, "run-"+strconv.Itoa(os.Getppid())))
	deadB := stageAndSlot(t, filepath.Join(parentB, "run-"+strconv.Itoa(exitedPID(t))))
	t.Cleanup(func() { _ = scratch.Release() })

	// Syred A starts and begins a sign-in: its stage is in its own run's directory.
	if _, err := scratch.Own(parentA); err != nil {
		t.Fatal(err)
	}
	a := NewDaemon(config.WorkerConfig{WorkerID: "m-a", Name: "a", StateDir: state}, drivers.NewRegistry(), discardLogger())
	if err := a.prepareSubscriptionOnboarding(&protocol.AgentLoginStart{Provider: "mock", LoginID: "l1"}); err != nil {
		t.Fatal(err)
	}
	st, ok := a.subscriptionStages.getByAccount("subscription-stage-l1")
	if !ok {
		t.Fatal("the sign-in has no stage")
	}
	runA := scratch.Dir()
	if !strings.HasPrefix(st.stageDir, runA+string(filepath.Separator)) {
		t.Fatalf("the sign-in's stage %s is outside syred A's scratch directory %s", st.stageDir, runA)
	}
	for _, d := range append(liveB, deadB...) {
		if !exists(d) {
			t.Errorf("syred A's start removed syred B's %s", d)
		}
	}

	// Syred A is killed (no Release); syred B restarts while A's sign-in stage remains.
	if _, err := scratch.Own(parentB); err != nil {
		t.Fatal(err)
	}
	NewDaemon(config.WorkerConfig{WorkerID: "m-b", Name: "b", StateDir: state}, drivers.NewRegistry(), discardLogger())
	if !exists(st.stageDir) {
		t.Error("syred B's start removed syred A's sign-in stage")
	}
	for _, d := range liveB {
		if !exists(d) {
			t.Errorf("syred B's start removed its live run's %s", d)
		}
	}
	for _, d := range deadB {
		if exists(d) {
			t.Errorf("syred B's start kept its killed run's %s", d)
		}
	}

	// Syred A's next start removes what its killed run left (this test's process id
	// stands in for a run before the restart).
	if _, err := scratch.Own(parentA); err != nil {
		t.Fatal(err)
	}
	if exists(st.stageDir) {
		t.Error("syred A's next start kept its killed run's sign-in stage")
	}
}
