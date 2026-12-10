package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/worker"
)

// A --worker that is not a worker id (the content of an identity file, pasted) fails
// before anything is printed or removed, saying what a worker id is and where to find
// it; --all and --dry-run refuse the flags they exclude the same way.
func TestUninstallChecksItsArgumentsFirst(t *testing.T) {
	t.Parallel()
	const pasted = `{"id":"0193a5b2-7c4e-7d1f-9a2b-3c4d5e6f7a8b","os_machine_hash":"abc"}`
	for _, c := range []struct {
		o    uninstallOptions
		want string
	}{
		{uninstallOptions{workerID: pasted}, "its worker id is 0193a5b2-7c4e-7d1f-9a2b-3c4d5e6f7a8b"},
		{uninstallOptions{workerID: "mk7q2", hubID: "h"}, "a worker id is a UUID"},
		{uninstallOptions{all: true, name: "box"}, "--all removes every syred identity"},
		{uninstallOptions{all: true, workerID: "0193a5b2-7c4e-7d1f-9a2b-3c4d5e6f7a8b"}, "--all removes every syred identity"},
		{uninstallOptions{dryRun: true}, "--dry-run works with --all only"},
	} {
		var out bytes.Buffer
		err := runUninstall(context.Background(), &out, c.o)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: err %v, want %q", c.o, err, c.want)
		}
		if c.o.workerID != "" && !c.o.all && !errors.Is(err, worker.ErrInvalidWorkerID) {
			t.Errorf("%+v: %v is not ErrInvalidWorkerID", c.o, err)
		}
		if out.Len() != 0 {
			t.Errorf("%+v: printed %q before failing", c.o, out.String())
		}
	}
}

func TestUninstallAllArgs(t *testing.T) {
	t.Parallel()
	o := uninstallOptions{all: true, keepDeploys: true}
	if got := strings.Join(o.args(), " "); got != "uninstall --all --keep-deploys" {
		t.Errorf("args = %s", got)
	}
}
