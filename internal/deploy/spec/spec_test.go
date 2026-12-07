package spec

import (
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const example = `
[service.api]
kind = "binary"
artifact = "api-linux-amd64"
run = "{bin} serve --port 8080"
secrets = "api"

[service.api.health]
http = "http://127.0.0.1:8080/healthz"
interval = "30s"
timeout = "3s"
start_grace = "20s"

[[service.api.log]]
match = "panic:|FATAL"

[service.worker]
kind = "binary"
artifact = "worker"
run = "{bin}"
`

func TestParseTheExample(t *testing.T) {
	f, err := Parse([]byte(example))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Services) != 2 || f.Services[0].Name != "api" || f.Services[1].Name != "worker" {
		t.Fatalf("services %+v", f.Services)
	}
	api, ok := f.Service("api")
	if !ok || api.Kind != protocol.ServiceBinary || api.Artifact != "api-linux-amd64" || api.Run != "{bin} serve --port 8080" || api.Secrets != "api" {
		t.Fatalf("api %+v", api)
	}
	if h := api.Health; h == nil || h.HTTP != "http://127.0.0.1:8080/healthz" || h.Interval != 30*time.Second || h.Timeout != 3*time.Second || h.StartGrace != 20*time.Second {
		t.Fatalf("health %+v", api.Health)
	}
	if len(api.Logs) != 1 || api.Logs[0] != "panic:|FATAL" {
		t.Fatalf("logs %+v", api.Logs)
	}
	w, _ := f.Service("worker")
	if w.Health != nil || w.Secrets != "" {
		t.Fatalf("worker %+v", w)
	}
}

func TestHealthDefaults(t *testing.T) {
	f, err := Parse([]byte(`
[service.api]
kind = "binary"
artifact = "api"
run = "{bin}"
[service.api.health]
http = "https://127.0.0.1:8443/healthz"
`))
	if err != nil {
		t.Fatal(err)
	}
	h := f.Services[0].Health
	if h.Interval != DefaultInterval || h.Timeout != DefaultTimeout || h.StartGrace != DefaultStartGrace {
		t.Fatalf("defaults %+v", h)
	}
}

// Every problem is reported, each with where it is.
func TestParseReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte(`
[service.api]
kind = "binary"
artifact = "dist/api"
run = "./api serve"
secrets = "Bad Name"

[service.api.health]
http = "127.0.0.1:8080/healthz"
interval = "soon"
timeout = "2m"

[[service.api.log]]
match = "(unclosed"

[service.web]
kind = "compose"
artifact = "x"

[service.shop]
kind = "compose"
compose = "../compose.yaml"
images = { "bad name!" = "Web" }

[service.site]
kind = "static"

[service.x]

[service."Upper"]
kind = "binary"
artifact = "u"
run = "{bin}"
`))
	if err == nil {
		t.Fatal("parsed")
	}
	for _, want := range []string{
		`service api: artifact "dist/api" is a path`,
		"service api: run must start the artifact: write {bin}",
		`service api: secrets "Bad Name"`,
		`service api: health: http "127.0.0.1:8080/healthz" is not an http:// or https:// URL`,
		`service api: health: interval "soon" is not a duration`,
		"service api: health: timeout 2m0s must be at least",
		`service api: log 1: match "(unclosed"`,
		`service web: a compose service names its compose file`,
		"service web: artifact and run are a binary service's",
		"service web: images maps each compose service",
		`service shop: compose "../compose.yaml" is not a file in the repo`,
		`service shop: images: "bad name!" is not a compose service name`,
		`service shop: images.bad name!: "Web" is not an image name`,
		`service site: kind "static" is not deployable yet`,
		"service x: kind is required",
		"service Upper: a service name is lower-case",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

// The file cannot say where a service runs or who approves it; other unknown keys are
// refused too.
func TestParseRefusesMachinesEnvironmentsAndApproval(t *testing.T) {
	for _, tc := range []struct{ name, toml, want string }{
		{"machine", "[service.api]\nkind = \"binary\"\nartifact = \"a\"\nrun = \"{bin}\"\nmachine = \"vps-1\"\n", "service.api.machine: machines, environments and approval are set in the hub"},
		{"environment table", "[environment.production]\ntargets = [\"vps-1\"]\n", "machines, environments and approval are set in the hub"},
		{"approval", "[service.api]\nkind = \"binary\"\nartifact = \"a\"\nrun = \"{bin}\"\nrequires_approval = false\n", "machines, environments and approval are set in the hub"},
		{"typo", "[service.api]\nkind = \"binary\"\nartifact = \"a\"\nrun = \"{bin}\"\nhelth = 1\n", "unknown key service.api.helth"},
		{"empty", "", "declares no service"},
		{"too large", strings.Repeat("#", MaxSize+1), "at most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A compose service names its compose file and maps compose services to the images the
// pipeline builds.
func TestParseComposeService(t *testing.T) {
	f, err := Parse([]byte(`
[service.shop]
kind = "compose"
compose = "./deploy/compose.yaml"
images = { web = "shop-web", worker = "shop-web" }
secrets = "shop"

[service.shop.health]
http = "http://127.0.0.1:8081/healthz"
`))
	if err != nil {
		t.Fatal(err)
	}
	sv, _ := f.Service("shop")
	if sv.Kind != protocol.ServiceCompose || sv.Compose != "deploy/compose.yaml" || sv.Images["web"] != "shop-web" ||
		sv.Images["worker"] != "shop-web" || sv.Secrets != "shop" || sv.Health == nil || sv.Artifact != "" {
		t.Fatalf("shop %+v", sv)
	}
	if _, err := Parse([]byte("[service.api]\nkind = \"binary\"\nartifact = \"a\"\nrun = \"{bin}\"\ncompose = \"c.yaml\"\n")); err == nil ||
		!strings.Contains(err.Error(), "compose, images and image are a compose or image service's") {
		t.Fatalf("a binary service with a compose file: %v", err)
	}
}

// A compose service may pin an external image by digest; a tag alone is refused.
func TestParseExternalImage(t *testing.T) {
	const pinned = "ghcr.io/acme/db@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f, err := Parse([]byte("[service.shop]\nkind = \"compose\"\ncompose = \"compose.yaml\"\nimages = { web = \"shop-web\", db = \"" + pinned + "\" }\n"))
	if err != nil {
		t.Fatal(err)
	}
	sv, _ := f.Service("shop")
	if sv.Images["db"] != pinned || !ExternalImage(sv.Images["db"]) || ExternalImage(sv.Images["web"]) {
		t.Fatalf("shop %+v", sv)
	}
	for _, bad := range []string{"ghcr.io/acme/db:16", "acme/db@sha256:0123", "ghcr.io/Acme/db@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"} {
		_, err := Parse([]byte("[service.shop]\nkind = \"compose\"\ncompose = \"compose.yaml\"\nimages = { db = \"" + bad + "\" }\n"))
		if err == nil || !strings.Contains(err.Error(), "images.db") {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

// An image service names one image (a pipeline image, or an external one pinned by
// digest) and nothing a machine runs.
func TestParseImageService(t *testing.T) {
	const pinned = "ghcr.io/acme/api@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f, err := Parse([]byte(`[service.api]
kind = "image"
image = "api"

[service.db]
kind = "image"
image = "` + pinned + `"
`))
	if err != nil {
		t.Fatal(err)
	}
	api, _ := f.Service("api")
	db, _ := f.Service("db")
	if api.Kind != protocol.ServiceImage || api.Image != "api" || db.Image != pinned {
		t.Fatalf("api %+v db %+v", api, db)
	}
	for bad, want := range map[string]string{
		"[service.api]\nkind = \"image\"\n":                                                                    "names its image",
		"[service.api]\nkind = \"image\"\nimage = \"ghcr.io/acme/api:v1\"\n":                                   "pinned by digest",
		"[service.api]\nkind = \"image\"\nimage = \"api\"\nrun = \"x\"\n":                                      "an image service names its image",
		"[service.api]\nkind = \"image\"\nimage = \"api\"\nsecrets = \"api\"\n":                                "the cluster that runs",
		"[service.api]\nkind = \"compose\"\ncompose = \"c.yaml\"\nimages = { a = \"api\" }\nimage = \"api\"\n": "image is an image service's",
	} {
		if _, err := Parse([]byte(bad)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", bad, err, want)
		}
	}
}
