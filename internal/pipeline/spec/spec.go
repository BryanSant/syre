// Package spec reads a repo's pipeline: the ordered steps that verify a change and
// build its artifacts (docs/design/factory.md, "The pipeline file"). A repo carries it as
// .syre/pipeline.toml; a repo that cannot carry the file has the same TOML stored in the
// hub. Both go through Parse.
//
//	[[step]]
//	name = "test"
//	run = "go test ./..."
//
//	[[step]]
//	name = "build"
//	run = "make dist"
//	needs = ["test"]
//	release = true                       # runs on a commit, not at the issue gate
//	requires = { os = "linux", arch = "amd64" }
//	artifacts = ["dist/api-linux-amd64"]
//
//	[[image]]
//	name = "api"
//	containerfile = "Containerfile"
//
// Steps without release = true are the issue gate: syred runs them in the agent's
// checkout when a turn ends. A pipeline run at a commit runs every step. The runs
// themselves are the pipeline domain's (internal/pipeline); this package is only the
// file, so syred reads it without the hub's code.
package spec

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/BryanSant/syre/internal/fleet"
)

// Dir is the repo directory that holds Syre's spec files. A run whose diff touches it
// cannot weaken its own gate: the gate reads the pipeline from the run's base commit.
const Dir = ".syre"

// Path is where a repo carries its pipeline, relative to the repo root.
const Path = Dir + "/pipeline.toml"

// MaxSize bounds a pipeline's TOML text (the file or the hub-stored copy).
const MaxSize = 64 << 10

// Pipeline is a parsed, valid pipeline.
type Pipeline struct {
	// Steps are every step in run order: each step after the steps it needs, otherwise
	// in file order.
	Steps []Step
	// Images are the container images the pipeline builds (F6), in file order.
	Images []Image
}

// Step is one shell command of a pipeline.
type Step struct {
	Name string `toml:"name"`
	// Run is the shell command (sh -c on Unix; Git Bash, else PowerShell, on Windows).
	Run string `toml:"run"`
	// Needs names steps that must pass first.
	Needs []string `toml:"needs"`
	// Release marks a step that runs on a pipeline run at a commit only, never at the
	// issue gate.
	Release bool `toml:"release"`
	// Requires is what the machine running the step must have, in the vocabulary of
	// issue hints (os, arch, gpu, min_ram_gb, tools, machine).
	Requires fleet.Requires `toml:"requires"`
	// Artifacts are the files the step produces: repo-relative paths or glob patterns
	// (path.Match syntax per path segment: *, ?, [a-z]). After a passing pipeline run at a
	// commit each matched file is uploaded to the hub's blob store as an artifact named by
	// its file name (ArtifactName); a path that matches no file fails the step.
	Artifacts []string `toml:"artifacts"`
}

// Image is a container image the pipeline builds (docs/design/factory.md, "Images").
// After every step of a run at a commit passed, the machine builds it with its container
// runtime (rootless Podman first, then Docker) from the checkout, so a Containerfile may
// COPY what the steps built; the image goes into the hub's registry as
// <project>/<name>, tagged with the commit.
type Image struct {
	// Name is the image's repository under the project (lower-case letters, digits and
	// '.', '_', '-' between them, as the OCI spec allows a repository component).
	Name string `toml:"name"`
	// Containerfile is the repo-relative path of its Containerfile (Dockerfile).
	Containerfile string `toml:"containerfile"`
	// Context is the repo-relative build context directory ("": the repo root).
	Context string `toml:"context"`
	// Target is the stage of a multi-stage Containerfile to build ("": the last).
	Target string `toml:"target"`
	// Args are build arguments (--build-arg KEY=value), by name.
	Args map[string]string `toml:"args"`
}

// BuildContext is the image's build context, a clean slash-separated repo path ("." for
// the repo root).
func (im Image) BuildContext() string {
	if strings.TrimSpace(im.Context) == "" {
		return "."
	}
	return ArtifactPath(im.Context)
}

// ImageStepName is the name the run's step that builds image name has: "image:<name>",
// which no step of the file can have (':' is not in a step's name).
func ImageStepName(name string) string { return "image:" + name }

// ValidImageName reports whether s may name an image: one OCI repository component.
func ValidImageName(s string) bool { return imageNameRe.MatchString(s) }

var (
	imageNameRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	argNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// stageRe is a Containerfile stage name.
	stageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// GateSteps returns the steps that verify a change at the issue gate (those without
// release = true), in run order.
func (p Pipeline) GateSteps() []Step {
	var out []Step
	for _, s := range p.Steps {
		if !s.Release {
			out = append(out, s)
		}
	}
	return out
}

// Requires is what a machine must have to run the whole pipeline: the union of its
// steps' requires. A pipeline run at a commit runs every step on one machine, so os,
// arch and machine are the one value the steps that name them agree on (Parse refuses
// steps that disagree), gpu is needed when any step needs it, min_ram_gb is the largest
// and tools are every tool any step names, in first-seen order. A pipeline that builds
// images needs a container runtime.
func (p Pipeline) Requires() fleet.Requires {
	u := fleet.Requires{Container: len(p.Images) > 0}
	for _, s := range p.Steps {
		r := s.Requires
		u.OS = cmp.Or(u.OS, strings.TrimSpace(r.OS))
		u.Arch = cmp.Or(u.Arch, strings.TrimSpace(r.Arch))
		u.Machine = cmp.Or(u.Machine, strings.TrimSpace(r.Machine))
		u.GPU = u.GPU || r.GPU
		u.MinRAMGB = max(u.MinRAMGB, r.MinRAMGB)
		for _, t := range r.Tools {
			if t = strings.TrimSpace(t); t != "" && !slices.Contains(u.Tools, t) {
				u.Tools = append(u.Tools, t)
			}
		}
	}
	return u
}

// Step returns the step called name.
func (p Pipeline) Step(name string) (Step, bool) {
	for _, s := range p.Steps {
		if s.Name == name {
			return s, true
		}
	}
	return Step{}, false
}

type file struct {
	Steps  []fileStep `toml:"step"`
	Images []Image    `toml:"image"`
}

// fileStep is a step as written: requires may name an agent, model or effort (the issue
// hints vocabulary), which build refuses with a message saying so.
type fileStep struct {
	Name      string       `toml:"name"`
	Run       string       `toml:"run"`
	Needs     []string     `toml:"needs"`
	Release   bool         `toml:"release"`
	Requires  fileRequires `toml:"requires"`
	Artifacts []string     `toml:"artifacts"`
}

type fileRequires struct {
	Machine  string   `toml:"machine"`
	OS       string   `toml:"os"`
	Arch     string   `toml:"arch"`
	GPU      bool     `toml:"gpu"`
	MinRAMGB int      `toml:"min_ram_gb"`
	Tools    []string `toml:"tools"`
	Agent    string   `toml:"agent"`
	Model    string   `toml:"model"`
	Effort   string   `toml:"effort"`
}

func (s fileStep) step() Step {
	r := s.Requires
	return Step{Name: s.Name, Run: s.Run, Needs: s.Needs, Release: s.Release, Artifacts: s.Artifacts,
		Requires: fleet.Requires{Machine: r.Machine, OS: r.OS, Arch: r.Arch, GPU: r.GPU, MinRAMGB: r.MinRAMGB, Tools: r.Tools}}
}

// Parse decodes and validates a pipeline. Unknown keys are refused, so a misspelt key
// cannot silently drop a check. The error lists every problem found.
func Parse(data []byte) (Pipeline, error) {
	if len(data) > MaxSize {
		return Pipeline{}, fmt.Errorf("the pipeline is %d bytes; at most %d", len(data), MaxSize)
	}
	var f file
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Pipeline{}, decodeError(err)
	}
	return build(f)
}

func decodeError(err error) error {
	var strict *toml.StrictMissingError
	if errors.As(err, &strict) {
		var errs []error
		for _, e := range strict.Errors {
			row, _ := e.Position()
			errs = append(errs, fmt.Errorf("line %d: unknown key %s", row, strings.Join(e.Key(), ".")))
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

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const nameRule = "letters, digits, '.', '_' and '-', starting with a letter or digit, at most 64 characters"

func build(f file) (Pipeline, error) {
	c := &pipelineCheck{f: &f}
	if len(f.Steps) == 0 && len(f.Images) == 0 {
		c.bad("the pipeline has no [[step]]")
	}
	c.steps()
	c.needs()
	c.oneMachine()
	c.images()
	if len(c.errs) > 0 {
		return Pipeline{}, errors.Join(c.errs...)
	}
	parsed := make([]Step, len(f.Steps))
	for i, s := range f.Steps {
		parsed[i] = s.step()
	}
	steps, err := order(parsed)
	if err != nil {
		return Pipeline{}, err
	}
	return Pipeline{Steps: steps, Images: f.Images}, nil
}

// pipelineCheck is build's validation of a decoded pipeline: each phase trims
// the fields it checks in place and adds every problem it finds to errs.
type pipelineCheck struct {
	f     *file
	errs  []error
	index map[string]int // step name -> its index in f.Steps
}

// bad records one problem.
func (c *pipelineCheck) bad(format string, args ...any) {
	c.errs = append(c.errs, fmt.Errorf(format, args...))
}

// steps checks each step's name, run, requires and artifacts, and indexes the
// steps by name.
func (c *pipelineCheck) steps() {
	c.index = make(map[string]int, len(c.f.Steps))
	artifactNames := map[string]string{} // name -> the path that names it
	for i := range c.f.Steps {
		s := &c.f.Steps[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Run = strings.TrimSpace(s.Run)
		label := fmt.Sprintf("step %d", i+1)
		if s.Name != "" {
			label = fmt.Sprintf("step %q", s.Name)
		}
		switch {
		case s.Name == "":
			c.bad("%s has no name", label)
		case !nameRe.MatchString(s.Name):
			c.bad("%s: a name uses %s", label, nameRule)
		default:
			if _, dup := c.index[s.Name]; dup {
				c.bad("two steps are named %q", s.Name)
			} else {
				c.index[s.Name] = i
			}
		}
		if s.Run == "" {
			c.bad("%s has an empty run", label)
		}
		r := s.Requires
		if r.Agent != "" || r.Model != "" || r.Effort != "" {
			c.bad("%s: requires names a machine (os, arch, gpu, min_ram_gb, tools, machine), not an agent, model or effort", label)
		}
		if r.MinRAMGB < 0 {
			c.bad("%s: requires.min_ram_gb is negative", label)
		}
		c.artifacts(label, s.Artifacts, artifactNames)
	}
}

// artifacts checks one step's artifact paths; a non-glob artifact's name must
// be unique across the pipeline (artifactNames maps each name taken so far to
// its path).
func (c *pipelineCheck) artifacts(label string, artifacts []string, artifactNames map[string]string) {
	for _, a := range artifacts {
		if msg := repoPathProblem(a); msg != "" {
			c.bad("%s: artifact %q %s", label, a, msg)
			continue
		}
		if _, err := path.Match(slashPath(a), ""); err != nil {
			c.bad("%s: artifact %q is not a valid glob pattern", label, a)
			continue
		}
		if IsArtifactGlob(a) {
			continue
		}
		name := ArtifactName(a)
		if prev, dup := artifactNames[name]; dup {
			c.bad("%s: artifacts %q and %q are both named %q; an artifact is named by its file name, which is unique in a pipeline", label, prev, a, name)
			continue
		}
		artifactNames[name] = a
	}
}

// needs checks each step's needs: no self, duplicate or unknown step, and a
// gate step needs only gate steps.
func (c *pipelineCheck) needs() {
	for i := range c.f.Steps {
		s := c.f.Steps[i]
		seen := map[string]bool{}
		for _, n := range s.Needs {
			j, ok := c.index[n]
			switch {
			case n == s.Name:
				c.bad("step %q needs itself", s.Name)
			case seen[n]:
				c.bad("step %q needs %q twice", s.Name, n)
			case !ok:
				c.bad("step %q needs unknown step %q", s.Name, n)
			case !s.Release && c.f.Steps[j].Release:
				c.bad("step %q is a gate step but needs release step %q; a gate step can only need gate steps", s.Name, n)
			}
			seen[n] = true
		}
	}
}

// oneMachine checks that steps naming an os, arch or machine name the same
// one: one machine runs a whole pipeline run.
func (c *pipelineCheck) oneMachine() {
	for _, key := range []struct {
		name string
		get  func(fileRequires) string
	}{
		{"os", func(h fileRequires) string { return h.OS }},
		{"arch", func(h fileRequires) string { return h.Arch }},
		{"machine", func(h fileRequires) string { return h.Machine }},
	} {
		first, firstStep := "", ""
		for _, s := range c.f.Steps {
			v := strings.TrimSpace(key.get(s.Requires))
			switch {
			case v == "":
			case first == "":
				first, firstStep = v, s.Name
			case !strings.EqualFold(v, first):
				c.bad("steps %q and %q require different %s (%s, %s); one machine runs a whole pipeline run", firstStep, s.Name, key.name, first, v)
			}
		}
	}
}

// images checks each image's name, containerfile, context, target and build
// arguments.
func (c *pipelineCheck) images() {
	imgSeen := map[string]bool{}
	for i := range c.f.Images {
		im := &c.f.Images[i]
		im.Name = strings.TrimSpace(im.Name)
		im.Containerfile = strings.TrimSpace(im.Containerfile)
		label := fmt.Sprintf("image %d", i+1)
		if im.Name != "" {
			label = fmt.Sprintf("image %q", im.Name)
		}
		switch {
		case im.Name == "":
			c.bad("%s has no name", label)
		case !ValidImageName(im.Name) || len(im.Name) > 64:
			c.bad("%s: an image name is lower-case letters and digits, with '.', '_' or '-' between them, at most 64 characters (an OCI repository name)", label)
		case imgSeen[im.Name]:
			c.bad("two images are named %q", im.Name)
		}
		imgSeen[im.Name] = true
		if im.Containerfile == "" {
			c.bad("%s has no containerfile", label)
		} else if msg := repoPathProblem(im.Containerfile); msg != "" {
			c.bad("%s: containerfile %q %s", label, im.Containerfile, msg)
		}
		if im.Context = strings.TrimSpace(im.Context); im.Context != "" && im.Context != "." {
			if msg := repoPathProblem(im.Context); msg != "" {
				c.bad("%s: context %q %s", label, im.Context, msg)
			}
		}
		if im.Target = strings.TrimSpace(im.Target); im.Target != "" && !stageRe.MatchString(im.Target) {
			c.bad("%s: target %q is not a stage name", label, im.Target)
		}
		for k := range im.Args {
			if !argNameRe.MatchString(k) {
				c.bad("%s: build argument %q is not a variable name", label, k)
			}
		}
	}
}

// IsArtifactGlob reports whether an artifact path is a glob pattern.
func IsArtifactGlob(p string) bool { return strings.ContainsAny(p, "*?[") }

// ArtifactName is the name of the artifact at repo path p: its file name. A deploy file
// refers to an artifact by it (artifact = "api-linux-amd64" for dist/api-linux-amd64).
func ArtifactName(p string) string { return path.Base(path.Clean(slashPath(p))) }

// ArtifactPath is p as a clean, slash-separated repo path.
func ArtifactPath(p string) string { return path.Clean(slashPath(p)) }

func slashPath(p string) string { return strings.ReplaceAll(strings.TrimSpace(p), `\`, "/") }

// repoPathProblem says why p is not a path inside the repo ("" when it is).
func repoPathProblem(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "is empty"
	}
	s := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && s[1] == ':') {
		return "is absolute; use a path relative to the repo root"
	}
	c := path.Clean(s)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "leaves the repo"
	}
	if c == "." {
		return "names the repo root, not a file in it"
	}
	return ""
}

// order sorts steps so each comes after the steps it needs, keeping file order among
// steps that are free to run (Kahn's algorithm, always taking the earliest ready step).
func order(steps []Step) ([]Step, error) {
	placed := make(map[string]bool, len(steps))
	out := make([]Step, 0, len(steps))
	for len(out) < len(steps) {
		progressed := false
		for _, s := range steps {
			if placed[s.Name] {
				continue
			}
			ready := true
			for _, n := range s.Needs {
				if !placed[n] {
					ready = false
					break
				}
			}
			if ready {
				placed[s.Name] = true
				out = append(out, s)
				progressed = true
				break
			}
		}
		if !progressed {
			return nil, fmt.Errorf("steps %s need each other in a cycle", cycle(steps, placed))
		}
	}
	return out, nil
}

// cycle names one cycle among the steps not yet placed, as "a -> b -> a".
func cycle(steps []Step, placed map[string]bool) string {
	needs := make(map[string][]string, len(steps))
	var start string
	for _, s := range steps {
		if placed[s.Name] {
			continue
		}
		if start == "" {
			start = s.Name
		}
		needs[s.Name] = s.Needs
	}
	// Every unplaced step needs at least one unplaced step, so walking unplaced needs
	// from any of them must revisit a step.
	var walk []string
	at := map[string]int{}
	cur := start
	for {
		if i, ok := at[cur]; ok {
			loop := append(slices.Clone(walk[i:]), cur)
			return strings.Join(loop, " -> ")
		}
		at[cur] = len(walk)
		walk = append(walk, cur)
		next := ""
		for _, n := range needs[cur] {
			if !placed[n] {
				next = n
				break
			}
		}
		cur = next
	}
}
