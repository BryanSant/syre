package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// `syred uninstall` stops what syred deployed: each environment's units (as its state
// names them) are disabled and stopped, their files removed, the manager reloaded, and
// the releases deleted. A unit the state does not name is never touched.
func TestDecommission(t *testing.T) {
	t.Parallel()
	root, unitDir := filepath.Join(t.TempDir(), "deploys"), t.TempDir()
	units := map[string][]string{"staging": {UnitName("shop", "staging", "api")}, "production": {UnitName("shop", "production", "api"), UnitName("shop", "production", "web")}}
	for env, us := range units {
		e, err := environmentDir(root, "shop", env)
		if err != nil {
			t.Fatal(err)
		}
		if err := saveState(e, State{Project: "shop", Environment: env, Current: "rl1", Units: us}); err != nil {
			t.Fatal(err)
		}
		for _, u := range us {
			if err := os.WriteFile(filepath.Join(unitDir, u), []byte("[Unit]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	foreign := filepath.Join(unitDir, "syre-deploy-other.prod.api.service")
	if err := os.WriteFile(foreign, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Deployments(root); len(got) != 3 {
		t.Fatalf("deployments %v", got)
	}

	sd := newFakeSystemd()
	removed, err := Decommission(context.Background(), root, unitDir, sd)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 4 || !strings.Contains(strings.Join(removed, "\n"), "the deployed service syre-deploy-shop.production.web.service (stopped and disabled)") {
		t.Fatalf("removed %q", removed)
	}
	if sd.count("systemctl --user disable --now syre-deploy-shop.") != 3 || sd.count("systemctl --user daemon-reload") != 1 {
		t.Fatalf("calls %q", sd.calls)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the releases are still there: %v", err)
	}
	left, _ := os.ReadDir(unitDir)
	if len(left) != 1 || filepath.Join(unitDir, left[0].Name()) != foreign {
		t.Fatalf("unit files left %v", left)
	}

	// Nothing deployed: nothing to do.
	sd = newFakeSystemd()
	if removed, err := Decommission(context.Background(), root, unitDir, sd); err != nil || len(removed) != 0 || len(sd.calls) != 0 {
		t.Fatalf("again: %q %v %q", removed, err, sd.calls)
	}
}

// A unit that does not stop keeps its release on disk (it may still run from it).
func TestDecommissionKeepsWhatStillRuns(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "deploys")
	e, err := environmentDir(root, "shop", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveState(e, State{Units: []string{UnitName("shop", "staging", "api")}}); err != nil {
		t.Fatal(err)
	}
	sd := newFakeSystemd()
	sd.noManager = true
	removed, err := Decommission(context.Background(), root, t.TempDir(), sd)
	if err == nil || !strings.Contains(err.Error(), "kept "+root) || len(removed) != 0 {
		t.Fatalf("removed %q err %v", removed, err)
	}
	if _, err := os.Stat(e.state()); err != nil {
		t.Fatalf("the state went: %v", err)
	}
	if slices.Contains(sd.calls, "systemctl --user daemon-reload") {
		t.Fatal("reloaded")
	}
}
