package deploy

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// A secrets file reads back to the values written, whatever they hold.
func TestSecretValuesRoundTrip(t *testing.T) {
	in := protocol.SecretValues{"A": `it's $HOME "q" \n`, "B": "plain value", "C": "two\nlines", "D": "back`tick"}
	text, err := envFile(in)
	if err != nil {
		t.Fatal(err)
	}
	got := parseSecretValues(text)
	want := []string{in["A"], in["B"], in["C"], in["D"]}
	if !slices.Equal(got, want) {
		t.Fatalf("parsed %q, want %q (file %q)", got, want, text)
	}
}

// Deployed reads what runs in each environment from the state files and manifests:
// the current release's services with their units and secret values, an operation in
// progress as busy; an environment that runs nothing is not listed.
func TestDeployedListsCurrentReleases(t *testing.T) {
	root := t.TempDir()
	a := NewApplier(Config{Root: root, UnitDir: t.TempDir(), Runner: &fakeSystemd{}})
	since := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	e, err := environmentDir(root, "Shop App", "staging")
	if err != nil {
		t.Fatal(err)
	}
	sv := protocol.DeployService{Name: "api", Kind: protocol.ServiceBinary, Artifact: protocol.DeployArtifact{Name: "api"},
		Run: "{bin}", Logs: []string{"panic:"}, SecretSet: "api",
		Health: &protocol.DeployHealth{HTTP: "http://127.0.0.1:8080/healthz", IntervalMS: 10000}}
	if err := os.MkdirAll(filepath.Join(e.release("rl2"), "api"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeSecrets(filepath.Join(e.release("rl2"), "api"), protocol.SecretValues{"DB_PASSWORD": "hunter2-long"}); err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(e, "rl2", Manifest{ReleaseID: "rel-2", ReleaseSID: "rl2", Project: "Shop App", Environment: "staging",
		Services: []protocol.DeployService{sv}}); err != nil {
		t.Fatal(err)
	}
	if err := saveState(e, State{Project: "Shop App", Environment: "staging", Current: "rl2", Since: since,
		Op: &Op{Kind: OpApply, DeployID: "d3", Release: "rl3", Phase: PhaseFetching}}); err != nil {
		t.Fatal(err)
	}
	idle, err := environmentDir(root, "Shop App", "production")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveState(idle, State{Project: "Shop App", Environment: "production"}); err != nil {
		t.Fatal(err)
	}

	got, err := a.Deployed()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("deployed %+v", got)
	}
	d := got[0]
	if d.Project != "Shop App" || d.Environment != "staging" || d.ReleaseID != "rel-2" || d.ReleaseSID != "rl2" || !d.Since.Equal(since) ||
		!d.Busy || len(d.Services) != 1 {
		t.Fatalf("deployed %+v", d)
	}
	s := d.Services[0]
	if s.Name != "api" || s.Unit != UnitName(e.project, "staging", "api") || !slices.Equal(s.SecretValues, []string{"hunter2-long"}) ||
		s.Health == nil || s.Health.IntervalMS != 10000 || !slices.Equal(s.Logs, []string{"panic:"}) {
		t.Fatalf("service %+v", s)
	}
}
