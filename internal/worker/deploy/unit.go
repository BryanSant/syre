package deploy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/deploy/spec"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// A deployed service runs as a systemd user unit (docs/design/factory.md, "The
// applier"): syre-deploy-<project>.<environment>.<service>.service in
// syre-deploys.slice, outside the worker slice where agent sessions run, so the
// guardrails never shed it and admission counts it as other load
// (docs/design/guardrails.md, "Deployed services"). '.' separates the parts: none of
// them may contain one.

// UnitName is the unit of a project's environment's service.
func UnitName(projectKey, environment, service string) string {
	return guard.DeployUnitPrefix + projectKey + "." + environment + "." + service + ".service"
}

// binPath is where a service's artifact runs from: through the current link, so a unit
// starts whatever release the link names.
func binPath(e envDir, sv protocol.DeployService) string {
	return filepath.Join(e.serviceDir(sv.Name), sv.Artifact.Name)
}

// DeployedOOMAdj is the oom_score_adj a deployed service asks for: when memory runs
// out, the kernel kills agent sessions (+300, guard's worker setting) long before a
// deployed service. A user manager cannot give a unit less than its own score (an
// unprivileged process may not lower it; systemd ignores the refusal and the unit runs
// at the manager's score: 0, or 100 on systemd 250 and later), so the applier writes the
// lowest the manager can grant: its own score, at least DeployedOOMAdj.
const DeployedOOMAdj = -100

// unitFile is the text of a service's unit. ExecStart runs `run` through /bin/sh with
// {bin} replaced by the artifact's path (shell-quoted), exec'd so the service is the
// unit's main process; its secret set's values come from an EnvironmentFile only it
// can read. Restart=on-failure brings a crashed service back; the health gate fails a
// release whose service does not stay up. OOMScoreAdjust is oomAdj (oomScoreAdj).
func unitFile(e envDir, sv protocol.DeployService, releaseSID string, oomAdj int) string {
	cmd := "exec " + strings.ReplaceAll(sv.Run, spec.BinToken, shellQuote(binPath(e, sv)))
	var b strings.Builder
	b.WriteString("# Written by syred for a deploy (docs/design/factory.md, \"The applier\").\n")
	b.WriteString("# The next deploy of this environment rewrites it: do not edit.\n")
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=%s\n", specifierEscape(fmt.Sprintf("Syre deploy %s/%s: %s", e.project, e.environment, sv.Name)))
	b.WriteString("\n[Service]\nType=simple\n")
	fmt.Fprintf(&b, "Slice=%s\n", guard.DeploySlice)
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", specifierEscape(e.serviceDir(sv.Name)))
	fmt.Fprintf(&b, "Environment=SYRE_RELEASE=%s SYRE_SERVICE=%s\n", releaseSID, sv.Name)
	if len(sv.Secrets) > 0 || sv.SecretSet != "" {
		fmt.Fprintf(&b, "EnvironmentFile=%s\n", specifierEscape(filepath.Join(e.serviceDir(sv.Name), secretsFile)))
	}
	fmt.Fprintf(&b, "ExecStart=/bin/sh -c %s\n", execQuote(cmd))
	b.WriteString("Restart=on-failure\nRestartSec=2\n")
	fmt.Fprintf(&b, "OOMScoreAdjust=%d\n", oomAdj)
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// shellQuote quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// specifierEscape escapes systemd's % specifiers in a unit file value.
func specifierEscape(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// execQuote makes s one double-quoted ExecStart word: backslashes, quotes and newlines
// escaped, % specifiers and $ variable references doubled so the shell, not systemd,
// sees them (a run's $VAR comes from the unit's environment, the secrets included).
func execQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '%':
			b.WriteString("%%")
		case '$':
			b.WriteString("$$")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// envKey is an environment variable's name.
var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envFile is a secret set as a systemd EnvironmentFile: KEY='value' (or a double-quoted
// value with escapes when it holds a quote or a newline), keys sorted.
func envFile(secrets protocol.SecretValues) (string, error) {
	var b strings.Builder
	for _, k := range secrets.Keys() {
		if !envKey.MatchString(k) {
			return "", fmt.Errorf("secret key %q is not an environment variable name", k)
		}
		v := secrets[k]
		if !strings.ContainsAny(v, "'\n\\") {
			fmt.Fprintf(&b, "%s='%s'\n", k, v)
			continue
		}
		r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, r.Replace(v))
	}
	return b.String(), nil
}

// writeSecrets writes a service's secret values to its release directory, 0600 from the
// first byte (the file is created with that mode, never chmod'ed down).
func writeSecrets(dir string, secrets protocol.SecretValues) error {
	text, err := envFile(secrets)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, secretsFile)
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp) // the half-written file must not stay
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp) // as above
		return err
	}
	return os.Rename(tmp, path)
}

// unitNames lists the units of m's services in e.
func unitNames(e envDir, m Manifest) []string {
	out := make([]string, 0, len(m.Services))
	for _, sv := range m.Services {
		out = append(out, UnitName(e.project, e.environment, sv.Name))
	}
	slices.Sort(out)
	return out
}
