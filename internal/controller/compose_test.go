package controller

import (
	"os/exec"
	"strings"
	"testing"
)

// domainPackages are the factory domains' packages (docs/design/modules.md). A new
// domain adds its packages here.
var domainPackages = []string{
	"internal/events",
	"internal/fleet",
	"internal/alert",
	"internal/alert/alerthttp",
	"internal/sigv4",
	"internal/blob",
	"internal/blob/blobhttp",
	"internal/gcpauth",
	"internal/decision",
	"internal/deploy",
	"internal/deploy/spec",
	"internal/deploy/gitops",
	"internal/deploy/deployhttp",
	"internal/incident",
	"internal/incident/signature",
	"internal/incident/incidenthttp",
	"internal/maintenance",
	"internal/maintenance/probe",
	"internal/maintenance/maintenancehttp",
	"internal/githost",
	"internal/githost/githosthttp",
	"internal/githost/githostssh",
	"internal/githost/githostapi",
	"internal/pipeline",
	"internal/pipeline/spec",
	"internal/pipeline/pipelinehttp",
	"internal/oci",
	"internal/registry",
	"internal/registry/registryhttp",
	"internal/registry/registryapi",
	"internal/runbook",
	"internal/runbook/spec",
	"internal/runbook/runbookhttp",
	"internal/snapshot",
	"internal/snapshot/snapshothttp",
	"internal/review",
	"internal/review/reviewhttp",
	"internal/provenance",
	"internal/provenance/provenancehttp",
	"internal/worker/hublink",
	"internal/worker/blob",
	"internal/worker/check",
	"internal/worker/deploy",
	"internal/worker/githost",
	"internal/worker/maintenance",
	"internal/worker/pipeline",
	"internal/worker/runbook",
	"internal/worker/snapshot",
}

// What a domain package never depends on: the hub's monolith, the god store and its
// SQLite implementation (a domain's own sql package may use the latter's schema hook,
// not its store), and the daemon.
var forbiddenDeps = []string{
	"internal/controller",
	"internal/store",
	"internal/store/sqlite",
	"internal/worker",
}

// Domains reach the hub only through the contracts they declare: none of their packages
// imports, directly or not, the controller, the god store or the daemon.
func TestDomainsDoNotDependOnTheHub(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs go list")
	}
	const mod = "github.com/BryanSant/syre/"
	args := []string{"list", "-deps", "-f", "{{.ImportPath}} {{join .Deps \" \"}}"}
	for _, p := range domainPackages {
		args = append(args, mod+p)
	}
	out, err := exec.Command("go", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	deps := map[string]map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		set := map[string]bool{}
		for _, d := range fields[1:] {
			set[d] = true
		}
		deps[fields[0]] = set
	}
	for _, p := range domainPackages {
		got, ok := deps[mod+p]
		if !ok {
			t.Fatalf("go list did not list %s", p)
		}
		for _, f := range forbiddenDeps {
			if got[mod+f] {
				t.Errorf("%s depends on %s", p, f)
			}
		}
	}
}
