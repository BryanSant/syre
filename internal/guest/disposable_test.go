package guest

import (
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestImageFor(t *testing.T) {
	cases := map[[2]string]string{
		{"ubuntu", "24.04"}: "docker.io/library/ubuntu:24.04",
		{"Debian", "12"}:    "docker.io/library/debian:12",
		{"", "12"}:          "",
		{"debian", ""}:      "",
		{"de/b", "12"}:      "",
	}
	for in, want := range cases {
		if got := ImageFor(in[0], in[1]); got != want {
			t.Errorf("ImageFor(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestPreparedImage(t *testing.T) {
	a := preparedTag(Image{Ref: "docker.io/library/ubuntu:24.04", Arch: "amd64"})
	if !strings.HasPrefix(a, "localhost/syre-proof:") || len(a) != len("localhost/syre-proof:")+12 {
		t.Fatalf("tag = %q", a)
	}
	for _, other := range []Image{{Ref: "docker.io/library/ubuntu:24.04", Arch: "arm64"}, {Ref: "docker.io/library/debian:12", Arch: "amd64"}} {
		if preparedTag(other) == a {
			t.Fatalf("%+v has the tag of ubuntu amd64", other)
		}
	}
	cf := containerfile("docker.io/library/debian:12")
	lines := strings.Split(strings.TrimSpace(cf), "\n")
	if len(lines) != 2 || lines[0] != "FROM docker.io/library/debian:12" || !strings.HasPrefix(lines[1], "RUN [") {
		t.Fatalf("containerfile:\n%s", cf)
	}
	var argv []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "RUN ")), &argv); err != nil {
		t.Fatal(err)
	}
	if len(argv) != 3 || argv[0] != "/bin/sh" || argv[2] != setupScript {
		t.Fatalf("RUN = %q", argv)
	}
}

// exerciseGuest makes a guest of ubuntu:24.04 with p and checks what a proof needs of it.
func exerciseGuest(t *testing.T, p Provisioner, systemd bool) Disposable {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	start := time.Now()
	g, err := p.Create(ctx, Image{Ref: "docker.io/library/ubuntu:24.04"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Logf("%s guest created in %s", p.Kind(), time.Since(start).Round(100*time.Millisecond))
	t.Cleanup(func() {
		if err := g.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})
	if systemd {
		r := g.Exec(ctx, ExecRequest{Argv: []string{"systemctl", "is-system-running"}})
		if s := strings.TrimSpace(string(r.Output)); s != "running" && s != "degraded" {
			t.Fatalf("systemctl is-system-running = %q (exit %d, %v)", s, r.Exit, r.Err)
		}
	}
	for _, user := range []string{"root", DisposableUser} {
		r := g.Exec(ctx, ExecRequest{Argv: []string{"id", "-un"}, User: user})
		if r.Err != nil || r.Exit != 0 || strings.TrimSpace(string(r.Output)) != user {
			t.Fatalf("id -un as %s = %q exit %d %v", user, r.Output, r.Exit, r.Err)
		}
	}
	r := g.Exec(ctx, ExecRequest{Argv: []string{"sh", "-c", `cat > in.txt && printf '%s:' "$GREETING" && cat in.txt && pwd && exit 3`},
		User: DisposableUser, Dir: "/home/" + DisposableUser, Env: []string{"GREETING=hello"}, Stdin: []byte("from stdin\n")})
	if r.Err != nil || r.Exit != 3 || string(r.Output) != "hello:from stdin\n/home/"+DisposableUser+"\n" {
		t.Fatalf("exec = %q exit %d %v", r.Output, r.Exit, r.Err)
	}
	tctx, tcancel := context.WithTimeout(ctx, time.Second)
	r = g.Exec(tctx, ExecRequest{Argv: []string{"sleep", "30"}})
	tcancel()
	if r.Exit != -1 || r.Err == nil {
		t.Fatalf("a command past ctx = exit %d %v", r.Exit, r.Err)
	}
	return g
}

func TestDisposablePodman(t *testing.T) {
	if os.Getenv("SYRE_TEST_PODMAN") != "1" {
		t.Skip("SYRE_TEST_PODMAN=1 runs it (needs Podman and docker.io/library/ubuntu:24.04)")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("no podman")
	}
	p := newContainerProvisioner(KindPodman)
	g := exerciseGuest(t, p, true).(*containerGuest)
	if err := g.Destroy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := g.Destroy(context.Background()); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
	if out, err := exec.Command("podman", "container", "exists", g.name).CombinedOutput(); err == nil {
		t.Fatalf("container %s still exists: %s", g.name, out)
	}
}
