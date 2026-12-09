package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// providerDiscoverySpec defines how Discover locates extra sibling config directories
// (such as ~/.claude2 or ~/.claude-work) and environment-variable credentials for a
// provider on a host machine.
type providerDiscoverySpec struct {
	// homeDotPrefix is the dot-directory prefix directly under userHome (e.g. ".claude").
	homeDotPrefix string
	// configSubPrefix is the directory prefix under userHome/.config (e.g. "agy").
	configSubPrefix string
	// envVars are the host environment variables that hold an API key or token for this
	// provider, checked in order.
	envVars []envCredSpec
}

type envCredSpec struct {
	name     string
	authType protocol.SubscriptionAuthType
}

var discoverySpecs = map[string]providerDiscoverySpec{
	"claude": {
		homeDotPrefix: ".claude",
		envVars: []envCredSpec{
			{name: "ANTHROPIC_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
			{name: "CLAUDE_CODE_OAUTH_TOKEN", authType: protocol.SubscriptionAuthOAuthBundle},
		},
	},
	"codex": {
		homeDotPrefix: ".codex",
		envVars: []envCredSpec{
			{name: "OPENAI_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"copilot": {
		homeDotPrefix: ".copilot",
		envVars: []envCredSpec{
			{name: "COPILOT_GITHUB_TOKEN", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"grok": {
		homeDotPrefix: ".grok",
		envVars: []envCredSpec{
			{name: "XAI_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"agy": {
		configSubPrefix: "agy",
		envVars: []envCredSpec{
			{name: "GEMINI_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"muse": {
		configSubPrefix: "muse",
		envVars: []envCredSpec{
			{name: "META_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"opencode": {
		configSubPrefix: "opencode",
		envVars: []envCredSpec{
			{name: "OPENROUTER_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"kiro": {
		envVars: []envCredSpec{
			{name: "KIRO_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
	"pi": {
		homeDotPrefix: ".pi",
		envVars: []envCredSpec{
			{name: "OPENAI_API_KEY", authType: protocol.SubscriptionAuthAPIKey},
		},
	},
}

// Discover finds every distinct signed-in subscription or API key for prov on a host:
//
//  1. The provider's standard host location (including OS keychain where supported).
//  2. Sibling config directories under userHome (e.g. ~/.claude2, ~/.claude-work) or
//     userHome/.config (e.g. ~/.config/agy-work) that contain a valid signed-in bundle.
//  3. Environment-variable API keys / tokens from env (typically the login shell's env).
//
// Results are deduplicated by (authType, account) so the same account found twice on one
// host is returned once.
func Discover(prov CredentialProvider, userHome string, env []string) []protocol.HarvestedCredential {
	if prov == nil {
		return nil
	}
	id := prov.ProviderID()
	spec := discoverySpecs[id]

	var out []protocol.HarvestedCredential
	seen := map[string]bool{}
	add := func(authType protocol.SubscriptionAuthType, bundle *protocol.CredentialBundle, exp *time.Time, refresh bool, source string) {
		if !BundleSignedIn(id, bundle) {
			return
		}
		acct := BundleAccount(id, bundle)
		if acct != "" {
			key := string(authType) + "\x00" + strings.ToLower(acct)
			if seen[key] {
				return
			}
			seen[key] = true
		}
		out = append(out, protocol.HarvestedCredential{
			AuthType:         authType,
			Bundle:           bundle,
			ExpiresAt:        exp,
			RefreshSupported: refresh,
			Source:           source,
		})
	}

	// 1. Default host location.
	if userHome != "" {
		if bundle, exp, err := prov.Harvest(userHome); err == nil && bundle != nil {
			add(protocol.SubscriptionAuthOAuthBundle, bundle, exp, CentralRefresh(id), "")
		}
	}

	// 2. Sibling dot-directories directly under userHome (e.g. ~/.claude2, ~/.claude-work).
	if userHome != "" && spec.homeDotPrefix != "" {
		for _, name := range siblingDirs(userHome, spec.homeDotPrefix) {
			dir := filepath.Join(userHome, name)
			bundle, exp := harvestSiblingDir(prov, dir)
			if bundle != nil {
				add(protocol.SubscriptionAuthOAuthBundle, bundle, exp, CentralRefresh(id), name)
			}
		}
	}

	// 3. Sibling directories under userHome/.config (e.g. ~/.config/agy-work).
	if userHome != "" && spec.configSubPrefix != "" {
		cfgRoot := filepath.Join(userHome, ".config")
		for _, name := range siblingDirs(cfgRoot, spec.configSubPrefix) {
			dir := filepath.Join(cfgRoot, name)
			bundle, exp := harvestSiblingDir(prov, dir)
			if bundle != nil {
				add(protocol.SubscriptionAuthOAuthBundle, bundle, exp, CentralRefresh(id), name)
			}
		}
	}

	// 4. Environment-variable API keys / tokens.
	if len(spec.envVars) > 0 && len(env) > 0 {
		envMap := parseEnvMap(env)
		for _, ev := range spec.envVars {
			val := strings.TrimSpace(envMap[ev.name])
			if len(val) < minKeyLen {
				continue
			}
			bundle := &protocol.CredentialBundle{
				EnvVars: map[string]string{ev.name: val},
			}
			add(ev.authType, bundle, nil, false, "env:"+ev.name)
		}
	}

	return out
}

// siblingDirs returns sorted directory names directly inside root whose name starts with
// prefix followed by a digit, '-' or '_' (e.g. ".claude2", ".claude-work", ".claude_2").
// It never returns prefix itself.
func siblingDirs(root, prefix string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) <= len(prefix) || !strings.HasPrefix(name, prefix) {
			continue
		}
		next := name[len(prefix)]
		if (next >= '0' && next <= '9') || next == '-' || next == '_' {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// harvestSiblingDir reads credentials directly from a sibling config directory without
// falling back to global OS stores (like macOS Keychain for the default Claude account).
func harvestSiblingDir(prov CredentialProvider, dir string) (*protocol.CredentialBundle, *time.Time) {
	switch prov.ProviderID() {
	case "claude":
		return harvestClaudeDirOnly(dir)
	case "copilot":
		if data, ok, err := readFileIfExists(filepath.Join(dir, "config.json")); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			return &protocol.CredentialBundle{Files: map[string][]byte{"copilot/config.json": data}}, nil
		}
		return nil, nil
	case "pi":
		// Pi sibling dirs may store auth.json directly or under agent/auth.json.
		if b, exp, err := prov.Harvest(filepath.Join(dir, "agent")); err == nil && b != nil {
			return b, exp
		}
		if b, exp, err := prov.Harvest(dir); err == nil && b != nil {
			return b, exp
		}
		return nil, nil
	default:
		b, exp, err := prov.Harvest(dir)
		if err != nil {
			return nil, nil
		}
		return b, exp
	}
}

// harvestClaudeDirOnly reads .credentials.json and .claude.json directly from dir without
// consulting the global macOS Keychain (which belongs to the default ~/.claude account).
func harvestClaudeDirOnly(dir string) (*protocol.CredentialBundle, *time.Time) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	if data, ok, err := readFileIfExists(filepath.Join(dir, ".credentials.json")); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
		bundle.Files[".credentials.json"] = data
	}
	if data, ok, err := readFileIfExists(filepath.Join(dir, ".claude.json")); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
		bundle.Files[".claude.json"] = data
	}
	if len(bundle.Files) == 0 {
		return nil, nil
	}
	return bundle, parseClaudeExpiresAt(bundle.Files[".credentials.json"])
}

func parseEnvMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		m[strings.ToUpper(k)] = v
	}
	return m
}
