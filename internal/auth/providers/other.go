package providers

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// CopilotProvider implements CredentialProvider for GitHub Copilot CLI (`copilot` / `gh`).
type CopilotProvider struct{}

func (p *CopilotProvider) ProviderID() string { return "copilot" }

func (p *CopilotProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}

	for _, hp := range []string{
		filepath.Join(userHome, ".config", "gh", "hosts.yml"),
		filepath.Join(userHome, "gh", "hosts.yml"),
		filepath.Join(userHome, "hosts.yml"),
	} {
		if data, ok, err := readFileIfExists(hp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["gh/hosts.yml"] = data
			break
		}
	}
	for _, cp := range []string{
		filepath.Join(userHome, ".copilot", "config.json"),
		filepath.Join(userHome, "copilot", "config.json"),
	} {
		if data, ok, err := readFileIfExists(cp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["copilot/config.json"] = data
			break
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no copilot/gh credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *CopilotProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	authFiles, err := materializeAuth(slotDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(slotDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_HOME", "GH_CONFIG_DIR"},
		map[string]string{
			"GH_CONFIG_DIR": filepath.Join(slotDir, "gh"),
			"COPILOT_HOME":  filepath.Join(slotDir, "copilot"),
		},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *CopilotProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *CopilotProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// GrokProvider implements CredentialProvider for Grok CLI (`grok`).
type GrokProvider struct{}

func (p *GrokProvider) ProviderID() string { return "grok" }

func (p *GrokProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	candidates := []string{"auth.json", "credentials.json", "config.json"}
	for _, name := range candidates {
		for _, base := range []string{filepath.Join(userHome, ".grok"), userHome} {
			if data, ok, err := readFileIfExists(filepath.Join(base, name)); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
				bundle.Files[name] = data
				break
			}
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no grok credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *GrokProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	grokDir := filepath.Join(slotDir, "grok")
	authFiles, err := materializeAuth(grokDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(grokDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"XAI_API_KEY", "GROK_HOME"},
		map[string]string{"GROK_HOME": grokDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *GrokProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *GrokProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// MockProvider is the mock engine's subscription (syred --enable-mock-driver, e2e): no
// files, only the bundle's env (SYRE_MOCK_ACCOUNT names the scripted account).
type MockProvider struct{}

func (p *MockProvider) ProviderID() string { return "mock" }

func (p *MockProvider) Harvest(string) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, errors.New("the mock engine has no login to import")
}

// PrepareSlot points the mock engine at its slot folder (SYRE_MOCK_HOME), where it keeps
// its conversations as a real agent CLI does in its config folder.
func (p *MockProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, _ SlotOptions) ([]string, func(), error) {
	return buildEnvOverrides(nil, map[string]string{MockHomeEnv: ConfigDir("mock", slotDir)}, bundle.EnvVars), func() {}, nil
}

// MockHomeEnv names the mock engine's config folder in its account's environment.
const MockHomeEnv = "SYRE_MOCK_HOME"

func (p *MockProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *MockProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// AgyProvider implements CredentialProvider for Antigravity CLI (`agy`).
type AgyProvider struct{}

func (p *AgyProvider) ProviderID() string { return "agy" }

func (p *AgyProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, ap := range []string{
		filepath.Join(userHome, ".config", "gcloud", "application_default_credentials.json"),
		filepath.Join(userHome, "gcloud", "application_default_credentials.json"),
	} {
		if data, ok, err := readFileIfExists(ap); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["gcloud/application_default_credentials.json"] = data
			break
		}
	}
	for _, name := range []string{"credentials.json", "auth.json"} {
		for _, base := range []string{filepath.Join(userHome, ".config", "agy"), filepath.Join(userHome, "agy"), userHome} {
			if data, ok, err := readFileIfExists(filepath.Join(base, name)); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
				bundle.Files[filepath.Join("agy", name)] = data
				break
			}
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no agy credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *AgyProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	xdgDir := filepath.Join(slotDir, "xdg")
	authFiles, err := materializeAuth(xdgDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(xdgDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	baseEnv := map[string]string{"XDG_CONFIG_HOME": xdgDir}
	if _, ok := bundle.Files["gcloud/application_default_credentials.json"]; ok {
		baseEnv["GOOGLE_APPLICATION_CREDENTIALS"] = filepath.Join(xdgDir, "gcloud", "application_default_credentials.json")
	}
	env := buildEnvOverrides(
		[]string{"GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"},
		baseEnv,
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *AgyProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *AgyProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// MuseProvider implements CredentialProvider for Muse CLI (`muse`).
type MuseProvider struct{}

func (p *MuseProvider) ProviderID() string { return "muse" }

func (p *MuseProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, mp := range []string{
		filepath.Join(userHome, ".config", "muse", "auth.json"),
		filepath.Join(userHome, "muse", "auth.json"),
		filepath.Join(userHome, "auth.json"),
	} {
		if data, ok, err := readFileIfExists(mp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["auth.json"] = data
			break
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no muse credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *MuseProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	museDir := filepath.Join(slotDir, "muse")
	authFiles, err := materializeAuth(museDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(museDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"META_API_KEY", "MUSE_AUTH_PATH"},
		map[string]string{"MUSE_AUTH_PATH": filepath.Join(museDir, "auth.json")},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *MuseProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *MuseProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}
