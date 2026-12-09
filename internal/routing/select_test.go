package routing

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestSelectWorkerCapabilitiesAndIsolation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	workers := []store.Worker{
		{
			ID:             "w-sandbox",
			Name:           "mac-sandbox",
			HostGroup:      "mac-studio",
			OS:             "darwin",
			PermissionMode: protocol.PermissionSandboxed,
			Agents:         []string{"claude", "agy"},
			Tags:           map[string]string{"env": "host"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now,
		},
		{
			ID:             "w-podman-1",
			Name:           "podman-1",
			HostGroup:      "fedora-main",
			OS:             "linux",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude", "grok"},
			Tags:           map[string]string{"env": "podman", "gpu": "rtx4090"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now.Add(-5 * time.Second),
		},
		{
			ID:             "w-podman-2",
			Name:           "podman-2",
			HostGroup:      "fedora-main",
			OS:             "linux",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude", "grok"},
			Tags:           map[string]string{"env": "podman"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now,
		},
		{
			ID:             "w-offline",
			Name:           "offline-node",
			HostGroup:      "fedora-main",
			OS:             "linux",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude"},
			Status:         "offline",
			LastSeenAt:     now,
		},
	}

	// Sandboxed worker must NOT be chosen for full_access tasks.
	if _, ok := SelectWorker(workers, nil, fleetapi.WorkerSelector{WorkerID: "w-sandbox"}, "claude", protocol.PermissionFullAccess); ok {
		t.Fatal("sandboxed worker must not accept full_access task")
	}

	// Sandboxed worker CAN accept sandboxed task.
	w, ok := SelectWorker(workers, nil, fleetapi.WorkerSelector{WorkerID: "w-sandbox"}, "agy", protocol.PermissionSandboxed)
	if !ok || w.ID != "w-sandbox" {
		t.Fatalf("expected w-sandbox for sandboxed task, got %+v ok=%v", w, ok)
	}

	// Full-access worker can also downgrade to run a sandboxed task.
	w, ok = SelectWorker(workers, nil, fleetapi.WorkerSelector{HostGroup: "fedora-main", Tags: map[string]string{"gpu": "rtx4090"}}, "claude", protocol.PermissionSandboxed)
	if !ok || w.ID != "w-podman-1" {
		t.Fatalf("expected w-podman-1, got %+v ok=%v", w, ok)
	}

	// Utilization ranking: w-podman-1 has 1 active, w-podman-2 has 2 active -> pick w-podman-1.
	counts := map[string]int{"w-podman-1": 1, "w-podman-2": 2}
	w, ok = SelectWorker(workers, counts, fleetapi.WorkerSelector{OS: "linux"}, "claude", protocol.PermissionFullAccess)
	if !ok || w.ID != "w-podman-1" {
		t.Fatalf("expected lower utilization w-podman-1, got %+v ok=%v", w, ok)
	}
	// Whether a full machine may take the work is the placement gate's answer
	// (TestPlacementGateSameDecisionOnEveryPath), not the selector's.
}

func TestSelectWorkerFactAwareRouting(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	workers := []store.Worker{
		{
			ID:             "w-mac",
			Name:           "mac-studio",
			HostGroup:      "mac-studio",
			OS:             "darwin",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude", "agy"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now,
			FactsJSON:      `{"os_name":"macOS","cpu_cores":16,"ram_total_mb":65536,"disk_free_gb":400,"virtualization":"bare_metal","tools":{"go":"1.27.2","node":"26.11.1"},"auth_ready":{"gh":true}}`,
		},
		{
			ID:             "w-pg",
			Name:           "bocabox",
			HostGroup:      "homelab",
			OS:             "linux",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude", "agy"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now,
			FactsJSON:      `{"os_name":"Fedora Linux","cpu_cores":32,"ram_total_mb":131072,"disk_free_gb":900,"tmp_is_tmpfs":true,"virtualization":"bare_metal","tools":{"postgres":"18.1","podman":"5.4.0"},"auth_ready":{"podman":true}}`,
		},
		{
			ID:             "w-gcp",
			Name:           "foo1",
			HostGroup:      "cloud-ops",
			OS:             "linux",
			PermissionMode: protocol.PermissionFullAccess,
			Agents:         []string{"claude", "agy"},
			Status:         store.WorkerOnline,
			LastSeenAt:     now,
			FactsJSON:      `{"os_name":"Ubuntu","cpu_cores":8,"ram_total_mb":16384,"disk_free_gb":120,"virtualization":"vm","tools":{"gcloud":"512.0.0","kubectl":"1.32.0"},"auth_ready":{"gcloud":true,"kubectl":true}}`,
		},
	}

	// 1. macOS-only job ("macos" alias -> darwin) routes to mac-studio
	w, ok := SelectWorker(workers, nil, fleetapi.WorkerSelector{OS: "macos"}, "agy", protocol.PermissionFullAccess)
	if !ok || w.ID != "w-mac" {
		t.Fatalf("expected w-mac for macOS job, got %+v ok=%v", w, ok)
	}

	// 2. Schema migration needing Postgres 18 routes to bocabox
	w, ok = SelectWorker(workers, nil, fleetapi.WorkerSelector{RequiredTools: map[string]string{"postgres": "18"}}, "claude", protocol.PermissionFullAccess)
	if !ok || w.ID != "w-pg" {
		t.Fatalf("expected w-pg for Postgres 18 job, got %+v ok=%v", w, ok)
	}

	// 3. Named host / gcloud auth_ready routes to foo1
	w, ok = SelectWorker(workers, nil, fleetapi.WorkerSelector{Name: "foo1", RequiredAuth: []string{"gcloud"}}, "claude", protocol.PermissionFullAccess)
	if !ok || w.ID != "w-gcp" {
		t.Fatalf("expected w-gcp (foo1) for gcloud deploy, got %+v ok=%v", w, ok)
	}

	// 4. Impossible Postgres 19 requirement returns false
	if _, ok := SelectWorker(workers, nil, fleetapi.WorkerSelector{RequiredTools: map[string]string{"postgres": "19"}}, "claude", protocol.PermissionFullAccess); ok {
		t.Fatal("expected no worker matching postgres 19")
	}
}

func TestClassMatchesAtLeastTier(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		class, target string
		want          bool
	}{
		{"linux/amd64/64g", "linux/amd64/64g+", true},
		{"linux/amd64/128g/container", "linux/amd64/64g+", true},
		{"linux/amd64/32g", "linux/amd64/64g+", false},
		{"linux/arm64/128g", "linux/amd64/64g+", false},
		{"linux/amd64", "linux/amd64/64g+", false},
		{"linux/amd64/64g", "linux/amd64", true},
		{"linux/amd64/64g", "linux/amd64/", true},
		{"linux/amd64/64g", "linux/amd64/6", false}, // whole segments only
		{"linux/arm64/16g", "linux/arm", false},
		{"linux/arm/16g", "linux/arm", true},
		{"linux/amd64/64g", "", false},
	} {
		if got := classMatches(c.class, c.target); got != c.want {
			t.Errorf("classMatches(%q, %q) = %v", c.class, c.target, got)
		}
	}
}

// Locality is preferred until the machine with the checkout is saturated: then work
// spills to the other machines, least loaded first (SYR-WCH0N).
func TestLocalityPreferredUntilSaturated(t *testing.T) {
	t.Parallel()
	local := store.Worker{ID: "w-local", Name: "local", Status: store.WorkerOnline, Agents: []string{"mock"}}
	remote := store.Worker{ID: "w-remote", Name: "remote", Status: store.WorkerOnline, Agents: []string{"mock"}}
	far := store.Worker{ID: "w-far", Name: "far", Status: store.WorkerOnline, Agents: []string{"mock"}}
	workers := []store.Worker{remote, far, local}
	locality := func(w store.Worker) (int, bool, bool) {
		if w.ID == "w-local" {
			return 1, true, true
		}
		return 0, false, true // the repo has a remote: others can clone it
	}
	counts := map[string]int{}
	// The placement gate's concurrency ceiling, alone.
	const ceiling = 2
	slots := func(w store.Worker) (string, int) {
		if counts[w.ID] >= ceiling {
			return "at concurrency ceiling", 0
		}
		return "", ceiling
	}
	var got []string
	for range 6 {
		w, _, ok := SelectWorkerScored(workers, counts, fleetapi.WorkerSelector{}, "mock", "", PlacementOpts{Locality: locality, Gate: slots})
		if !ok {
			got = append(got, "-")
			continue
		}
		counts[w.ID]++
		got = append(got, w.Name)
	}
	if got[0] != "local" || got[1] != "local" || counts["w-local"] != 2 || counts["w-far"] != 2 || counts["w-remote"] != 2 {
		t.Fatalf("placements %v (%v): want local twice, then the others", got, counts)
	}
}

// Work whose requirements no machine meets is never placed (SYR-FSQP8).
func TestRequirementMismatchIsNeverPlaced(t *testing.T) {
	t.Parallel()
	facts := func(f protocol.MachineFacts) string { raw, _ := json.Marshal(f); return string(raw) }
	workers := []store.Worker{
		{ID: "mac", OS: "darwin", Arch: "arm64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 16384, GPUs: []protocol.GPU{{Vendor: "apple", Model: "Apple M4", VRAMMB: 16384, Unified: true}},
				Tools: map[string]string{"xcode": "26.1"}})},
		{ID: "amd", OS: "linux", Arch: "amd64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 32768, GPUs: []protocol.GPU{
				{Vendor: "amd", Model: "Radeon RX 9060 XT", VRAMMB: 8144}, {Vendor: "amd", Model: "Radeon 610M", VRAMMB: 512, Integrated: true}}})},
		{ID: "igpu", OS: "linux", Arch: "amd64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 16384, GPUs: []protocol.GPU{{Vendor: "intel", VRAMMB: 256, Integrated: true}}})},
	}
	pick := func(r fleetapi.WorkRequirements) string {
		var sel fleetapi.WorkerSelector
		r.Apply(&sel)
		w, ok := SelectWorker(workers, nil, sel, "mock", "")
		if !ok {
			return "-"
		}
		return w.ID
	}
	for _, c := range []struct {
		name string
		r    fleetapi.WorkRequirements
		want string // "-": never placed; "*": any machine
	}{
		{"arm64", fleetapi.WorkRequirements{Arch: "arm64"}, "mac"},
		{"riscv", fleetapi.WorkRequirements{Arch: "riscv64"}, "-"},
		{"windows", fleetapi.WorkRequirements{OS: "windows"}, "-"},
		{"a gpu (an iGPU doesn't count)", fleetapi.WorkRequirements{GPU: true}, "*gpu"},
		{"nvidia", fleetapi.WorkRequirements{GPU: true, GPUVendor: "nvidia"}, "-"},
		{"amd", fleetapi.WorkRequirements{GPUVendor: "AMD"}, "amd"},
		{"12 GB of VRAM", fleetapi.WorkRequirements{MinVRAMGB: 12}, "mac"},
		{"32 GB of VRAM", fleetapi.WorkRequirements{MinVRAMGB: 32}, "-"},
		{"xcode 26", fleetapi.WorkRequirements{Tools: map[string]string{"xcode": "26"}}, "mac"},
		{"cuda", fleetapi.WorkRequirements{Tools: map[string]string{"cuda": ""}}, "-"},
		{"48 GB of RAM", fleetapi.WorkRequirements{MinRAMGB: 48}, "-"},
	} {
		got := pick(c.r)
		switch {
		case c.want == "*gpu":
			if got != "mac" && got != "amd" {
				t.Errorf("%s: placed on %s", c.name, got)
			}
		case got != c.want:
			t.Errorf("%s: placed on %s, want %s", c.name, got, c.want)
		}
	}
}

// A capability a machine declares with a probe is selectable like any tool (SYR-M7F13).
func TestDeclaredProbeIsSelectable(t *testing.T) {
	t.Parallel()
	facts := func(tools map[string]string) string {
		raw, _ := json.Marshal(protocol.MachineFacts{Tools: tools})
		return string(raw)
	}
	workers := []store.Worker{
		{ID: "plain", Status: store.WorkerOnline, Agents: []string{"mock"}, FactsJSON: facts(map[string]string{"git": "2.50"})},
		{ID: "mac", Status: store.WorkerOnline, Agents: []string{"mock"}, FactsJSON: facts(map[string]string{"git": "2.50", "xcode": "26.1", "android-sdk": "installed"})},
	}
	var sel fleetapi.WorkerSelector
	fleetapi.WorkRequirements{Tools: map[string]string{"xcode": "26", "android-sdk": ""}}.Apply(&sel)
	if w, ok := SelectWorker(workers, nil, sel, "mock", ""); !ok || w.ID != "mac" {
		t.Fatalf("picked %+v %v", w, ok)
	}
	sel = fleetapi.WorkerSelector{}
	fleetapi.WorkRequirements{Tools: map[string]string{"xcode": "27"}}.Apply(&sel)
	if w, ok := SelectWorker(workers, nil, sel, "mock", ""); ok {
		t.Fatalf("xcode 27 placed on %s", w.ID)
	}
}
