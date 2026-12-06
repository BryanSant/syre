package deploy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// What runs here, for the checks (internal/worker/check): every environment's current
// release with its services, read from the state files and manifests the applier keeps.
// It is read-only: the files are written atomically, so a reader sees one version or the
// next, never half of one.

// Deployed is one environment's current release on this machine.
type Deployed struct {
	// Dir is the environment's directory (a stable key for it).
	Dir string
	// Project and Environment are the names deploy.apply gave.
	Project     string
	Environment string
	ReleaseID   string
	ReleaseSID  string
	// Since is when the release was switched to here.
	Since time.Time
	// Busy: an operation (an apply, a rollback) is in progress; what runs may change
	// any moment, and the health gate, not the checks, judges a release being applied.
	Busy     bool
	Services []DeployedService
}

// DeployedService is one service of a deployed release.
type DeployedService struct {
	// DeployService is the service as deploy.apply sent it, without its secret values.
	protocol.DeployService
	// Unit is its systemd user unit.
	Unit string
	// SecretValues are the values of its secret set, read from its secrets file: what a
	// log tail must never show.
	SecretValues []string
}

// Deployed lists what runs in every environment here (none for an environment whose
// current release is not laid out, or that runs nothing).
func (a *Applier) Deployed() ([]Deployed, error) {
	envs, err := environments(a.root)
	if err != nil {
		return nil, err
	}
	var out []Deployed
	for _, e := range envs {
		st, err := loadState(e)
		if err != nil {
			a.logger.Warn("deploy: reading an environment's state failed", "dir", e.dir, "err", err)
			continue
		}
		if st.Current == "" {
			continue
		}
		m, err := readManifest(e, st.Current)
		if err != nil {
			a.logger.Warn("deploy: reading the current release's manifest failed", "dir", e.dir, "release", st.Current, "err", err)
			continue
		}
		d := Deployed{Dir: e.dir, Project: m.Project, Environment: e.environment, ReleaseID: m.ReleaseID, ReleaseSID: m.ReleaseSID,
			Since: st.Since, Busy: st.Op != nil}
		for _, sv := range m.Services {
			ds := DeployedService{DeployService: sv, Unit: UnitName(e.project, e.environment, sv.Name)}
			if ds.SecretValues, err = readSecretValues(filepath.Join(e.release(st.Current), sv.Name, secretsFile)); err != nil {
				a.logger.Warn("deploy: reading a service's secrets failed", "dir", e.dir, "service", sv.Name, "err", err)
			}
			d.Services = append(d.Services, ds)
		}
		out = append(out, d)
	}
	return out, nil
}

// Deployed lists what runs in every environment here (Applier.Deployed).
func (m *Module) Deployed() ([]Deployed, error) { return m.ap.Deployed() }

// readSecretValues reads the values of a secrets file envFile wrote (none when there is
// no file).
func readSecretValues(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseSecretValues(string(raw)), nil
}

// parseSecretValues is the inverse of envFile: KEY='value', or KEY="value" with \\, \",
// \$ and \` escaped (a double-quoted value may hold a newline).
func parseSecretValues(text string) []string {
	var out []string
	for text != "" {
		eq := strings.IndexByte(text, '=')
		if eq < 0 {
			break
		}
		text = text[eq+1:]
		if text == "" {
			break
		}
		switch text[0] {
		case '\'':
			end := strings.IndexByte(text[1:], '\'')
			if end < 0 {
				return out
			}
			out = append(out, text[1:1+end])
			text = text[2+end:]
		case '"':
			var b strings.Builder
			i := 1
			for ; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' && i+1 < len(text) {
					i++
				}
				b.WriteByte(text[i])
			}
			out = append(out, b.String())
			text = text[min(i+1, len(text)):]
		}
		if nl := strings.IndexByte(text, '\n'); nl >= 0 {
			text = text[nl+1:]
		} else {
			text = ""
		}
	}
	return out
}
