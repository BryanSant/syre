package main

import (
	"os/exec"
	"strings"
	"testing"
)

// syred runs on every machine: it must not link the hub (internal/controller and the
// embedded web UI with it). What it shares with the hub, such as the load maths its tray
// shows, lives in small packages both import.
func TestSyredDoesNotLinkTheHub(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs go list")
	}
	out, err := exec.Command("go", "list", "-deps", "github.com/BryanSant/syre/cmd/syred").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for dep := range strings.FieldsSeq(string(out)) {
		if dep == "github.com/BryanSant/syre/internal/controller" {
			t.Fatal("syred depends on internal/controller")
		}
	}
}
