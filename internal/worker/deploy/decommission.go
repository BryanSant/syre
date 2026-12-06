package deploy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/worker/guard"
)

// Decommission stops what syred deployed on this machine, for `syred uninstall`
// (docs/design/factory.md, "The applier"): every unit an environment under root runs
// (its state.json names them) is stopped and disabled, and its file in unitDir ("" the
// user's) removed; the user manager reloads; root (the release directories, their
// secrets files, the state) is deleted. Only units the state names are touched, never
// another syre-deploy-* unit of the account. Off Linux, and on a machine that never
// applied a deploy, there is nothing to do. It returns what it removed, one line each;
// what it could not do is in the error, and the rest is still done.
func Decommission(ctx context.Context, root, unitDir string, run Runner) ([]string, error) {
	if unitDir == "" {
		unitDir = defaultUnitDir()
	}
	if run == nil {
		run = NewRunner()
	}
	units := Deployments(root)
	var (
		removed []string
		errs    []error
	)
	for _, u := range units {
		if _, err := run.Run(ctx, "systemctl", "--user", "disable", "--now", u); err != nil {
			errs = append(errs, fmt.Errorf("stop deployed service %s: %w", u, err))
			continue
		}
		if unitDir != "" {
			if err := os.Remove(filepath.Join(unitDir, u)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
		}
		removed = append(removed, "the deployed service "+u+" (stopped and disabled)")
	}
	if len(removed) > 0 {
		if _, err := run.Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		// A service that may still run keeps its release: never delete what it runs.
		return removed, fmt.Errorf("%w (kept %s)", errors.Join(errs...), root)
	}
	if _, err := os.Stat(root); err == nil {
		if err := os.RemoveAll(root); err != nil {
			errs = append(errs, err)
		} else {
			removed = append(removed, root+" (deployed releases and their secrets)")
		}
	}
	return removed, errors.Join(errs...)
}

// Deployments lists the units syred deployed on this machine: each environment's under
// root, as its state names them (only syre-deploy-* service units).
func Deployments(root string) []string {
	envs, err := environments(root)
	if err != nil {
		return nil
	}
	var units []string
	for _, e := range envs {
		st, err := loadState(e)
		if err != nil {
			continue
		}
		for _, u := range st.Units {
			if guard.IsDeployUnit(u) && strings.HasSuffix(u, ".service") && !strings.ContainsAny(u, "/\\") {
				units = append(units, u)
			}
		}
	}
	slices.Sort(units)
	return slices.Compact(units)
}
