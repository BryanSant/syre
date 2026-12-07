package spec

import (
	"slices"
	"strings"
	"testing"
)

func names(steps []Step) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.Name)
	}
	return out
}

func TestParsePlanExample(t *testing.T) {
	p, err := Parse([]byte(`
# .syre/pipeline.toml
[[step]]
name = "test"
run = "go test ./..."

[[step]]
name = "build"
run = "make dist"
needs = ["test"]
release = true
requires = { os = "linux", arch = "amd64" }
artifacts = ["dist/api-linux-amd64"]

[[image]]
name = "api"
containerfile = "Containerfile"

[[image]]
name = "worker"
containerfile = "deploy/worker/Containerfile"
context = "deploy/worker/"
target = "runtime"
args = { VERSION = "1.2", GOFLAGS = "-trimpath" }
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(p.Steps); !slices.Equal(got, []string{"test", "build"}) {
		t.Fatalf("steps = %v", got)
	}
	if got := names(p.GateSteps()); !slices.Equal(got, []string{"test"}) {
		t.Fatalf("gate steps = %v", got)
	}
	build, ok := p.Step("build")
	if !ok || !build.Release || build.Requires.OS != "linux" || build.Requires.Arch != "amd64" ||
		!slices.Equal(build.Artifacts, []string{"dist/api-linux-amd64"}) || build.Run != "make dist" {
		t.Fatalf("build = %+v", build)
	}
	if len(p.Images) != 2 || p.Images[0].Name != "api" || p.Images[0].Containerfile != "Containerfile" || p.Images[0].BuildContext() != "." {
		t.Fatalf("images = %+v", p.Images)
	}
	if w := p.Images[1]; w.BuildContext() != "deploy/worker" || w.Target != "runtime" || w.Args["VERSION"] != "1.2" {
		t.Fatalf("worker image = %+v", w)
	}
	// A pipeline that builds images needs a machine with a container runtime.
	if r := p.Requires(); !r.Container || r.OS != "linux" {
		t.Fatalf("requires = %+v", r)
	}
	if ImageStepName("api") != "image:api" {
		t.Fatal(ImageStepName("api"))
	}
}

func TestParseOrdersByNeedsStably(t *testing.T) {
	p, err := Parse([]byte(`
[[step]]
name = "e2e"
run = "make e2e"
needs = ["build", "lint"]

[[step]]
name = "lint"
run = "make lint"

[[step]]
name = "build"
run = "make build"
needs = ["gen"]

[[step]]
name = "gen"
run = "make gen"

[[step]]
name = "docs"
run = "make docs"
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"lint", "gen", "build", "e2e", "docs"}
	if got := names(p.Steps); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	// Ordering is deterministic.
	for range 20 {
		again, _ := Parse([]byte(`
[[step]]
name = "b"
run = "x"
[[step]]
name = "a"
run = "y"
`))
		if got := names(again.Steps); !slices.Equal(got, []string{"b", "a"}) {
			t.Fatalf("independent steps keep file order, got %v", got)
		}
	}
}

func TestParseRequiresUsesHintVocabulary(t *testing.T) {
	p, err := Parse([]byte(`
[[step]]
name = "cuda"
run = "make cuda"
requires = { os = "linux", gpu = true, min_ram_gb = 32, tools = ["nvcc"], machine = "big" }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := p.Steps[0].Requires
	if r.OS != "linux" || !r.GPU || r.MinRAMGB != 32 || !slices.Equal(r.Tools, []string{"nvcc"}) || r.Machine != "big" {
		t.Fatalf("requires = %+v", r)
	}
}

// Requires is the union of the steps' requires: a pipeline run places one machine for
// every step.
func TestPipelineRequiresIsTheUnion(t *testing.T) {
	p, err := Parse([]byte(`
[[step]]
name = "test"
run = "go test ./..."
requires = { tools = ["go"], min_ram_gb = 8 }

[[step]]
name = "cuda"
run = "make cuda"
requires = { os = "linux", gpu = true, min_ram_gb = 32, tools = ["nvcc", "go"] }

[[step]]
name = "pkg"
run = "make pkg"
release = true
requires = { os = "Linux", arch = "amd64" }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := p.Requires()
	if r.OS != "linux" || r.Arch != "amd64" || !r.GPU || r.MinRAMGB != 32 || !slices.Equal(r.Tools, []string{"go", "nvcc"}) || r.Machine != "" {
		t.Fatalf("union = %+v", r)
	}
	plain, _ := Parse([]byte("[[step]]\nname = \"a\"\nrun = \"x\"\n"))
	if u := plain.Requires(); u.OS != "" || u.GPU || len(u.Tools) != 0 || u.MinRAMGB != 0 {
		t.Fatalf("no requires gave %+v", u)
	}
}

func TestParseRefuses(t *testing.T) {
	cases := []struct {
		name, toml, want string
	}{
		{"empty", ``, "no [[step]]"},
		{"unknown top key", "foo = 1\n[[step]]\nname = \"a\"\nrun = \"x\"\n", "unknown key foo"},
		{"unknown step key", "[[step]]\nname = \"a\"\nrun = \"x\"\ntimeout = \"5m\"\n", "line 4: unknown key step.timeout"},
		{"unknown requires key", "[[step]]\nname = \"a\"\nrun = \"x\"\nrequires = { cpu = 4 }\n", "unknown key step.requires.cpu"},
		{"no name", "[[step]]\nrun = \"x\"\n", "step 1 has no name"},
		{"bad name", "[[step]]\nname = \"a b\"\nrun = \"x\"\n", `step "a b": a name uses`},
		{"duplicate", "[[step]]\nname = \"a\"\nrun = \"x\"\n[[step]]\nname = \"a\"\nrun = \"y\"\n", `two steps are named "a"`},
		{"empty run", "[[step]]\nname = \"a\"\nrun = \"  \"\n", `step "a" has an empty run`},
		{"unknown need", "[[step]]\nname = \"a\"\nrun = \"x\"\nneeds = [\"b\"]\n", `step "a" needs unknown step "b"`},
		{"self need", "[[step]]\nname = \"a\"\nrun = \"x\"\nneeds = [\"a\"]\n", `step "a" needs itself`},
		{"gate needs release", "[[step]]\nname = \"b\"\nrun = \"x\"\nrelease = true\n[[step]]\nname = \"a\"\nrun = \"y\"\nneeds = [\"b\"]\n", "a gate step can only need gate steps"},
		{"cycle", "[[step]]\nname = \"a\"\nrun = \"x\"\nneeds = [\"c\"]\n[[step]]\nname = \"b\"\nrun = \"y\"\nneeds = [\"a\"]\n[[step]]\nname = \"c\"\nrun = \"z\"\nneeds = [\"b\"]\n", "a -> c -> b -> a"},
		{"artifact escapes", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"../secret\"]\n", `artifact "../secret" leaves the repo`},
		{"artifact escapes after clean", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"dist/../../x\"]\n", "leaves the repo"},
		{"artifact absolute", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"/etc/passwd\"]\n", "is absolute"},
		{"artifact drive", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"C:\\\\x\"]\n", "is absolute"},
		{"artifact bad glob", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"dist/[a-\"]\n", "not a valid glob pattern"},
		{"artifact names clash", "[[step]]\nname = \"a\"\nrun = \"x\"\nartifacts = [\"dist/api\"]\n[[step]]\nname = \"b\"\nrun = \"y\"\nartifacts = [\"other/api\"]\n", `artifacts "dist/api" and "other/api" are both named "api"`},
		{"agent requirement", "[[step]]\nname = \"a\"\nrun = \"x\"\nrequires = { agent = \"claude\" }\n", "not an agent"},
		{"image without containerfile", "[[image]]\nname = \"api\"\n", `image "api" has no containerfile`},
		{"image escapes", "[[image]]\nname = \"api\"\ncontainerfile = \"../Containerfile\"\n", "leaves the repo"},
		{"image upper case", "[[image]]\nname = \"Api\"\ncontainerfile = \"C\"\n", "an OCI repository name"},
		{"image context escapes", "[[image]]\nname = \"api\"\ncontainerfile = \"C\"\ncontext = \"../x\"\n", `context "../x" leaves the repo`},
		{"image bad arg", "[[image]]\nname = \"api\"\ncontainerfile = \"C\"\nargs = { \"A-B\" = \"x\" }\n", `build argument "A-B" is not a variable name`},
		{"image bad target", "[[image]]\nname = \"api\"\ncontainerfile = \"C\"\ntarget = \"a b\"\n", `target "a b" is not a stage name`},
		{"syntax", "[[step]\nname = \"a\"\n", "line 1"},
		{"os disagrees", "[[step]]\nname = \"a\"\nrun = \"x\"\nrequires = { os = \"linux\" }\n[[step]]\nname = \"b\"\nrun = \"y\"\nrequires = { os = \"windows\" }\n", `steps "a" and "b" require different os (linux, windows)`},
		{"machine disagrees", "[[step]]\nname = \"a\"\nrun = \"x\"\nrequires = { machine = \"m1\" }\n[[step]]\nname = \"b\"\nrun = \"y\"\nrequires = { machine = \"m2\" }\n", "one machine runs a whole pipeline run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			if err == nil {
				t.Fatalf("Parse accepted %q", tc.toml)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestParseReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte("[[step]]\nname = \"a\"\nrun = \"\"\n[[step]]\nname = \"b\"\nrun = \"x\"\nneeds = [\"zz\"]\n"))
	if err == nil || !strings.Contains(err.Error(), "empty run") || !strings.Contains(err.Error(), `unknown step "zz"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestParseRefusesOversize(t *testing.T) {
	big := "[[step]]\nname = \"a\"\nrun = \"" + strings.Repeat("x", MaxSize) + "\"\n"
	if _, err := Parse([]byte(big)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("error = %v", err)
	}
}

// An artifact is named by its file name; globs are accepted and named per matched file.
func TestArtifactNames(t *testing.T) {
	p, err := Parse([]byte("[[step]]\nname = \"build\"\nrun = \"make\"\nartifacts = [\"dist/api-linux-amd64\", \"dist/*.tar.gz\", \"./docs//api.pdf\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Steps[0].Artifacts; len(got) != 3 {
		t.Fatalf("artifacts %v", got)
	}
	for _, tc := range []struct{ path, name, clean string }{
		{"dist/api-linux-amd64", "api-linux-amd64", "dist/api-linux-amd64"},
		{"./docs//api.pdf", "api.pdf", "docs/api.pdf"},
		{`bin\syre.exe`, "syre.exe", "bin/syre.exe"},
	} {
		if n := ArtifactName(tc.path); n != tc.name {
			t.Errorf("ArtifactName(%q) = %q, want %q", tc.path, n, tc.name)
		}
		if c := ArtifactPath(tc.path); c != tc.clean {
			t.Errorf("ArtifactPath(%q) = %q, want %q", tc.path, c, tc.clean)
		}
	}
	if !IsArtifactGlob("dist/*.tar.gz") || !IsArtifactGlob("dist/api-[ab]") || IsArtifactGlob("dist/api") {
		t.Fatal("IsArtifactGlob")
	}
}
