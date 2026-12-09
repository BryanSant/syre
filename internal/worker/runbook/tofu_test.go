package runbook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// fakeTofu is a Runner whose only program is a simulated tofu over one piece of
// infrastructure: plan finds changes until an apply of a plan file made them.
type fakeTofu struct {
	mu      sync.Mutex
	applied bool
	// plans are the plan files plan wrote; stale makes apply refuse a saved one.
	plans map[string]bool
	stale bool
	ran   []string
	env   []string
}

func (f *fakeTofu) Host(context.Context) (spec.Host, error) {
	return spec.Host{OS: "linux", Arch: "amd64", Distro: "ubuntu", Version: "24.04"}, nil
}
func (f *fakeTofu) Elevate(context.Context) error                           { return nil }
func (f *fakeTofu) Prepare(context.Context, []protocol.RunbookScript) error { return nil }

func (f *fakeTofu) Run(_ context.Context, c Cmd) Output {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, c.Dir+": "+strings.Join(c.Exec, " "))
	f.env = c.Env
	switch c.Exec[1] {
	case "init":
		return Output{Output: []byte("OpenTofu has been successfully initialized!\n")}
	case "plan":
		for _, a := range c.Exec {
			if out, ok := strings.CutPrefix(a, "-out="); ok {
				f.plans[out] = true
			}
		}
		if f.applied {
			return Output{Output: []byte("No changes. Your infrastructure matches the configuration.\n")}
		}
		return Output{Exit: 2, Output: []byte("+ resource \"dns_record\" \"www\" { token = \"s3cret-token-value\" }\nPlan: 1 to add, 0 to change, 0 to destroy.\n")}
	case "apply":
		if f.stale {
			return Output{Exit: 1, Output: []byte("Error: Saved plan is stale\n")}
		}
		if !f.plans[c.Exec[len(c.Exec)-1]] {
			return Output{Exit: 1, Output: []byte("Error: no plan file\n")}
		}
		f.applied = true
		return Output{Output: []byte("Apply complete! Resources: 1 added, 0 changed, 0 destroyed.\n")}
	}
	return Output{Exit: 127}
}

func tofuStep() protocol.RunbookStep {
	return protocol.RunbookStep{Name: "dns", Kind: protocol.RunbookStepTofu, TimeoutMS: 60_000, Tofu: &protocol.RunbookTofu{Dir: "infra/dns",
		Vars: map[string]string{"zone": "example.com"}, Backend: map[string]string{"bucket": "tfstate"}, SecretSet: "infra",
		Secrets: protocol.SecretValues{"TF_VAR_token": "s3cret-token-value"}}}
}

var tofuFiles = []protocol.RunbookScript{{Path: "infra/dns/main.tf", Digest: Digest([]byte("x")), Content: "x"}}

// A tofu step's check is tofu plan -detailed-exitcode: changes are applied from the plan
// file the check wrote, and the check after finds none; the secret set is in tofu's
// environment and out of every output; a second run finds the step satisfied.
func TestTofuStepPlansAndApplies(t *testing.T) {
	f := &fakeTofu{plans: map[string]bool{}}
	steps := []protocol.RunbookStep{tofuStep()}
	res := ApplyWith(context.Background(), f, steps, tofuFiles, Options{PlanDir: "/plans/ap1"}, nil)
	if res.Outcome != protocol.RunbookSucceeded || res.Steps[0].Outcome != protocol.RunbookStepApplied {
		t.Fatalf("result %+v", res)
	}
	want := []string{
		"infra/dns: tofu init -input=false -no-color -backend-config=bucket=tfstate",
		"infra/dns: tofu plan -input=false -no-color -detailed-exitcode -out=" + filepath.Join("/plans/ap1", "dns.tfplan") + " -var=zone=example.com",
		"infra/dns: tofu apply -input=false -no-color -auto-approve " + filepath.Join("/plans/ap1", "dns.tfplan"),
		"infra/dns: tofu plan -input=false -no-color -detailed-exitcode -var=zone=example.com",
	}
	if strings.Join(f.ran, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ran\n%s\nwant\n%s", strings.Join(f.ran, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(strings.Join(f.env, " "), "TF_VAR_token=s3cret-token-value") || !strings.Contains(strings.Join(f.env, " "), "TF_IN_AUTOMATION=1") {
		t.Fatalf("env %v", f.env)
	}
	if p := res.Steps[0].Plan; !strings.Contains(p, "1 to add") || strings.Contains(p, "s3cret-token-value") {
		t.Fatalf("plan %q", p)
	}
	again := ApplyWith(context.Background(), f, steps, tofuFiles, Options{PlanDir: "/plans/ap2"}, nil)
	if again.Steps[0].Outcome != protocol.RunbookStepSatisfied {
		t.Fatalf("second run %+v", again.Steps[0])
	}
}

// A plan pass plans and applies nothing; the apply of the same application applies the
// saved plan without planning again; a stale saved plan fails the step saying so. A
// proof skips the step.
func TestTofuPlanPassAndSavedPlan(t *testing.T) {
	f := &fakeTofu{plans: map[string]bool{}}
	steps := []protocol.RunbookStep{tofuStep()}
	plan := ApplyWith(context.Background(), f, steps, tofuFiles, Options{Plan: true, PlanDir: "/plans/ap1"}, nil)
	if plan.Outcome != protocol.RunbookSucceeded || plan.Steps[0].Outcome != protocol.RunbookStepPlanned || f.applied ||
		!strings.Contains(plan.Steps[0].Plan, "Plan: 1 to add") {
		t.Fatalf("plan pass %+v", plan)
	}
	f.ran = nil
	res := ApplyWith(context.Background(), f, steps, tofuFiles, Options{PlanDir: "/plans/ap1", Saved: map[string]string{"dns": plan.Steps[0].Plan}}, nil)
	if res.Steps[0].Outcome != protocol.RunbookStepApplied || len(f.ran) != 3 || !strings.Contains(f.ran[1], "apply") || res.Steps[0].Plan != plan.Steps[0].Plan {
		t.Fatalf("apply of the saved plan %+v ran %v", res.Steps[0], f.ran)
	}
	stale := &fakeTofu{plans: map[string]bool{filepath.Join("/plans/ap1", "dns.tfplan"): true}, stale: true}
	res = ApplyWith(context.Background(), stale, steps, tofuFiles, Options{PlanDir: "/plans/ap1", Saved: map[string]string{"dns": "x"}}, nil)
	if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Steps[0].Note, "changed since the plan a person approved") {
		t.Fatalf("stale %+v", res.Steps[0])
	}
	guest := &fakeTofu{plans: map[string]bool{}}
	res = ApplyWith(context.Background(), guest, steps, tofuFiles, Options{Guest: true}, nil)
	if res.Outcome != protocol.RunbookSucceeded || res.Steps[0].Outcome != protocol.RunbookStepSkipped || len(guest.ran) != 0 {
		t.Fatalf("guest %+v", res)
	}
	if err := VerifyScripts(steps, nil); err == nil {
		t.Fatal("a tofu step without its files was accepted")
	}
}

// The Local runner runs tofu in the module's directory with a fake tofu binary (a shell
// script): Linux only, like every apply.
func TestLocalRunsTofu(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runbooks apply on Linux; the fake tofu is a shell script")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "tofu")
	state := filepath.Join(root, "state")
	script := `#!/bin/sh
# A fake OpenTofu: plan has changes until apply ran with a plan file plan wrote.
case "$1" in
init) echo "initialized in $(basename "$PWD")"; exit 0 ;;
plan)
  for a in "$@"; do case "$a" in -out=*) echo planned > "${a#-out=}" ;; esac; done
  if [ -f "` + state + `" ]; then echo "No changes."; exit 0; fi
  echo "token is $TF_VAR_token"; echo "Plan: 1 to add."; exit 2 ;;
apply)
  for last in "$@"; do :; done
  [ -f "$last" ] || { echo "no plan file $last"; exit 1; }
  touch "` + state + `"; echo "Apply complete!"; exit 0 ;;
esac
exit 127
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, plans := filepath.Join(root, "scripts"), filepath.Join(root, "plans")
	_ = os.MkdirAll(plans, 0o700)
	l := &Local{Dir: dir, Tofu: bin}
	files := []protocol.RunbookScript{{Path: "infra/dns/main.tf", Digest: Digest([]byte("terraform {}\n")), Content: "terraform {}\n"}}
	res := ApplyWith(context.Background(), l, []protocol.RunbookStep{tofuStep()}, files, Options{PlanDir: plans}, nil)
	if res.Outcome != protocol.RunbookSucceeded || res.Steps[0].Outcome != protocol.RunbookStepApplied {
		t.Fatalf("result %+v", res)
	}
	if p := res.Steps[0].Plan; !strings.Contains(p, "Plan: 1 to add.") || strings.Contains(p, "s3cret-token-value") || !strings.Contains(p, redact.Mark) {
		t.Fatalf("plan %q", p)
	}
	if _, err := os.Stat(filepath.Join(plans, "dns.tfplan")); err != nil {
		t.Fatalf("plan file: %v", err)
	}
}
