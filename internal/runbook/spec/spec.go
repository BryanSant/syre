// Package spec reads a repo's runbook: the ordered, idempotent steps that prepare a host
// (docs/design/runbooks.md). A repo carries it as .syre/host.toml:
//
//	[[step]]
//	name = "caddy"
//	check = "command -v caddy && systemctl is-active --quiet caddy"   # exits 0 when the host already has it
//	apply = ".syre/host/caddy.sh"        # a script in the repo, reviewed like any code
//	privileged = true                    # runs as root (sudo -n), under a grant a person approves
//	timeout = "10m"                      # apply's limit (default 10m; check's is 1m)
//	requires = { os = "linux", distro = "ubuntu" }   # the step runs only where these hold
//
//	[[step]]
//	name = "dns"
//	kind = "tofu"                        # an OpenTofu module (default kind: "script")
//	dir = "infra/dns"                    # its directory in the repo
//	vars = { zone = "example.com" }      # -var name=value
//	backend = { bucket = "tfstate", key = "dns.tfstate" }   # -backend-config key=value
//	secrets = "dns"                      # the environment's secret set, in tofu's environment
//
// A tofu step's check is `tofu plan -detailed-exitcode` (exit 0: nothing to change) and
// its apply `tofu apply` of the plan that check made; it runs where the runbook is
// applied, not as root, and is never proven on a guest (it changes infrastructure, not
// the host).
//
// Machines, environments and approval are not in this file: they live in the hub, so an
// agent that edits the file can change what a host gets (reviewed like any code, proven on
// a disposable guest) but not which hosts get it or who approves it. Applying a runbook is
// the runbook domain's (internal/runbook) and syred's (internal/worker/runbook); this
// package is only the file, so syred and the hub read it alike.
package spec

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Path is where a repo carries its runbook, relative to the repo root.
const Path = ".syre/host.toml"

// Limits of a runbook.
const (
	// MaxSize bounds the runbook's TOML text and each script it names.
	MaxSize = 64 << 10
	// MaxSteps bounds its steps; MaxScripts the distinct scripts they name; MaxTofuDirs
	// the tofu steps' module directories.
	MaxSteps    = 64
	MaxScripts  = 32
	MaxTofuDirs = 8
	// DefaultTimeout is a step's apply limit when it sets none; MaxTimeout the most it may
	// set. CheckTimeout bounds every check (a check only looks).
	DefaultTimeout = 10 * time.Minute
	MaxTimeout     = 2 * time.Hour
	CheckTimeout   = time.Minute
)

// Runbook is a parsed, valid runbook.
type Runbook struct {
	// Steps run in file order.
	Steps []Step
}

// StepKind is what a step runs.
type StepKind string

const (
	// KindScript: a check command and an apply script.
	KindScript StepKind = "script"
	// KindTofu: an OpenTofu module, planned at check time and applied from that plan.
	KindTofu StepKind = "tofu"
)

// Step is one idempotent change to a host.
type Step struct {
	Name string
	Kind StepKind
	// Check is a shell command that exits 0 when the host already has what the step
	// makes; it runs before apply (0: the step is satisfied, apply is skipped) and after it
	// (0: the step worked).
	Check string
	// Apply is the repo path (clean, slash-separated) of the script that makes it.
	Apply string
	// Privileged steps run their check and apply as root (sudo -n on the host), only
	// under a grant a person approved for the environment and the runbook's exact
	// scripts.
	Privileged bool
	// Timeout bounds the apply script (a tofu step's init, plan and apply, each).
	Timeout time.Duration
	// Requires limits the step to hosts that have these (empty: every host).
	Requires Requires
	// Dir is a tofu step's module directory in the repo (clean, slash-separated); Vars its
	// variables, Backend its backend configuration, Secrets the environment's secret set
	// whose values its tofu runs see as environment variables.
	Dir     string
	Vars    map[string]string
	Backend map[string]string
	Secrets string
}

// Requires is what a host must be for a step to run there: the issue hints' os and arch,
// plus the Linux distribution (os-release ID, or one it is like: "debian" takes Ubuntu
// too) and its version (os-release VERSION_ID, or a prefix of it at a dot: "24" takes
// "24.04").
type Requires struct {
	OS      string
	Arch    string
	Distro  string
	Version string
}

// Empty reports whether r holds for every host.
func (r Requires) Empty() bool { return r == Requires{} }

// String is r as a step's skip note shows it ("distro debian, version 12").
func (r Requires) String() string {
	var parts []string
	for _, kv := range [][2]string{{"os", r.OS}, {"arch", r.Arch}, {"distro", r.Distro}, {"version", r.Version}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+" "+kv[1])
		}
	}
	return strings.Join(parts, ", ")
}

// Host is what a step's Requires is judged against: the host's GOOS and GOARCH, and on
// Linux its os-release ID, ID_LIKE and VERSION_ID.
type Host struct {
	OS      string
	Arch    string
	Distro  string
	Like    []string
	Version string
}

// Unmet says what of r host lacks ("" when it has all of it).
func (r Requires) Unmet(host Host) string {
	var miss []string
	if r.OS != "" && r.OS != normalizeOS(host.OS) {
		miss = append(miss, "os "+r.OS)
	}
	if r.Arch != "" && r.Arch != normalizeArch(host.Arch) {
		miss = append(miss, "arch "+r.Arch)
	}
	if r.Distro != "" && r.Distro != lower(host.Distro) && !slices.ContainsFunc(host.Like, func(l string) bool { return lower(l) == r.Distro }) {
		miss = append(miss, "distro "+r.Distro)
	}
	if v := r.Version; v != "" && host.Version != v && !strings.HasPrefix(host.Version, v+".") {
		miss = append(miss, "version "+v)
	}
	if len(miss) == 0 {
		return ""
	}
	return "needs " + strings.Join(miss, ", ")
}

func normalizeOS(s string) string {
	switch s = lower(s); s {
	case "mac", "macos", "osx":
		return "darwin"
	case "win", "win32":
		return "windows"
	}
	return s
}

func normalizeArch(s string) string {
	switch s = lower(s); s {
	case "x86_64", "x64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return s
}

// Scripts lists the distinct scripts the steps name, in the order they first appear.
func (r Runbook) Scripts() []string {
	var out []string
	for _, s := range r.Steps {
		if s.Kind == KindScript && !slices.Contains(out, s.Apply) {
			out = append(out, s.Apply)
		}
	}
	return out
}

// Dirs lists the distinct module directories the tofu steps name, in order.
func (r Runbook) Dirs() []string {
	var out []string
	for _, s := range r.Steps {
		if s.Kind == KindTofu && !slices.Contains(out, s.Dir) {
			out = append(out, s.Dir)
		}
	}
	return out
}

// InDir reports whether the repo path p is a file under the module directory dir.
func InDir(p, dir string) bool { return strings.HasPrefix(p, dir+"/") }

// Privileged reports whether any step runs as root.
func (r Runbook) Privileged() bool {
	return slices.ContainsFunc(r.Steps, func(s Step) bool { return s.Privileged })
}

type file struct {
	Step []fileStep `toml:"step"`
}

type fileStep struct {
	Name       string            `toml:"name"`
	Kind       string            `toml:"kind"`
	Check      string            `toml:"check"`
	Apply      string            `toml:"apply"`
	Privileged bool              `toml:"privileged"`
	Timeout    string            `toml:"timeout"`
	Requires   fileRequires      `toml:"requires"`
	Dir        string            `toml:"dir"`
	Vars       map[string]string `toml:"vars"`
	Backend    map[string]string `toml:"backend"`
	Secrets    string            `toml:"secrets"`
}

type fileRequires struct {
	OS      string `toml:"os"`
	Arch    string `toml:"arch"`
	Distro  string `toml:"distro"`
	Version string `toml:"version"`
}

// nameRe is a step's name: lower case, digits, '-' and '_'.
var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// varRe is a tofu variable's name; backendKeyRe a backend setting's.
var (
	varRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)
	backendKeyRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)
)

// wordRe is an os, arch or distro value; versionRe a version.
var (
	wordRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)
	versionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,31}$`)
)

// hubKeys are keys that name where a runbook is applied or who approves it: the hub holds
// those, so the file refuses them with a message that says so.
var hubKeys = []string{"machine", "machines", "host", "hosts", "target", "targets", "environment", "environments", "env",
	"approval", "approve", "approvers", "grant", "grants", "production", "staging", "sudo", "password"}

// Parse decodes and validates a runbook. Unknown keys are refused (a misspelt key cannot
// silently drop a check, and the file cannot name machines, environments or approval).
// The error lists every problem found.
func Parse(data []byte) (Runbook, error) {
	if len(data) > MaxSize {
		return Runbook{}, fmt.Errorf("the runbook is %d bytes; at most %d", len(data), MaxSize)
	}
	var f file
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Runbook{}, decodeError(err)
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
				errs = append(errs, fmt.Errorf("line %d: %s: machines, environments and approval are set in the hub (Settings → Environments, the approval card), not in the runbook", row, strings.Join(key, ".")))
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

func build(f file) (Runbook, error) {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if len(f.Step) == 0 {
		bad("the runbook has no [[step]]")
	}
	if len(f.Step) > MaxSteps {
		bad("the runbook has %d steps; at most %d", len(f.Step), MaxSteps)
	}
	var out Runbook
	seen := map[string]bool{}
	for i, fs := range f.Step {
		where := fmt.Sprintf("step %d", i+1)
		s := Step{Name: strings.TrimSpace(fs.Name), Kind: StepKind(lower(fs.Kind)), Check: strings.TrimSpace(fs.Check), Privileged: fs.Privileged,
			Timeout: DefaultTimeout}
		if s.Kind == "" {
			s.Kind = KindScript
		}
		switch {
		case s.Name == "":
			bad("%s: name is required", where)
		case !nameRe.MatchString(s.Name):
			bad("%s: name %q: use lower-case letters, digits, '-' and '_'", where, s.Name)
		case seen[s.Name]:
			bad("%s: name %q is used twice", where, s.Name)
		}
		seen[s.Name] = true
		if s.Name != "" {
			where = "step " + s.Name
		}
		switch s.Kind {
		case KindScript:
			scriptStep(where, &s, fs, bad)
		case KindTofu:
			tofuStep(where, &s, fs, bad)
		default:
			bad("%s: kind %q is not %q or %q", where, s.Kind, KindScript, KindTofu)
		}
		if t := strings.TrimSpace(fs.Timeout); t != "" {
			d, err := time.ParseDuration(t)
			switch {
			case err != nil:
				bad("%s: timeout %q: %v", where, t, err)
			case d <= 0 || d > MaxTimeout:
				bad("%s: timeout %s: between 1s and %s", where, t, MaxTimeout)
			default:
				s.Timeout = d
			}
		}
		s.Requires = Requires{OS: normalizeOS(fs.Requires.OS), Arch: normalizeArch(fs.Requires.Arch), Distro: lower(fs.Requires.Distro),
			Version: strings.TrimSpace(fs.Requires.Version)}
		for _, kv := range [][2]string{{"os", s.Requires.OS}, {"arch", s.Requires.Arch}, {"distro", s.Requires.Distro}} {
			if kv[1] != "" && !wordRe.MatchString(kv[1]) {
				bad("%s: requires.%s %q is not a plain name", where, kv[0], kv[1])
			}
		}
		if v := s.Requires.Version; v != "" && !versionRe.MatchString(v) {
			bad("%s: requires.version %q is not a version", where, v)
		}
		if s.Requires.Version != "" && s.Requires.Distro == "" {
			bad("%s: requires.version needs requires.distro (a version of what)", where)
		}
		out.Steps = append(out.Steps, s)
	}
	if n := len(out.Scripts()); n > MaxScripts {
		bad("the runbook names %d scripts; at most %d", n, MaxScripts)
	}
	if n := len(out.Dirs()); n > MaxTofuDirs {
		bad("the runbook names %d tofu module directories; at most %d", n, MaxTofuDirs)
	}
	if len(errs) > 0 {
		return Runbook{}, errors.Join(errs...)
	}
	return out, nil
}

// scriptStep validates a script step: a check and an apply script, nothing of tofu's.
func scriptStep(where string, s *Step, fs fileStep, bad func(string, ...any)) {
	if s.Check == "" {
		bad("%s: check is required: a command that exits 0 when the host already has what the step makes", where)
	}
	apply := strings.TrimSpace(fs.Apply)
	switch {
	case apply == "":
		bad("%s: apply is required: the path of a script in the repo", where)
	case strings.ContainsAny(apply, "\n\r;&|$`<>"):
		bad("%s: apply %q is a path to a script in the repo, not a command line", where, apply)
	default:
		if msg := repoPath(apply); msg != "" {
			bad("%s: apply %q %s", where, apply, msg)
		}
		s.Apply = ScriptPath(apply)
	}
	if fs.Dir != "" || len(fs.Vars) > 0 || len(fs.Backend) > 0 || fs.Secrets != "" {
		bad("%s: dir, vars, backend and secrets are a tofu step's (kind = %q)", where, KindTofu)
	}
}

// tofuStep validates a tofu step: a module directory in the repo, plain variables and
// backend settings, a secret set's name; no check, apply script or root.
func tofuStep(where string, s *Step, fs fileStep, bad func(string, ...any)) {
	if s.Check != "" || strings.TrimSpace(fs.Apply) != "" {
		bad("%s: a tofu step has no check or apply: its check is `tofu plan -detailed-exitcode`, its apply `tofu apply` of that plan", where)
	}
	if s.Privileged {
		bad("%s: a tofu step does not run as root (it changes infrastructure through its providers, not the host)", where)
	}
	dir := strings.TrimSpace(fs.Dir)
	switch {
	case dir == "":
		bad("%s: dir is required: the module's directory in the repo", where)
	default:
		if msg := repoPath(dir); msg != "" {
			bad("%s: dir %q %s", where, dir, msg)
		}
		s.Dir = ScriptPath(dir)
	}
	for k, v := range fs.Vars {
		if !varRe.MatchString(k) {
			bad("%s: vars: %q is not a variable name", where, k)
		}
		if strings.ContainsAny(v, "\n\r") {
			bad("%s: vars.%s is one line", where, k)
		}
	}
	for k, v := range fs.Backend {
		if !backendKeyRe.MatchString(k) {
			bad("%s: backend: %q is not a backend setting's name", where, k)
		}
		if strings.ContainsAny(v, "\n\r") {
			bad("%s: backend.%s is one line", where, k)
		}
	}
	s.Vars, s.Backend = fs.Vars, fs.Backend
	if s.Secrets = strings.TrimSpace(fs.Secrets); s.Secrets != "" && !nameRe.MatchString(s.Secrets) {
		bad("%s: secrets %q is not a secret set's name", where, s.Secrets)
	}
}

func lower(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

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
	if c == ".git" || strings.HasPrefix(c, ".git/") {
		return "is inside .git"
	}
	return ""
}

// ScriptPath is a script's path as the pipeline run reads it at the commit (clean,
// slash-separated).
func ScriptPath(p string) string {
	return path.Clean(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}
