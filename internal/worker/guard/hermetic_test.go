//go:build !windows

package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestHermeticModeParsesAndWatchesLikeAuto(t *testing.T) {
	if m, err := ParseMode(" Hermetic_Container "); err != nil || m != ModeHermeticContainer {
		t.Fatalf("parse = %q %v", m, err)
	}
	if Strictness(ModeHermeticContainer) != -1 {
		t.Fatal("hermetic_container is not on the strictness scale")
	}
	g, p, _ := testGuard(ModeHermeticContainer)
	if g.Mode() != ModeHermeticContainer {
		t.Fatalf("effective mode = %s", g.Mode())
	}
	st := g.Status()
	if st.Mode != ModeHermeticContainer || st.ModeSource != "config" {
		t.Fatalf("status = %+v", st)
	}
	// The sessions are still scoped and watched as on bare metal's automatic mode.
	g.Prepare(LaunchSpec{Binary: "podman", Kind: protocol.ShedSessionTask})
	if !p.wrapped {
		t.Fatal("hermetic sessions are scoped like adaptive_strict ones")
	}
	if got := controlMode(ModeHermeticContainer, ModeAdaptive); got != ModeAdaptive {
		t.Fatalf("in a VM: %s", got)
	}
	if got := controlMode(ModeHermeticContainer, ""); got != ModeAdaptive {
		t.Fatalf("unknown baseline: %s", got)
	}
	if got := controlMode(ModePassthrough, ModeAdaptiveStrict); got != ModePassthrough {
		t.Fatalf("other modes are unchanged: %s", got)
	}
}

// fakeRuntime is a container runtime that records its argv.
func fakeRuntime(t *testing.T) (*ContainerRef, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "podman")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &ContainerRef{Runtime: "podman", Path: bin, Name: "syre-task-t1-1"}, log
}

func TestContainerSessionShedAsOneAndRemoved(t *testing.T) {
	g, p, clk := testGuard(ModeHermeticContainer)
	ref, log := fakeRuntime(t)
	l := g.Prepare(LaunchSpec{Binary: ref.Path, Args: []string{"run", "img", "claude"}, Owner: "t1", Kind: "task", Priority: PriorityIssue, Container: ref})
	s := l.Attach(4242)
	if s == nil {
		t.Fatal("no session")
	}
	attach(g, clk, 100, PriorityInteractive, "chat-user")

	reserve := g.baseline.Reserve
	p.set(Signal{Avail: reserve - 1, AvailOK: true, PoolStall: -1})
	g.tick()
	clk.add(600 * time.Millisecond)
	g.tick()
	if len(p.killed) != 1 || p.killed[0] != 4242 {
		t.Fatalf("killed = %v, want the container's session once", p.killed)
	}
	if s.Shed() == nil || s.Shed().Owner != "t1" {
		t.Fatalf("shed evidence = %+v", s.Shed())
	}
	u := s.Release(nil)
	if u.Shed == nil {
		t.Fatal("release keeps the shed")
	}
	raw, _ := os.ReadFile(log)
	if got := strings.TrimSpace(string(raw)); got != "rm --force --ignore --time 0 syre-task-t1-1" {
		t.Fatalf("runtime calls = %q, want the container removed", got)
	}
	if n := g.Status().Sessions; n != 1 {
		t.Fatalf("sessions after release = %d", n)
	}
}

func TestRemoveArgsDocker(t *testing.T) {
	got := removeArgs(&ContainerRef{Runtime: "docker", Name: "n"})
	if strings.Join(got, " ") != "rm --force n" {
		t.Fatalf("got %v", got)
	}
}
