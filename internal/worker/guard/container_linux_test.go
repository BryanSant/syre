//go:build linux

package guard

import (
	"slices"
	"testing"
)

func TestScopeArgsPodmanSplitsIntoTheScope(t *testing.T) {
	ref := &ContainerRef{Runtime: "podman", Path: "/usr/bin/podman", Name: "n"}
	got := scopeArgs("syre-task-1-1.scope", "/usr/bin/podman", []string{"run", "--rm", "img", "claude"}, ref)
	want := []string{"--user", "--scope", "--quiet", "--collect", "--slice=syre-workers.slice", "--unit=syre-task-1-1.scope",
		"--property=Delegate=yes", "--", "/usr/bin/podman", "run", "--cgroups=split", "--rm", "img", "claude"}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	if !podmanInScope(ref, got) {
		t.Fatal("podman container counts as in the scope")
	}
}

func TestScopeArgsDockerAndPlain(t *testing.T) {
	ref := &ContainerRef{Runtime: "docker", Path: "/usr/bin/docker", Name: "n"}
	got := scopeArgs("u.scope", "/usr/bin/docker", []string{"run", "img"}, ref)
	if slices.Contains(got, "--property=Delegate=yes") || slices.Contains(got, "--cgroups=split") {
		t.Fatalf("docker's daemon owns its cgroups: %v", got)
	}
	if podmanInScope(ref, got) {
		t.Fatal("a docker container is outside the scope")
	}
	plain := scopeArgs("u.scope", "/bin/claude", []string{"-p", "hi"}, nil)
	want := []string{"--user", "--scope", "--quiet", "--collect", "--slice=syre-workers.slice", "--unit=u.scope", "--", "/bin/claude", "-p", "hi"}
	if !slices.Equal(plain, want) {
		t.Fatalf("plain sessions unchanged: %v", plain)
	}
}

func TestScopePath(t *testing.T) {
	base := "/user.slice/user-1000.slice/user@1000.service/syre.slice/syre-workers.slice/syre-task-1-2.scope"
	for in, want := range map[string]string{
		base:                       base,
		base + "/runtime":          base,
		base + "/libpod-payload-x": base,
	} {
		if got, ok := scopePath(in, "syre-task-1-2.scope"); !ok || got != want {
			t.Errorf("scopePath(%q) = %q %v", in, got, ok)
		}
	}
	if _, ok := scopePath("/user.slice/other.scope", "syre-task-1-2.scope"); ok {
		t.Error("another unit matched")
	}
	if _, ok := scopePath(base+"x/runtime", "syre-task-1-2.scope"); ok {
		t.Error("a prefix of the unit name matched")
	}
}
