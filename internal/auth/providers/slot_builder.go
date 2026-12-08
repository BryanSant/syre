package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/agentprofile"
	"github.com/BryanSant/syre/internal/protocol"
)

// SlotBuildRequest unifies Credential Vault lease injection with Canonical Agent Profile
// compilation across managed, layered, and host_specific modes (SYR-8WRQY).
type SlotBuildRequest struct {
	Provider      string
	SlotDir       string
	CheckoutPath  string
	HostHome      string
	PersistentDir bool
	SetupMode     protocol.AgentSetupMode
	Bundle        *protocol.CredentialBundle
	Profile       *protocol.AgentProfile
	ContentHash   string
	IssueTags     []string
	MCPSecrets    map[string]string
	ProfileCache  *agentprofile.Cache
}

// ConfigDir returns the directory inside slotDir where provider's config files live (the
// agent's config folder of a chat's slot: its conversations are kept there too).
func ConfigDir(provider, slotDir string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		return filepath.Join(slotDir, "claude")
	case "codex":
		return filepath.Join(slotDir, "codex")
	case "copilot":
		return filepath.Join(slotDir, "copilot")
	case "grok":
		return filepath.Join(slotDir, "grok")
	case "agy":
		return filepath.Join(slotDir, "xdg", "agy")
	case "muse":
		return filepath.Join(slotDir, "muse")
	case "opencode":
		return filepath.Join(slotDir, "config", "opencode")
	case "kiro":
		return filepath.Join(slotDir, "kiro")
	case "pi":
		return filepath.Join(slotDir, "pi")
	case "mock":
		return filepath.Join(slotDir, "mock")
	default:
		return slotDir
	}
}

// BuildSlot materializes a complete slot environment (auth + compiled Agent Profile)
// honoring managed, layered, and host_specific modes.
func BuildSlot(req SlotBuildRequest) (envOverrides []string, cliExtraArgs []string, cleanup func(), err error) {
	provName := strings.ToLower(strings.TrimSpace(req.Provider))
	prov, ok := Get(provName)
	if !ok {
		return nil, nil, func() {}, fmt.Errorf("unsupported credential provider %q", req.Provider)
	}
	mode := req.SetupMode
	if mode == "" {
		mode = protocol.SetupManaged
	}

	// host_specific: never override CLAUDE_CONFIG_DIR / CODEX_HOME / XDG_CONFIG_HOME;
	// only pass explicit env-var overrides from the bundle if provided.
	if mode == protocol.SetupHostSpecific {
		if req.Bundle != nil && len(req.Bundle.EnvVars) > 0 {
			for k, v := range req.Bundle.EnvVars {
				if strings.TrimSpace(k) != "" {
					envOverrides = append(envOverrides, k+"="+v)
				}
			}
		}
		return envOverrides, nil, func() {}, nil
	}

	// Resolve canonical profile from inline payload or local content_hash cache.
	prof := req.Profile
	if prof != nil && req.ProfileCache != nil {
		_ = req.ProfileCache.Put(prof)
	} else if prof == nil && req.ContentHash != "" && req.ProfileCache != nil {
		if cached, hit := req.ProfileCache.Get(req.ContentHash); hit {
			prof = cached
		}
	}

	// layered mode: seed allowlisted host config files first (excluding transcripts/caches/DBs).
	existingDir := ""
	if mode == protocol.SetupLayered {
		hostHome := strings.TrimSpace(req.HostHome)
		if hostHome == "" {
			hostHome, _ = os.UserHomeDir()
		}
		targetDir := ConfigDir(provName, req.SlotDir)
		if err := agentprofile.SeedLayeredConfig(provName, hostHome, targetDir); err != nil {
			return nil, nil, func() {}, fmt.Errorf("seed layered config for %s: %w", provName, err)
		}
		existingDir = targetDir
	}

	// Compile canonical AgentProfile + workspace pre-trust metadata.
	compiled, err := agentprofile.Compile(agentprofile.CompileInput{
		Provider:     provName,
		CheckoutPath: req.CheckoutPath,
		Mode:         mode,
		Profile:      prof,
		IssueTags:    req.IssueTags,
		MCPSecrets:   req.MCPSecrets,
	}, existingDir)
	if err != nil {
		return nil, nil, func() {}, fmt.Errorf("compile agent profile for %s: %w", provName, err)
	}

	bundle := req.Bundle
	if bundle == nil {
		bundle = &protocol.CredentialBundle{}
	}
	envOverrides, cleanup, err = prov.PrepareSlot(req.SlotDir, bundle, SlotOptions{
		PersistentDir: req.PersistentDir,
		Overlay:       compiled.Files,
	})
	if err != nil {
		return nil, nil, func() {}, err
	}
	return envOverrides, compiled.CLIExtraArgs, cleanup, nil
}
