// Package spec reads a repo's deploy file: how each of its services runs and how its
// health is checked (docs/design/factory.md, "The deploy file"). A repo carries it as
// .syre/deploy.toml:
//
//	[service.api]
//	kind = "binary"                      # binary | compose (static: not yet)
//	artifact = "api-linux-amd64"
//	run = "{bin} serve --port 8080"
//	secrets = "api"                      # name of a hub-held secret set, never values
//
//	[service.api.health]
//	http = "http://127.0.0.1:8080/healthz"
//	interval = "30s"
//	timeout = "3s"
//	start_grace = "20s"
//
//	[[service.api.log]]
//	match = "panic:|FATAL"
//
//	[service.web]
//	kind = "compose"                     # a compose project built from the repo's images
//	compose = "deploy/compose.yaml"      # the compose file, a path in the repo
//	images = { app = "web" }             # compose service -> [[image]] the pipeline builds
//	                                     # or an external image pinned by digest:
//	                                     # { db = "ghcr.io/acme/db@sha256:…" }
//
//	[service.shop]
//	kind = "image"                       # an image a gitops environment's manifests run
//	image = "shop"                       # [[image]] the pipeline builds, or an external
//	                                     # image pinned by digest
//
// Machines, environments and approval policy are not in this file: they live in the hub,
// so an agent that edits the file can change how a service runs (reviewed like any code)
// but not where it runs or who approves it. The releases and deploys themselves are the
// deploy domain's (internal/deploy); this package is only the file, so syred and the hub
// read it alike.
package spec

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/BryanSant/syre/internal/oci"
	pipelinespec "github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
)

// Path is where a repo carries its deploy file, relative to the repo root.
const Path = ".syre/deploy.toml"

// MaxSize bounds a deploy file's TOML text.
const MaxSize = 64 << 10

// BinToken stands for the artifact's path on the target in a binary service's run.
const BinToken = "{bin}"

// Health check defaults and bounds.
const (
	DefaultInterval   = 30 * time.Second
	DefaultTimeout    = 3 * time.Second
	DefaultStartGrace = 20 * time.Second
	MinInterval       = time.Second
	MaxInterval       = time.Hour
	MinTimeout        = 100 * time.Millisecond
	MaxStartGrace     = 30 * time.Minute
	// MaxLogMatchers bounds a service's log matchers.
	MaxLogMatchers = 16
)

// File is a parsed, valid deploy file.
type File struct {
	// Services are the file's services, by name.
	Services []Service
}

// Service is one deployable.
type Service struct {
	Name string
	// Kind is protocol.ServiceBinary, protocol.ServiceCompose or protocol.ServiceImage.
	Kind protocol.ServiceKind
	// Artifact names the file a pipeline run of the same commit produced (its base name);
	// a binary service's.
	Artifact string
	// Run is the command line; BinToken stands for the artifact's path (a binary
	// service's).
	Run string
	// Compose is the repo path of a compose service's compose file; Images maps each
	// compose service the release pins to the pipeline image ([[image]] name) a run of the
	// same commit built, or to an external image pinned by digest
	// ("ghcr.io/acme/db@sha256:…", ExternalImage), which the target pulls from its
	// registry with a credential the hub mints.
	Compose string
	Images  map[string]string
	// Image is an image service's image: a pipeline image ([[image]] name) or an external
	// image pinned by digest. A gitops environment writes its digest into the manifests
	// it runs from (docs/design/gitops.md); syred deploys none.
	Image string
	// Secrets names the environment's secret set the service reads ("" none).
	Secrets string
	// Health is the service's health check (nil: none).
	Health *Health
	// Logs are RE2 regular expressions that mark a failing service in its output.
	Logs []string
}

// Health is a service's HTTP health check.
type Health struct {
	HTTP       string
	Interval   time.Duration
	Timeout    time.Duration
	StartGrace time.Duration
}

// Service returns the service called name.
func (f File) Service(name string) (Service, bool) {
	i := slices.IndexFunc(f.Services, func(s Service) bool { return s.Name == name })
	if i < 0 {
		return Service{}, false
	}
	return f.Services[i], true
}

type file struct {
	Service map[string]fileService `toml:"service"`
}

type fileService struct {
	Kind     string            `toml:"kind"`
	Artifact string            `toml:"artifact"`
	Run      string            `toml:"run"`
	Compose  string            `toml:"compose"`
	Images   map[string]string `toml:"images"`
	Image    string            `toml:"image"`
	Secrets  string            `toml:"secrets"`
	Health   *fileHealth       `toml:"health"`
	Log      []fileLog         `toml:"log"`
}

// composeServiceRe is a service name in a compose file (the Compose specification's).
var composeServiceRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// ValidComposeService reports whether s may name a service of a compose file.
func ValidComposeService(s string) bool { return composeServiceRe.MatchString(s) }

type fileHealth struct {
	HTTP       string `toml:"http"`
	Interval   string `toml:"interval"`
	Timeout    string `toml:"timeout"`
	StartGrace string `toml:"start_grace"`
}

type fileLog struct {
	Match string `toml:"match"`
}

// nameRe is a service's or secret set's name: lower case, digits, '-' and '_' (a
// systemd unit and a file name on the target).
var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidName reports whether s may name a service or a secret set.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// hubKeys are keys that name where a service runs or who approves it: the hub holds
// those, so the file refuses them with a message that says so.
var hubKeys = []string{"machine", "machines", "target", "targets", "environment", "environments", "env",
	"approval", "approve", "requires_approval", "approvers", "production", "staging"}

// Parse decodes and validates a deploy file. Unknown keys are refused (a misspelt key
// cannot silently drop a check, and the file cannot name machines, environments or
// approval). The error lists every problem found.
func Parse(data []byte) (File, error) {
	if len(data) > MaxSize {
		return File{}, fmt.Errorf("the deploy file is %d bytes; at most %d", len(data), MaxSize)
	}
	var f file
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return File{}, decodeError(err)
	}
	return build(f)
}

func decodeError(err error) error {
	var strict *toml.StrictMissingError
	if errors.As(err, &strict) {
		var errs []error
		for _, e := range strict.Errors {
			row, _ := e.Position()
			key := e.Key()
			if slices.ContainsFunc(key, func(k string) bool { return slices.Contains(hubKeys, strings.ToLower(k)) }) {
				errs = append(errs, fmt.Errorf("line %d: %s: machines, environments and approval are set in the hub (Settings → Environments), not in the deploy file", row, strings.Join(key, ".")))
				continue
			}
			errs = append(errs, fmt.Errorf("line %d: unknown key %s", row, strings.Join(key, ".")))
		}
		return errors.Join(errs...)
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		row, col := de.Position()
		return fmt.Errorf("line %d, column %d: %s", row, col, strings.TrimPrefix(de.Error(), "toml: "))
	}
	return err
}

func build(f file) (File, error) {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if len(f.Service) == 0 {
		bad("the deploy file declares no service ([service.<name>])")
	}
	names := make([]string, 0, len(f.Service))
	for name := range f.Service {
		names = append(names, name)
	}
	slices.Sort(names)
	var out File
	for _, name := range names {
		fs := f.Service[name]
		where := "service " + name
		if !ValidName(name) {
			bad("%s: a service name is lower-case letters, digits, '-' and '_' (at most 63)", where)
		}
		s := Service{Name: name, Kind: protocol.ServiceKind(strings.TrimSpace(fs.Kind)), Artifact: strings.TrimSpace(fs.Artifact),
			Run: strings.TrimSpace(fs.Run), Compose: strings.TrimSpace(fs.Compose), Secrets: strings.TrimSpace(fs.Secrets)}
		switch s.Kind {
		case protocol.ServiceBinary:
			switch {
			case s.Artifact == "":
				bad("%s: a binary service names its artifact (the file a release step of the pipeline builds)", where)
			case strings.ContainsAny(s.Artifact, `/\`):
				bad("%s: artifact %q is a path; name the file (its base name), as the pipeline run lists it", where, s.Artifact)
			}
			switch {
			case s.Run == "":
				bad("%s: run is required (the command line, with %s for the artifact)", where, BinToken)
			case !strings.Contains(s.Run, BinToken):
				bad("%s: run must start the artifact: write %s where its path goes", where, BinToken)
			}
			if s.Compose != "" || len(fs.Images) > 0 || fs.Image != "" {
				bad("%s: compose, images and image are a compose or image service's; a binary service runs its artifact", where)
			}
		case protocol.ServiceCompose:
			s.Images = composeImages(where, s, fs.Images, bad)
			if s.Compose != "" {
				s.Compose = ComposePath(s.Compose)
			}
			if fs.Image != "" {
				bad("%s: image is an image service's; a compose service maps its images (images = { app = \"api\" })", where)
			}
		case protocol.ServiceImage:
			s.Image = strings.TrimSpace(fs.Image)
			imageService(where, s, fs, bad)
		case protocol.ServiceStatic:
			bad("%s: kind %q is not deployable yet; use kind = %q, %q or %q", where, s.Kind, protocol.ServiceBinary, protocol.ServiceCompose, protocol.ServiceImage)
		default:
			if s.Kind == "" {
				bad("%s: kind is required (%q, %q or %q)", where, protocol.ServiceBinary, protocol.ServiceCompose, protocol.ServiceImage)
			} else {
				bad("%s: unknown kind %q (%q, %q, %q or %q)", where, s.Kind, protocol.ServiceBinary, protocol.ServiceCompose, protocol.ServiceImage, protocol.ServiceStatic)
			}
		}
		if s.Secrets != "" && !ValidName(s.Secrets) {
			bad("%s: secrets %q: a secret set's name is lower-case letters, digits, '-' and '_'", where, s.Secrets)
		}
		if fs.Health != nil {
			s.Health = health(where, *fs.Health, bad)
		}
		if len(fs.Log) > MaxLogMatchers {
			bad("%s: %d log matchers; at most %d", where, len(fs.Log), MaxLogMatchers)
		}
		for i, l := range fs.Log {
			m := strings.TrimSpace(l.Match)
			if m == "" {
				bad("%s: log %d: match is required", where, i+1)
				continue
			}
			if _, err := regexp.Compile(m); err != nil {
				bad("%s: log %d: match %q: %v", where, i+1, m, err)
				continue
			}
			s.Logs = append(s.Logs, m)
		}
		out.Services = append(out.Services, s)
	}
	if len(errs) > 0 {
		return File{}, errors.Join(errs...)
	}
	return out, nil
}

// composeImages validates a compose service: its compose file is a path in the repo, it
// pins at least one compose service to an image, it has no artifact or run.
func composeImages(where string, s Service, images map[string]string, bad func(string, ...any)) map[string]string {
	switch {
	case s.Compose == "":
		bad("%s: a compose service names its compose file (compose = \"compose.yaml\", a path in the repo)", where)
	default:
		if msg := repoPath(s.Compose); msg != "" {
			bad("%s: compose %q %s", where, s.Compose, msg)
		}
	}
	if s.Artifact != "" || s.Run != "" {
		bad("%s: artifact and run are a binary service's; a compose service runs its compose file", where)
	}
	if len(images) == 0 {
		bad("%s: images maps each compose service the release pins to an image the pipeline builds (images = { app = \"api\" })", where)
	}
	out := make(map[string]string, len(images))
	for svc, img := range images {
		img = strings.TrimSpace(img)
		if !ValidComposeService(svc) {
			bad("%s: images: %q is not a compose service name", where, svc)
		}
		switch {
		case ExternalImage(img):
			ref, err := oci.ParseReference(img)
			switch {
			case err != nil:
				bad("%s: images.%s: %v", where, svc, err)
			case ref.Digest == "":
				bad("%s: images.%s: an external image is pinned by digest (%s@sha256:…), so a release runs exactly it", where, svc, img)
			}
		case !pipelinespec.ValidImageName(img):
			bad("%s: images.%s: %q is not an image name of the pipeline ([[image]] name) or an external image (host/name@sha256:…)", where, svc, img)
		}
		out[svc] = img
	}
	return out
}

// imageService validates an image service: one image (a pipeline image or an external one
// pinned by digest) and nothing a machine runs: no artifact, run, compose file, health
// check or log matcher (the cluster the manifests describe runs and watches it).
func imageService(where string, s Service, fs fileService, bad func(string, ...any)) {
	switch {
	case s.Image == "":
		bad("%s: an image service names its image (image = \"api\", an [[image]] of the pipeline, or host/name@sha256:…)", where)
	case ExternalImage(s.Image):
		ref, err := oci.ParseReference(s.Image)
		switch {
		case err != nil:
			bad("%s: image: %v", where, err)
		case ref.Digest == "":
			bad("%s: image: an external image is pinned by digest (%s@sha256:…), so a release runs exactly it", where, s.Image)
		}
	case !pipelinespec.ValidImageName(s.Image):
		bad("%s: image %q is not an image name of the pipeline ([[image]] name) or an external image (host/name@sha256:…)", where, s.Image)
	}
	if s.Artifact != "" || s.Run != "" || s.Compose != "" || len(fs.Images) > 0 {
		bad("%s: artifact, run, compose and images are a binary or compose service's; an image service names its image", where)
	}
	if fs.Health != nil || len(fs.Log) > 0 || s.Secrets != "" {
		bad("%s: health, log and secrets are for what syred runs; the cluster that runs an image service checks it", where)
	}
}

// ExternalImage reports whether an images value names an external image (a registry
// reference: it has a "/", which no pipeline image name has) rather than a pipeline
// image.
func ExternalImage(img string) bool { return strings.Contains(img, "/") }

// repoPath says why p is not a path to a file in the repo ("" when it is).
func repoPath(p string) string {
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':') {
		return "is absolute; use a path relative to the repo root"
	}
	c := path.Clean(s)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "is not a file in the repo"
	}
	return ""
}

// ComposePath is a compose file's path as the pipeline run reads it at the commit (clean,
// slash-separated).
func ComposePath(p string) string {
	return path.Clean(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}

// health validates a health table, filling the defaults.
func health(where string, h fileHealth, bad func(string, ...any)) *Health {
	where += ": health"
	out := &Health{HTTP: strings.TrimSpace(h.HTTP), Interval: DefaultInterval, Timeout: DefaultTimeout, StartGrace: DefaultStartGrace}
	if out.HTTP == "" {
		bad("%s: http is required (the URL a GET must answer 2xx)", where)
	} else if u, err := url.Parse(out.HTTP); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		bad("%s: http %q is not an http:// or https:// URL", where, out.HTTP)
	}
	dur := func(key, v string, into *time.Duration) {
		if v = strings.TrimSpace(v); v == "" {
			return
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			bad("%s: %s %q is not a duration (like \"30s\")", where, key, v)
			return
		}
		*into = d
	}
	dur("interval", h.Interval, &out.Interval)
	dur("timeout", h.Timeout, &out.Timeout)
	dur("start_grace", h.StartGrace, &out.StartGrace)
	if out.Interval < MinInterval || out.Interval > MaxInterval {
		bad("%s: interval %s is outside %s..%s", where, out.Interval, MinInterval, MaxInterval)
	}
	if out.Timeout < MinTimeout || out.Timeout > out.Interval {
		bad("%s: timeout %s must be at least %s and at most the interval", where, out.Timeout, MinTimeout)
	}
	if out.StartGrace > MaxStartGrace {
		bad("%s: start_grace %s is longer than %s", where, out.StartGrace, MaxStartGrace)
	}
	return out
}
