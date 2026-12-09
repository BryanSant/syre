package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
)

func TestNormalizeProjectContainer(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		image, file         string
		wantImage, wantFile string
		bad                 bool
	}{
		{"", "", "", "", false},
		{" fedora:45 ", "", "fedora:45", "", false},
		{"", " ci/Containerfile ", "", "ci/Containerfile", false},
		{"", ".devcontainer\\Dockerfile", "", ".devcontainer/Dockerfile", false},
		{"fedora:45", "Containerfile", "", "", true},
		{"has space", "", "", "", true},
		{"", "../Containerfile", "", "", true},
		{"", "/etc/Containerfile", "", "", true},
		{"", ".", "", "", true},
	} {
		img, file, err := normalizeProjectContainer(c.image, c.file)
		if (err != nil) != c.bad || (!c.bad && (img != c.wantImage || file != c.wantFile)) {
			t.Errorf("normalize(%q, %q) = %q %q %v", c.image, c.file, img, file, err)
		}
	}
}

// setWorkerFacts stores facts for a machine (the scheduler reads them from the row).
func setWorkerFacts(t *testing.T, st store.Store, id string, f protocol.MachineFacts) {
	t.Helper()
	ctx := context.Background()
	w, err := st.GetWorker(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	w.FactsJSON = string(raw)
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
}

var podmanFacts = protocol.MachineFacts{ContainerRuntimes: []protocol.ContainerRuntime{{Name: "podman", Path: "/usr/bin/podman", Rootless: true}}}

func TestProjectContainerREST(t *testing.T) {
	t.Parallel()
	cs, _ := scopeTestFleet(t)
	p := cappedProject(t, cs.st, "Hermetic", 0)
	path := "/api/projects/" + p.ID
	code, raw := cs.api(t, http.MethodPatch, path, map[string]any{"container_image": "fedora:45"})
	if got := decodeInto[store.Project](t, raw); code != http.StatusOK || got.ContainerImage != "fedora:45" || got.Containerfile != "" {
		t.Fatalf("set image: %d %s", code, raw)
	}
	// A Containerfile replaces the image (one or the other).
	code, raw = cs.api(t, http.MethodPatch, path, map[string]any{"containerfile": "ci/Containerfile"})
	if got := decodeInto[store.Project](t, raw); code != http.StatusOK || got.ContainerImage != "" || got.Containerfile != "ci/Containerfile" {
		t.Fatalf("set containerfile: %d %s", code, raw)
	}
	if code, raw := cs.api(t, http.MethodPatch, path, map[string]any{"containerfile": "../outside"}); code != http.StatusBadRequest || !strings.Contains(string(raw), "inside the repo") {
		t.Fatalf("escaping path accepted: %d %s", code, raw)
	}
	// Stored (migration 017) and read back.
	got, err := cs.st.GetProject(context.Background(), p.ID)
	if err != nil || got.Containerfile != "ci/Containerfile" {
		t.Fatalf("stored: %+v %v", got, err)
	}
	// Clearing turns it off.
	if code, raw := cs.api(t, http.MethodPatch, path, map[string]any{"containerfile": ""}); code != http.StatusOK || decodeInto[store.Project](t, raw).Containerfile != "" {
		t.Fatalf("clear: %d %s", code, raw)
	}
}

func TestDispatchOfContainerProjectGoesToARuntimeAndCarriesTheImage(t *testing.T) {
	t.Parallel()
	cs, fws := scopeTestFleet(t)
	ctx := context.Background()
	hermetic := cappedProject(t, cs.st, "Hermetic", 0)
	hermetic.ContainerImage = "fedora:45"
	if err := cs.st.UpdateProject(ctx, hermetic); err != nil {
		t.Fatal(err)
	}
	plain := cappedProject(t, cs.st, "Plain", 0)
	setWorkerFacts(t, cs.st, "w-2", podmanFacts)

	res, err := cs.svc.DispatchTask(ctx, fleetapi.DispatchRequest{ProjectID: hermetic.ID, Agent: "mock", RepoPath: "/repo", Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkerID != "w-2" {
		t.Fatalf("placed on %q, want w-2 (the only machine with a container runtime)", res.WorkerID)
	}
	start, _ := protocol.DecodePayload[protocol.TaskStartPayload](fws["w-2"].expect(protocol.MsgTaskStart, 3*time.Second))
	if start.Container == nil || start.Container.Image != "fedora:45" {
		t.Fatalf("start payload container = %+v", start.Container)
	}

	// Acceptance 0: a project without an image is placed and started as before.
	res, err = cs.svc.DispatchTask(ctx, fleetapi.DispatchRequest{ProjectID: plain.ID, Agent: "mock", RepoPath: "/repo", Prompt: "p", WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w-1"}})
	if err != nil || res.WorkerID != "w-1" {
		t.Fatalf("plain dispatch: %+v %v", res, err)
	}
	start, _ = protocol.DecodePayload[protocol.TaskStartPayload](fws["w-1"].expect(protocol.MsgTaskStart, 3*time.Second))
	if start.Container != nil {
		t.Fatalf("plain project got a container: %+v", start.Container)
	}

	// A machine that can't is refused, saying why.
	setWorkerFacts(t, cs.st, "w-1", protocol.MachineFacts{RAMTotalMB: 8192})
	if why := rejectReason(t, cs, "w-1", fleetapi.WorkerSelector{Container: true}); !strings.Contains(why, "no container runtime") {
		t.Fatalf("reason = %q", why)
	}
}

func rejectReason(t *testing.T, cs *chatServer, id string, sel fleetapi.WorkerSelector) string {
	t.Helper()
	w, err := cs.st.GetWorker(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return routing.SelectorMismatch(w, sel, "mock", protocol.PermissionFullAccess)
}

func TestHermeticGuardrailsDirective(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	upsertBox(t, th.st, "lin", "lin")
	upsertBox(t, th.st, "bare", "bare")
	upsertBox(t, th.st, "mac", "mac")
	ctx := context.Background()
	mac, _ := th.st.GetWorker(ctx, "mac")
	mac.OS = "darwin"
	if err := th.st.UpsertWorker(ctx, mac); err != nil {
		t.Fatal(err)
	}
	podman := podmanFacts
	podman.GuardrailBaseMode = "adaptive_strict"
	setWorkerFacts(t, th.st, "lin", podman)
	setWorkerFacts(t, th.st, "bare", protocol.MachineFacts{GuardrailBaseMode: "adaptive_strict"})

	in := func(target string) directive.Input {
		return directive.Input{Kind: store.DirectiveMachineGuardrails, Target: target, Params: store.DirectiveParams{Guardrails: "hermetic_container"}}
	}
	if _, err := th.h.directives.Create(userCtx(), in("mac")); err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Fatalf("macOS: %v", err)
	}
	if _, err := th.h.directives.Create(userCtx(), in("bare")); err == nil || !strings.Contains(err.Error(), "no container runtime") {
		t.Fatalf("no runtime: %v", err)
	}
	d := mustDirective(t, th.h, in("lin"))
	if d.Params.Guardrails != "hermetic_container" {
		t.Fatalf("params %+v", d.Params)
	}

	// Moving work into or out of containers needs approval either way.
	loose, err := th.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{
		Target: "lin", Directive: store.DirectiveMachineGuardrails, Constraints: &fleetapi.PolicyConstraints{Guardrails: "adaptive_strict"},
	})
	if err != nil || !loose.Loosens {
		t.Fatalf("out of hermetic_container: %+v %v", loose, err)
	}
	th2 := newTestHub(t)
	upsertBox(t, th2.st, "lin", "lin")
	setWorkerFacts(t, th2.st, "lin", podman)
	into, err := th2.h.directives.SetPolicy(orchestratorCtx(""), fleetapi.SetPolicyInput{
		Target: "lin", Directive: store.DirectiveMachineGuardrails, Constraints: &fleetapi.PolicyConstraints{Guardrails: "hermetic_container"},
	})
	if err != nil || !into.Loosens || into.Applied != nil {
		t.Fatalf("into hermetic_container: %+v %v", into, err)
	}
}
