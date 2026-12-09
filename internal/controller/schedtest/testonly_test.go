package schedtest

import (
	"os/exec"
	"strings"
	"testing"
)

// The suite is a test rig: no package's non-test code may import it, so it never ships.
func TestOnlyTestsImportTheRig(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs go list")
	}
	const self = "github.com/BryanSant/syre/internal/controller/schedtest"
	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "github.com/BryanSant/syre/...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		for _, imp := range fields[min(1, len(fields)):] {
			if imp == self {
				t.Errorf("%s imports the scheduling eval rig outside its tests", fields[0])
			}
		}
	}
}
