package spec

import (
	"strings"
	"testing"
	"time"
)

func TestParseRunbook(t *testing.T) {
	rb, err := Parse([]byte(`
[[step]]
name = "packages"
check = "command -v curl"
apply = ".syre/host/packages.sh"

[[step]]
name = "caddy"
check = "systemctl is-active --quiet caddy"
apply = "./.syre/host/../host/caddy.sh"
privileged = true
timeout = "15m"
requires = { os = "Linux", distro = "Ubuntu", version = "24.04", arch = "x86_64" }

[[step]]
name = "caddy-reload"
check = "true"
apply = ".syre/host/caddy.sh"
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(rb.Steps) != 3 {
		t.Fatalf("steps = %d", len(rb.Steps))
	}
	s := rb.Steps[1]
	if s.Apply != ".syre/host/caddy.sh" || !s.Privileged || s.Timeout != 15*time.Minute {
		t.Fatalf("caddy step = %+v", s)
	}
	if s.Requires != (Requires{OS: "linux", Arch: "amd64", Distro: "ubuntu", Version: "24.04"}) {
		t.Fatalf("requires = %+v", s.Requires)
	}
	if rb.Steps[0].Timeout != DefaultTimeout || rb.Steps[0].Privileged {
		t.Fatalf("defaults = %+v", rb.Steps[0])
	}
	if got := rb.Scripts(); len(got) != 2 || got[0] != ".syre/host/packages.sh" || got[1] != ".syre/host/caddy.sh" {
		t.Fatalf("scripts = %v", got)
	}
	if !rb.Privileged() {
		t.Fatal("Privileged = false")
	}
}

func TestParseRefusals(t *testing.T) {
	cases := []struct {
		name, toml string
		want       []string
	}{
		{"empty", ``, []string{"no [[step]]"}},
		{"unknown key", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\nrun = \"x\"\n", []string{"unknown key step.run"}},
		{"machine", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\nmachine = \"vps\"\n", []string{"set in the hub"}},
		{"requires machine", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\nrequires = { machine = \"vps\" }\n", []string{"set in the hub"}},
		{"environment table", "[environment]\nname = \"prod\"\n", []string{"set in the hub"}},
		{"missing fields", "[[step]]\nname = \"a\"\n", []string{"check is required", "apply is required"}},
		{"bad name and dup", "[[step]]\nname = \"A b\"\ncheck = \"true\"\napply = \"a.sh\"\n[[step]]\nname = \"x\"\ncheck = \"true\"\napply = \"a.sh\"\n[[step]]\nname = \"x\"\ncheck = \"true\"\napply = \"a.sh\"\n",
			[]string{`name "A b"`, `"x" is used twice`}},
		{"no name", "[[step]]\ncheck = \"true\"\napply = \"a.sh\"\n", []string{"name is required"}},
		{"absolute", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"/etc/a.sh\"\n", []string{"is absolute"}},
		{"escape", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"../a.sh\"\n", []string{"not a file in the repo"}},
		{"git", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \".git/hooks/x\"\n", []string{"inside .git"}},
		{"inline shell", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh; rm -rf /\"\n", []string{"not a command line"}},
		{"timeout", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\ntimeout = \"3h\"\n", []string{"timeout 3h"}},
		{"bad timeout", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\ntimeout = \"soon\"\n", []string{`timeout "soon"`}},
		{"version alone", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\nrequires = { version = \"12\" }\n", []string{"needs requires.distro"}},
		{"bad distro", "[[step]]\nname = \"a\"\ncheck = \"true\"\napply = \"a.sh\"\nrequires = { distro = \"deb ian\" }\n", []string{"not a plain name"}},
		{"syntax", "[[step]\n", []string{"line 1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.toml))
			if err == nil {
				t.Fatal("parsed")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
	big := strings.Repeat("#", MaxSize+1)
	if _, err := Parse([]byte(big)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("big: %v", err)
	}
}

func TestRequiresUnmet(t *testing.T) {
	ubuntu := Host{OS: "linux", Arch: "amd64", Distro: "ubuntu", Like: []string{"debian"}, Version: "24.04"}
	cases := []struct {
		r    Requires
		want string
	}{
		{Requires{}, ""},
		{Requires{OS: "linux", Arch: "amd64", Distro: "ubuntu", Version: "24.04"}, ""},
		{Requires{Distro: "debian"}, ""},
		{Requires{Distro: "ubuntu", Version: "24"}, ""},
		{Requires{Distro: "ubuntu", Version: "24.1"}, "needs version 24.1"},
		{Requires{Distro: "fedora"}, "needs distro fedora"},
		{Requires{OS: "darwin", Arch: "arm64"}, "needs os darwin, arch arm64"},
	}
	for _, c := range cases {
		if got := c.r.Unmet(ubuntu); got != c.want {
			t.Errorf("%+v.Unmet = %q, want %q", c.r, got, c.want)
		}
	}
	if s := (Requires{Distro: "debian", Version: "12"}).String(); s != "distro debian, version 12" {
		t.Fatalf("String = %q", s)
	}
}
