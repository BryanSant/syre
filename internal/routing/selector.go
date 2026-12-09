package routing

import (
	"slices"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// MatchesSelector reports that w can run the work: SelectorMismatch has no reason.
func MatchesSelector(
	w store.Worker,
	selector fleetapi.WorkerSelector,
	agent string,
	permMode protocol.PermissionMode,
) bool {
	return SelectorMismatch(w, selector, agent, permMode) == ""
}

// SelectorMismatch is why w can't run the work ("" when it can): it is offline, or it
// does not meet the selector, have the agent, or allow the permission mode. Whether it
// may take the work now is the placement gate's answer.
func SelectorMismatch(
	w store.Worker,
	selector fleetapi.WorkerSelector,
	agent string,
	permMode protocol.PermissionMode,
) string {
	if w.Status != store.WorkerOnline {
		return "offline"
	}
	if selector.WorkerID != "" && w.ID != selector.WorkerID {
		return "another machine was asked for"
	}
	if selector.Name != "" {
		want := strings.TrimSpace(selector.Name)
		if !strings.EqualFold(w.Name, want) && !strings.EqualFold(w.HostGroup, want) && !strings.EqualFold(w.ID, want) {
			return "another machine was asked for"
		}
	}
	if selector.HostGroup != "" && !strings.EqualFold(w.HostGroup, selector.HostGroup) {
		return "not in host group " + selector.HostGroup
	}
	if selector.OS != "" && protocol.NormalizeOS(w.OS) != protocol.NormalizeOS(selector.OS) {
		return "requires " + protocol.NormalizeOS(selector.OS)
	}
	if selector.Arch != "" && !strings.EqualFold(w.Arch, strings.TrimSpace(selector.Arch)) {
		return "requires " + strings.TrimSpace(selector.Arch)
	}
	if agent != "" && !slices.Contains(w.Agents, agent) {
		return "no " + agent + " here"
	}
	// A sandboxed worker refuses full_access escalation.
	if w.PermissionMode == protocol.PermissionSandboxed && permMode == protocol.PermissionFullAccess {
		return "sandboxed: no full access"
	}
	if !tagsMatch(w.Tags, selector.Tags) {
		return "tags don't match"
	}
	if selector.Container {
		facts := protocol.DecodeMachineFacts(w.FactsJSON)
		if facts == nil {
			return "no machine facts yet"
		}
		if len(facts.ContainerRuntimes) == 0 {
			return "no container runtime (the project's sessions run in a container: Linux with Podman or Docker)"
		}
	}

	// Fact-based constraints (evaluated against cached MachineFacts).
	needsFacts := selector.Virtualization != "" ||
		len(selector.RequiredTools) > 0 ||
		len(selector.RequiredAuth) > 0 ||
		selector.MinRAMMB > 0 ||
		selector.MinDiskFreeGB > 0 ||
		selector.TmpTmpfs != nil ||
		selector.WantsGPU()

	if needsFacts {
		facts := protocol.DecodeMachineFacts(w.FactsJSON)
		if facts == nil {
			return "no machine facts yet"
		}
		if !factsMatchSelector(facts, selector) {
			return "doesn't meet the requirements"
		}
	}
	return ""
}

// hasGPUFor reports a GPU in f that meets sel's GPU requirement.
func hasGPUFor(f *protocol.MachineFacts, sel fleetapi.WorkerSelector) bool {
	for _, g := range f.GPUs {
		// A requirement is authored by a person or an agent: its case is not the facts'.
		if g.Integrated || sel.GPUVendor != "" && !strings.EqualFold(string(g.Vendor), strings.TrimSpace(string(sel.GPUVendor))) {
			continue
		}
		if sel.MinVRAMGB > 0 && g.VRAMMB < uint64(sel.MinVRAMGB)*1024 {
			continue
		}
		return true
	}
	return false
}

func factsMatchSelector(f *protocol.MachineFacts, sel fleetapi.WorkerSelector) bool {
	if sel.WantsGPU() && !hasGPUFor(f, sel) {
		return false
	}
	if sel.Virtualization != "" && !strings.EqualFold(string(f.Virtualization), strings.TrimSpace(string(sel.Virtualization))) {
		return false
	}
	if sel.MinRAMMB > 0 && f.RAMTotalMB < sel.MinRAMMB {
		return false
	}
	if sel.MinDiskFreeGB > 0 && f.DiskFreeGB < sel.MinDiskFreeGB {
		return false
	}
	if sel.TmpTmpfs != nil && f.TmpIsTmpfs != *sel.TmpTmpfs {
		return false
	}
	for tool, minVer := range sel.RequiredTools {
		gotVer, ok := lookupToolVersion(f.Tools, tool)
		if !ok {
			return false
		}
		if minVer != "" && !versionSatisfies(gotVer, minVer) {
			return false
		}
	}
	for _, authTool := range sel.RequiredAuth {
		if !lookupAuthReady(f.AuthReady, authTool) {
			return false
		}
	}
	return true
}

func lookupToolVersion(tools map[string]string, name string) (string, bool) {
	if len(tools) == 0 {
		return "", false
	}
	want := strings.ToLower(strings.TrimSpace(name))
	for k, v := range tools {
		if strings.ToLower(k) == want {
			return v, true
		}
	}
	// Alias postgresql <-> postgres
	if want == "postgresql" {
		if v, ok := tools["postgres"]; ok {
			return v, true
		}
	}
	return "", false
}

func lookupAuthReady(auth map[string]bool, name string) bool {
	if len(auth) == 0 {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(name))
	for k, ok := range auth {
		if strings.ToLower(k) == want && ok {
			return true
		}
	}
	return false
}

// versionSatisfies checks if gotVer (e.g. "18.1") satisfies minVer (e.g. "18" or "18.0").
func versionSatisfies(gotVer, minVer string) bool {
	gotParts := parseVersionParts(gotVer)
	minParts := parseVersionParts(minVer)
	if len(gotParts) == 0 || len(minParts) == 0 {
		return strings.HasPrefix(strings.ToLower(gotVer), strings.ToLower(minVer))
	}
	for i := 0; i < len(minParts); i++ {
		g := 0
		if i < len(gotParts) {
			g = gotParts[i]
		}
		if g > minParts[i] {
			return true
		}
		if g < minParts[i] {
			return false
		}
	}
	return true
}

func parseVersionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	fields := strings.Split(v, ".")
	var out []int
	for _, f := range fields {
		// Strip trailing non-digits like "1-beta"
		digits := f
		for idx, r := range f {
			if r < '0' || r > '9' {
				digits = f[:idx]
				break
			}
		}
		if digits == "" {
			break
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

func tagsMatch(workerTags, required map[string]string) bool {
	for k, v := range required {
		if workerTags == nil {
			return false
		}
		if workerTags[k] != v {
			return false
		}
	}
	return true
}

// HasSelectorConstraints reports that sel narrows the machines at all.
func HasSelectorConstraints(sel fleetapi.WorkerSelector) bool {
	return strings.TrimSpace(sel.WorkerID) != "" ||
		strings.TrimSpace(sel.Name) != "" ||
		strings.TrimSpace(sel.HostGroup) != "" ||
		strings.TrimSpace(sel.OS) != "" ||
		strings.TrimSpace(sel.Arch) != "" ||
		sel.Virtualization != "" ||
		len(sel.RequiredTools) > 0 ||
		len(sel.RequiredAuth) > 0 ||
		sel.MinRAMMB > 0 ||
		sel.MinDiskFreeGB > 0 ||
		sel.TmpTmpfs != nil ||
		len(sel.Tags) > 0 ||
		sel.WantsGPU() ||
		sel.Container
}
