package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/protocol"
)

// Where a deploy lives on its target (docs/design/factory.md, "The applier"):
//
//	<root>/<project>/<environment>/
//	    state.json                     what runs, the operation in progress, recent deploys
//	    current -> releases/<release>   the release the units run (switched atomically)
//	    releases/<release>/
//	        release.json               the release's services as deploy.apply sent them, no secrets
//	        <service>/<artifact>       the service's binary (0755), fetched by digest
//	        <service>/secrets.env      its secret set's values (0600), when it reads one
//
// <root> is <syred state dir>/deploys. The state file is the applier's record: it is
// written atomically before and after every step that changes what runs, so a syred that
// stops mid-apply finds what it was doing and puts the previous release back.

const (
	stateFile    = "state.json"
	manifestFile = "release.json"
	currentLink  = "current"
	releasesDir  = "releases"
	secretsFile  = "secrets.env"
	// keepReleases is how many release directories an environment keeps: the current,
	// the previous and the newest others, so a rollback always finds its release.
	keepReleases = 3
	// keepRecords is how many deploys an environment remembers (deploy.rollback finds
	// the release a deploy replaced by them).
	keepRecords = 20
)

// OpKind is what an operation in progress does.
type OpKind string

const (
	// OpApply applies a release (deploy.apply).
	OpApply OpKind = "apply"
	// OpRollback returns to the release a deploy replaced (deploy.rollback).
	OpRollback OpKind = "rollback"
)

// Phase is how far an operation got; it says what a restarted syred must repair.
type Phase string

const (
	// PhaseFetching: artifacts and secrets are being laid out; nothing that runs changed.
	PhaseFetching Phase = "fetching"
	// PhaseSwitching: the units, the current link or the services are being changed.
	PhaseSwitching Phase = "switching"
	// PhaseGating: the release runs and its health gate is being checked.
	PhaseGating Phase = "gating"
	// PhaseDone: the outcome is decided (Op.Result) and being reported.
	PhaseDone Phase = "done"
)

// State is one environment's record on this machine (state.json).
type State struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	// Current is the release directory the units run ("" none); Previous the one that ran
	// before it ("" none).
	Current  string `json:"current,omitempty"`
	Previous string `json:"previous,omitempty"`
	// Units are the systemd user units installed for Current, one per service.
	Units []string `json:"units,omitempty"`
	// Since is when Current was switched to here (its services' journal starts there).
	Since time.Time `json:"since,omitzero"`
	// Health is Current's health gate verdict and Services its services' outcomes, from
	// the apply that started it (a re-apply of a running release answers with them).
	Health   protocol.HealthVerdict         `json:"health,omitempty"`
	Services []protocol.DeployServiceResult `json:"services,omitempty"`
	// Op is the operation in progress (nil none).
	Op *Op `json:"op,omitempty"`
	// Deploys are the recent deploys here, oldest first (at most keepRecords).
	Deploys []Record `json:"deploys,omitempty"`
}

// Op is an operation in progress.
type Op struct {
	Kind     OpKind `json:"kind"`
	DeployID string `json:"deploy_id"`
	// Release is the release being applied, or returned to by a rollback ("" none: the
	// services stop).
	Release string `json:"release"`
	// From and FromPrevious are State.Current and State.Previous when it began: what a
	// failed apply puts back.
	From         string    `json:"from,omitempty"`
	FromPrevious string    `json:"from_previous,omitempty"`
	Phase        Phase     `json:"phase"`
	StartedAt    time.Time `json:"started_at"`
	// Result is the outcome to report once Phase is PhaseDone.
	Result *protocol.DeployResult `json:"result,omitempty"`
}

// Record is a deploy this machine applied: the release, and the release that ran before
// it (what deploy.rollback returns to).
type Record struct {
	DeployID string               `json:"deploy_id"`
	Release  string               `json:"release"`
	Before   string               `json:"before,omitempty"`
	State    protocol.DeployState `json:"state"`
	At       time.Time            `json:"at"`
}

// record remembers a deploy's outcome (replacing an earlier record of it).
func (s *State) record(r Record) {
	s.Deploys = slices.DeleteFunc(s.Deploys, func(x Record) bool { return x.DeployID == r.DeployID })
	s.Deploys = append(s.Deploys, r)
	if n := len(s.Deploys) - keepRecords; n > 0 {
		s.Deploys = slices.Delete(s.Deploys, 0, n)
	}
}

// find returns the record of deployID.
func (s *State) find(deployID string) (Record, bool) {
	i := slices.IndexFunc(s.Deploys, func(r Record) bool { return r.DeployID == deployID })
	if i < 0 {
		return Record{}, false
	}
	return s.Deploys[i], true
}

// Manifest is a release as laid out on this machine (release.json): its services as
// deploy.apply sent them, without their secret values.
type Manifest struct {
	ReleaseID   string                   `json:"release_id"`
	ReleaseSID  string                   `json:"release_sid"`
	Project     string                   `json:"project"`
	Environment string                   `json:"environment"`
	Services    []protocol.DeployService `json:"services"`
}

// envDir is one environment's directory and the names derived from it.
type envDir struct {
	dir         string
	project     string // the project's key (a path segment and a unit-name part)
	environment string
}

func (e envDir) state() string             { return filepath.Join(e.dir, stateFile) }
func (e envDir) current() string           { return filepath.Join(e.dir, currentLink) }
func (e envDir) release(rel string) string { return filepath.Join(e.dir, releasesDir, rel) }

// serviceDir is where a service of the current release lives, through the current
// link: the path units name, so switching the link switches every service at once.
func (e envDir) serviceDir(service string) string { return filepath.Join(e.current(), service) }

// key is the environment's lock key.
func (e envDir) key() string { return e.dir }

// projectKey turns a project's name into a path segment and unit-name part: the name
// when it is a valid service-style name, else a cleaned form with a short hash of the
// name (so two names that clean alike stay apart).
func projectKey(name string) string {
	if spec.ValidName(name) {
		return name
	}
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-_")
	if len(clean) > 40 {
		clean = strings.TrimRight(clean[:40], "-_")
	}
	sum := sha256.Sum256([]byte(name))
	h := hex.EncodeToString(sum[:4])
	if clean == "" {
		return "p" + h
	}
	return clean + "-" + h
}

// environmentDir is where project's environment lives under root.
func environmentDir(root, project, environment string) (envDir, error) {
	if !spec.ValidName(environment) {
		return envDir{}, fmt.Errorf("environment name %q cannot name a directory or unit", environment)
	}
	p := projectKey(project)
	return envDir{dir: filepath.Join(root, p, environment), project: p, environment: environment}, nil
}

// validSegment reports whether s may name one directory (a release's directory, an
// artifact's file).
func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\:`) && filepath.Base(s) == s &&
		!strings.HasPrefix(s, ".") && len(s) <= 128
}

// loadState reads an environment's state (an empty one when it has none yet).
func loadState(e envDir) (State, error) {
	raw, err := os.ReadFile(e.state())
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil {
		return State{}, fmt.Errorf("%s: %w", e.state(), err)
	}
	return s, nil
}

// saveState writes an environment's state atomically (0600: it names what runs and
// the deploys, never a secret value).
func saveState(e envDir, s State) error {
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s, json.Deterministic(true))
	if err != nil {
		return err
	}
	return atomicfile.Write(e.state(), raw, 0o600)
}

// readManifest reads a release's manifest.
func readManifest(e envDir, rel string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(e.release(rel), manifestFile))
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("release %s: %w", rel, err)
	}
	return m, nil
}

// writeManifest writes a release's manifest, last, once its files are in place: a
// release directory with a manifest is complete. Secret values are never in it.
func writeManifest(e envDir, rel string, m Manifest) error {
	m.Services = slices.Clone(m.Services)
	for i := range m.Services {
		m.Services[i].Secrets = nil
	}
	raw, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(e.release(rel), manifestFile), raw, 0o600)
}

// switchCurrent points the current link at rel ("" removes it) atomically: a new link
// beside it renamed over it, so a reader (systemd starting a unit) sees the old release
// or the new, never none.
func switchCurrent(e envDir, rel string) error {
	if rel == "" {
		if err := os.Remove(e.current()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	tmp := e.current() + ".next"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(filepath.Join(releasesDir, rel), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, e.current()); err != nil {
		// The leftover link is replaced by the next switch.
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// prune removes release directories beyond keepReleases, oldest first, never the
// current or the previous one, one an operation in progress uses, nor one a remembered
// deploy of the current release would roll back to. It returns the
// manifests of the releases it removed (with their directory names), so what they loaded
// elsewhere (a compose service's images) can go too.
func prune(e envDir, s State) ([]Manifest, []string, error) {
	entries, err := os.ReadDir(filepath.Join(e.dir, releasesDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	keep := map[string]bool{s.Current: true, s.Previous: true}
	if s.Op != nil {
		keep[s.Op.Release], keep[s.Op.From] = true, true
	}
	// deploy.rollback of a deploy that put the current release here returns to the
	// release that deploy replaced, which need not be the previous one (the current
	// release was deployed again since).
	for _, r := range s.Deploys {
		if r.Release == s.Current && r.Release != "" {
			keep[r.Before] = true
		}
	}
	delete(keep, "")
	type rel struct {
		name string
		at   time.Time
	}
	var others []rel
	for _, ent := range entries {
		if !ent.IsDir() || keep[ent.Name()] {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		others = append(others, rel{ent.Name(), info.ModTime()})
	}
	slices.SortFunc(others, func(a, b rel) int { return b.at.Compare(a.at) })
	room := keepReleases - len(keep)
	var (
		errs   []error
		pruned []Manifest
		rels   []string
	)
	for i, r := range others {
		if i < room {
			continue
		}
		m, merr := readManifest(e, r.name)
		// Its secrets file goes with it.
		if err := os.RemoveAll(e.release(r.name)); err != nil {
			errs = append(errs, err)
			continue
		}
		if merr == nil {
			pruned, rels = append(pruned, m), append(rels, r.name)
		}
	}
	return pruned, rels, errors.Join(errs...)
}

// environments lists every environment directory under root that has a state file.
func environments(root string) ([]envDir, error) {
	projects, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []envDir
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		envs, err := os.ReadDir(filepath.Join(root, p.Name()))
		if err != nil {
			continue
		}
		for _, en := range envs {
			e := envDir{dir: filepath.Join(root, p.Name(), en.Name()), project: p.Name(), environment: en.Name()}
			if _, err := os.Stat(e.state()); err == nil {
				out = append(out, e)
			}
		}
	}
	return out, nil
}
