//go:build windows

package shellenv

import (
	"context"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

type regEnvVal struct {
	name   string
	value  string
	expand bool
}

func defaultProbe(_ context.Context) (map[string]string, string, error) {
	machine, mErr := readRegistryEnvKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`)
	user, uErr := readRegistryEnvKey(registry.CURRENT_USER, `Environment`)
	if mErr != nil && uErr != nil {
		return nil, "fallback", errors.Join(mErr, uErr)
	}
	merged := mergeWindowsRegistryEnv(machine, user, os.Environ())
	return merged, "registry", nil
}

func defaultRCStamp() string { return "" }

func readRegistryEnvKey(root registry.Key, path string) ([]regEnvVal, error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return nil, err
	}
	defer k.Close()

	names, err := k.ReadValueNames(0)
	if err != nil {
		return nil, err
	}
	out := make([]regEnvVal, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		val, valType, err := k.GetStringValue(name)
		if err != nil {
			continue
		}
		if valType != registry.SZ && valType != registry.EXPAND_SZ {
			continue
		}
		out = append(out, regEnvVal{
			name:   name,
			value:  val,
			expand: valType == registry.EXPAND_SZ,
		})
	}
	return out, nil
}

// sessionKeys are the variables Windows sets from the logon session, after the
// machine key and before the user key (CreateEnvironmentBlock). The machine key
// holds SYSTEM's own values for some of them (USERNAME=SYSTEM), so a machine
// value never overrides one.
var sessionKeys = map[string]bool{
	"USERNAME":                  true,
	"USERDOMAIN":                true,
	"USERDOMAIN_ROAMINGPROFILE": true,
	"USERPROFILE":               true,
	"HOMEDRIVE":                 true,
	"HOMEPATH":                  true,
	"HOMESHARE":                 true,
	"LOGONSERVER":               true,
	"APPDATA":                   true,
	"LOCALAPPDATA":              true,
}

// mergeWindowsRegistryEnv combines HKLM and HKCU registry environment values
// the same way Windows Explorer does: user variables override machine
// variables, except PATH which is concatenated as Machine PATH + ";" + User
// PATH; the machine key does not set the logon session's variables
// (sessionKeys). REG_EXPAND_SZ values are expanded against the merged
// environment.
func mergeWindowsRegistryEnv(machine, user []regEnvVal, base []string) map[string]string {
	// Lookup table for %VAR% expansion, seeded with base env (SystemRoot,
	// USERPROFILE, etc.) and updated with non-expand values first.
	lookup := make(map[string]string, len(base)+len(machine)+len(user))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			lookup[strings.ToUpper(k)] = v
		}
	}

	raw := make(map[string]regEnvVal, len(machine)+len(user))
	var machinePath, userPath regEnvVal
	var hasMachinePath, hasUserPath bool

	for _, rv := range machine {
		uk := strings.ToUpper(rv.name)
		if uk == "PATH" {
			machinePath, hasMachinePath = rv, true
			continue
		}
		if sessionKeys[uk] {
			continue
		}
		raw[uk] = rv
		if !rv.expand {
			lookup[uk] = rv.value
		}
	}
	for _, rv := range user {
		uk := strings.ToUpper(rv.name)
		if uk == "PATH" {
			userPath, hasUserPath = rv, true
			continue
		}
		raw[uk] = rv
		if !rv.expand {
			lookup[uk] = rv.value
		}
	}

	// First pass: expand non-PATH values so PATH can reference variables
	// defined in HKLM/HKCU (e.g. %GOPATH%\bin).
	out := make(map[string]string, len(raw)+1)
	for uk, rv := range raw {
		v := rv.value
		if rv.expand {
			v = expandWindowsVars(v, lookup)
		}
		lookup[uk] = v
		if !isEphemeral(rv.name) {
			out[rv.name] = v
		}
	}

	// Second pass: expand any REG_EXPAND_SZ values that referenced another
	// REG_EXPAND_SZ variable.
	for uk, rv := range raw {
		if !rv.expand {
			continue
		}
		v := expandWindowsVars(rv.value, lookup)
		lookup[uk] = v
		if !isEphemeral(rv.name) {
			out[rv.name] = v
		}
	}

	if hasMachinePath || hasUserPath {
		var parts []string
		if hasMachinePath {
			p := machinePath.value
			if machinePath.expand {
				p = expandWindowsVars(p, lookup)
			}
			if p = strings.Trim(p, ";"); p != "" {
				parts = append(parts, p)
			}
		}
		if hasUserPath {
			p := userPath.value
			if userPath.expand {
				p = expandWindowsVars(p, lookup)
			}
			if p = strings.Trim(p, ";"); p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			out["PATH"] = strings.Join(parts, ";")
		}
	}

	return out
}

// expandWindowsVars expands %VAR% references using lookup (case-insensitive),
// leaving unknown references intact just like Windows ExpandEnvironmentStrings.
func expandWindowsVars(s string, lookup map[string]string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '%' {
			b.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '%')
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		name := s[i+1 : i+1+end]
		if name == "" {
			b.WriteString("%%")
			i += 2
			continue
		}
		if val, ok := lookup[strings.ToUpper(name)]; ok {
			b.WriteString(val)
		} else {
			b.WriteString(s[i : i+2+end])
		}
		i += 2 + end
	}
	return b.String()
}
