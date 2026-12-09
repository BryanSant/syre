package providers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/protocol"
)

// ErrUnsupported is returned by Refresh when a provider or bundle does not support
// centralized hub OAuth token refresh.
var ErrUnsupported = errors.New("centralized OAuth refresh not supported for this credential")

// SlotOptions configures how PrepareSlot materializes files into a slot directory.
type SlotOptions struct {
	// PersistentDir, when true (used by interactive Syre chats), preserves non-credential
	// session state in slotDir and removes only the materialized credential files on cleanup.
	// When false (used by issue tasks), cleanup removes the entire slotDir.
	PersistentDir bool
	// Overlay carries non-credential config/plugins/skills/MCP files rendered into the slot dir
	// (seam reserved for future Isolated Agent Profiles, SYR-8WRQY).
	Overlay map[string][]byte
}

// CredentialProvider is the per-CLI driver interface shared between syre (hub) and syred (worker).
type CredentialProvider interface {
	ProviderID() string
	// Harvest extracts credentials from a host user home (or staging dir) after a login.
	Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error)
	// PrepareSlot materializes isolated config files & env vars inside slotDir.
	// Callers must invoke cleanup() when the child process exits.
	PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) (envOverrides []string, cleanup func(), err error)
	// Refresh attempts a central OAuth token refresh if supported; returns ErrUnsupported otherwise.
	Refresh(ctx context.Context, bundle *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error)
	// StripForLease returns a copy of bundle safe to lease to a worker (e.g. without refresh_token
	// when the hub owns OAuth refresh).
	StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle
}

var registry = map[string]CredentialProvider{}

func init() {
	for _, p := range []CredentialProvider{
		&ClaudeProvider{},
		&CodexProvider{},
		&CopilotProvider{},
		&GrokProvider{},
		&AgyProvider{},
		&MuseProvider{},
		&OpenCodeProvider{},
		&KiroProvider{},
		&PiProvider{},
		&MockProvider{},
	} {
		registry[p.ProviderID()] = p
	}
}

// Get returns the CredentialProvider for providerID.
func Get(providerID string) (CredentialProvider, bool) {
	p, ok := registry[strings.ToLower(strings.TrimSpace(providerID))]
	return p, ok
}

// All returns all registered provider IDs.
func All() []string {
	return []string{"claude", "codex", "copilot", "grok", "agy", "muse", "opencode", "kiro", "pi"}
}

// CentralRefresh reports whether the hub refreshes provider's logins itself (the
// refresher's 45-minute window), so a lease carries no refresh token and the login never
// expires while the vendor keeps honouring it. Any other login with a known expiry shows
// as expiring a day ahead and sends a push, and is renewed by signing in again.
func CentralRefresh(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "codex", "agy":
		return true
	default:
		return false
	}
}

// HarvestStage harvests a sign-in that ran in stageDir, a staging slot prepared by
// provider's own PrepareSlot: the CLI wrote its login where that slot's environment
// pointed it (stageDir/<provider>, agy's xdg/, or the slot's top for providers whose
// files sit there, such as opencode's data/ and config/).
func HarvestStage(prov CredentialProvider, stageDir string) (*protocol.CredentialBundle, *time.Time, error) {
	var lastErr error
	for _, cand := range []string{filepath.Join(stageDir, prov.ProviderID()), filepath.Join(stageDir, "xdg"), stageDir} {
		b, exp, err := prov.Harvest(cand)
		if err == nil && b != nil {
			return b, exp, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no " + prov.ProviderID() + " sign-in found")
	}
	return nil, nil, lastErr
}

// SignInUnsupported says why provider's browser sign-in can't be harvested into a
// subscription ("" when it can), so the hub refuses before the person signs in rather than after.
// Such a provider's subscriptions are added with an API key.
func SignInUnsupported(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "kiro":
		return kiroNoFileLogin
	default:
		return ""
	}
}

// materializeAuth writes bundle files into baseDir with 0600 permissions inside 0700 dirs.
// It returns the absolute paths of all written files (so PersistentDir cleanup can wipe only them).
func materializeAuth(baseDir string, files map[string][]byte) ([]string, error) {
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create slot dir %s: %w", baseDir, err)
	}
	var written []string
	for rel, data := range files {
		cleanRel := filepath.Clean(rel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
			return written, fmt.Errorf("invalid relative credential file path %q", rel)
		}
		dst := filepath.Join(baseDir, cleanRel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return written, fmt.Errorf("mkdir for %s: %w", cleanRel, err)
		}
		// Through a fresh temporary file renamed over dst: a link left at dst is replaced,
		// never written through, and the agent never reads a partly written file.
		if err := atomicfile.Write(dst, data, 0o600); err != nil {
			return written, fmt.Errorf("write credential file %s: %w", cleanRel, err)
		}
		written = append(written, dst)
	}
	return written, nil
}

// materializeOverlay writes non-credential overlay files (plugins, skills, MCP settings)
// into baseDir. Used by future Isolated Agent Profiles (SYR-8WRQY).
func materializeOverlay(baseDir string, overlay map[string][]byte) error {
	if len(overlay) == 0 {
		return nil
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return fmt.Errorf("create overlay dir %s: %w", baseDir, err)
	}
	for rel, data := range overlay {
		cleanRel := filepath.Clean(rel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
			return fmt.Errorf("invalid relative overlay path %q", rel)
		}
		dst := filepath.Join(baseDir, cleanRel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fmt.Errorf("mkdir for overlay %s: %w", cleanRel, err)
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return fmt.Errorf("write overlay file %s: %w", cleanRel, err)
		}
	}
	return nil
}

// makeCleanup returns a cleanup function that wipes either the whole slotDir (tasks)
// or only the materialized auth files (persistent interactive chat dirs).
func makeCleanup(slotDir string, authFiles []string, persistent bool) func() {
	return func() {
		if !persistent {
			_ = os.RemoveAll(slotDir)
			return
		}
		for _, f := range authFiles {
			_ = os.Remove(f)
		}
	}
}

// buildEnvOverrides emits cleared vars (KEY=), base config overrides, and bundle EnvVars.
func buildEnvOverrides(clearVars []string, baseOverrides map[string]string, bundleEnv map[string]string) []string {
	merged := make(map[string]string, len(clearVars)+len(baseOverrides)+len(bundleEnv))
	for _, k := range clearVars {
		merged[k] = ""
	}
	for k, v := range baseOverrides {
		merged[k] = v
	}
	for k, v := range bundleEnv {
		if strings.TrimSpace(k) != "" {
			merged[k] = v
		}
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// AuthBaseDir is the directory inside slotDir where provider's PrepareSlot writes the
// credential bundle's files: the one place that layout is named, so a refresh rewrites
// the files the agent reads.
func AuthBaseDir(provider, slotDir string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		return filepath.Join(slotDir, "claude")
	case "codex":
		return filepath.Join(slotDir, "codex")
	case "grok":
		return filepath.Join(slotDir, "grok")
	case "agy":
		return filepath.Join(slotDir, "xdg")
	case "muse":
		return filepath.Join(slotDir, "muse")
	case "kiro":
		return filepath.Join(slotDir, "kiro")
	case "pi":
		return filepath.Join(slotDir, "pi")
	case "mock":
		return filepath.Join(slotDir, "mock")
	default: // copilot keeps gh/ and copilot/, opencode config/ and data/, at the slot's top
		return slotDir
	}
}

// RefreshSlotFiles atomically rewrites the credential files a slot already holds, so a
// running agent picks up rotated tokens without ever reading a partly written file. It
// writes only files PrepareSlot materialized and the slot still has: a file the bundle
// gained since, or one a closed chat's cleanup removed, is not created (it would outlive
// the slot's cleanup, which removes only what PrepareSlot wrote), and a path that is not
// a regular file (a link planted in its place) is refused. It returns how many files it
// rewrote.
func RefreshSlotFiles(provider, slotDir string, files map[string][]byte) (int, error) {
	if strings.TrimSpace(slotDir) == "" || len(files) == 0 {
		return 0, nil
	}
	baseDir := AuthBaseDir(provider, slotDir)
	written := 0
	for rel, data := range files {
		cleanRel := filepath.Clean(rel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
			return written, fmt.Errorf("invalid relative credential file path %q", rel)
		}
		dst := filepath.Join(baseDir, cleanRel)
		info, err := os.Lstat(dst)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return written, fmt.Errorf("stat credential file %s: %w", cleanRel, err)
		}
		if !info.Mode().IsRegular() {
			return written, fmt.Errorf("credential file %s is not a regular file", cleanRel)
		}
		if err := atomicfile.Write(dst, data, 0o600); err != nil {
			return written, fmt.Errorf("refresh credential file %s: %w", cleanRel, err)
		}
		written++
	}
	return written, nil
}

// SweepOrphanedSlotDirs removes any leftover .syre-auth-* directories under roots
// (e.g. after a previous syred SIGKILL or power loss).
func SweepOrphanedSlotDirs(roots ...string) int {
	removed := 0
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), ".syre-auth-") {
				if err := os.RemoveAll(filepath.Join(root, e.Name())); err == nil {
					removed++
				}
			}
		}
	}
	return removed
}

func cloneBundle(b *protocol.CredentialBundle) *protocol.CredentialBundle {
	if b == nil {
		return &protocol.CredentialBundle{}
	}
	out := &protocol.CredentialBundle{}
	if len(b.Files) > 0 {
		out.Files = make(map[string][]byte, len(b.Files))
		for k, v := range b.Files {
			cp := make([]byte, len(v))
			copy(cp, v)
			out.Files[k] = cp
		}
	}
	if len(b.EnvVars) > 0 {
		out.EnvVars = make(map[string]string, len(b.EnvVars))
		for k, v := range b.EnvVars {
			out.EnvVars[k] = v
		}
	}
	return out
}

func readFileIfExists(path string) ([]byte, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}
