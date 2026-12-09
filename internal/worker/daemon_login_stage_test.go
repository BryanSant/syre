package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/config"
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

func TestSweepLoginStagesRemovesLeftovers(t *testing.T) {
	dir := t.TempDir()
	d := &Daemon{logger: discardLogger(), cfg: config.WorkerConfig{StateDir: dir}}
	stale := mkStage(t, dir)
	other := filepath.Join(dir, "spool")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}

	d.sweepLoginStages()

	if exists(stale) {
		t.Fatal("a staging directory left by an earlier syred survived the sweep")
	}
	if !exists(other) {
		t.Fatal("the sweep removed a directory that is not a staging directory")
	}
}
