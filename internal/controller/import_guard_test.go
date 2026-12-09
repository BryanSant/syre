package controller

import (
	"os/exec"
	"strings"
	"testing"
)

// goListImports runs go list over patterns and returns each listed package's imports
// (its tests' imports included when withTests).
func goListImports(t *testing.T, withTests bool, args ...string) map[string][]string {
	t.Helper()
	format := "{{.ImportPath}} {{join .Imports \" \"}}"
	if withTests {
		format += " {{join .TestImports \" \"}} {{join .XTestImports \" \"}}"
	}
	out, err := exec.Command("go", append([]string{"list", "-f", format}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	imports := map[string][]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			imports[fields[0]] = fields[1:]
		}
	}
	return imports
}

// inTree reports whether pkg is root or a package under it.
func inTree(pkg, root string) bool { return pkg == root || strings.HasPrefix(pkg, root+"/") }

// The controller is the composition root: no package under internal/ outside its own
// tree imports it (cmd/ does), and nothing the hub links in, other than the daemon's
// own tree, imports the daemon package (leaf libraries under it, such as
// internal/worker/digest, are not the daemon). Both sets come from go list, so a package
// split out of the controller (docs/design/modules.md, "Core packages") is guarded
// without being added to a list.
func TestHubImportBoundaries(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs go list")
	}
	const (
		mod        = "github.com/BryanSant/syre/"
		controller = mod + "internal/controller"
		worker     = mod + "internal/worker"
	)
	for pkg, imports := range goListImports(t, true, mod+"internal/...") {
		if inTree(pkg, controller) {
			continue
		}
		for _, imp := range imports {
			if inTree(imp, controller) {
				t.Errorf("%s imports %s: only cmd/ may import the controller", pkg, imp)
			}
		}
	}
	for pkg, imports := range goListImports(t, false, "-deps", controller) {
		if pkg == controller || inTree(pkg, worker) || !strings.HasPrefix(pkg, mod+"internal/") {
			continue
		}
		for _, imp := range imports {
			if imp == worker {
				t.Errorf("%s imports %s: a package the hub links in never depends on the daemon", pkg, imp)
			}
		}
	}
}
