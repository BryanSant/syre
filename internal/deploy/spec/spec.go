// Package spec reads a repo's deploy file: how each of its services runs and how its
// health is checked (docs/design/factory.md, "The deploy file"). A repo carries it as
// .syre/deploy.toml:
//
//	[service.api]
//	kind = "binary"                      # binary | compose | static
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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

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
	// Kind is protocol.ServiceBinary (the only kind deployed today).
	Kind protocol.ServiceKind
	// Artifact names the file a pipeline run of the same commit produced (its base name).
	Artifact string
	// Run is the command line; BinToken stands for the artifact's path.
	Run string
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
	Kind     string      `toml:"kind"`
	Artifact string      `toml:"artifact"`
	Run      string      `toml:"run"`
	Secrets  string      `toml:"secrets"`
	Health   *fileHealth `toml:"health"`
	Log      []fileLog   `toml:"log"`
}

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
			Run: strings.TrimSpace(fs.Run), Secrets: strings.TrimSpace(fs.Secrets)}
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
		case protocol.ServiceCompose:
			bad("%s: kind %q is not deployable yet (container services come later); use kind = %q", where, s.Kind, protocol.ServiceBinary)
		case protocol.ServiceStatic:
			bad("%s: kind %q is not deployable yet; use kind = %q", where, s.Kind, protocol.ServiceBinary)
		default:
			if s.Kind == "" {
				bad("%s: kind is required (%q)", where, protocol.ServiceBinary)
			} else {
				bad("%s: unknown kind %q (%q, %q or %q)", where, s.Kind, protocol.ServiceBinary, protocol.ServiceCompose, protocol.ServiceStatic)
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
