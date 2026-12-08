package agentprofile

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// layeredAllowlist maps each provider to the exact config files/subdirs copied from the
// host CLI directory in layered mode. Multi-GB session transcripts, caches, debug logs,
// and SQLite DBs (projects/, sessions/, session-state/, conversations/, cache/, debug/)
// are intentionally excluded so layered slot creation stays fast and clean.
var layeredAllowlist = map[string]struct {
	hostSubdir string
	items      []string
	extraFiles map[string]string // host-home-relative src -> dst-relative target
}{
	"claude": {
		hostSubdir: ".claude",
		items:      []string{"CLAUDE.md", "settings.json", "settings.local.json", "skills", "agents", "commands", "plugins"},
		extraFiles: map[string]string{".claude.json": ".claude.json"},
	},
	"codex": {
		hostSubdir: ".codex",
		items:      []string{"AGENTS.md", "config.toml", "instructions.md", "skills"},
	},
	"copilot": {
		hostSubdir: ".copilot",
		items:      []string{"AGENTS.md", "config.json", "mcp-config.json", "skills"},
	},
	"grok": {
		hostSubdir: ".grok",
		items:      []string{"config.json", "mcp.json", "AGENTS.md", "skills"},
	},
	"agy": {
		hostSubdir: filepath.Join(".config", "agy"),
		items:      []string{"AGENTS.md", "GEMINI.md", "settings.json", "mcp.json", "skills"},
	},
	"muse": {
		hostSubdir: filepath.Join(".config", "muse"),
		items:      []string{"config.json", "AGENTS.md", "mcp.json", "skills"},
	},
	"opencode": {
		hostSubdir: filepath.Join(".config", "opencode"),
		items:      []string{"opencode.json", "AGENTS.md", "skills"},
	},
	"kiro": {
		hostSubdir: ".kiro",
		items:      []string{"AGENTS.md", "settings", "skills", "agents"},
	},
	"pi": {
		hostSubdir: filepath.Join(".pi", "agent"),
		items:      []string{"settings.json", "models.json", "mcp.json", "AGENTS.md", "skills"},
	},
}

// SeedLayeredConfig copies only the allowlisted host config files for provider from
// hostHome into dstDir. Missing host files are ignored.
func SeedLayeredConfig(provider, hostHome, dstDir string) error {
	spec, ok := layeredAllowlist[strings.ToLower(strings.TrimSpace(provider))]
	if !ok || strings.TrimSpace(hostHome) == "" || strings.TrimSpace(dstDir) == "" {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	srcRoot := filepath.Join(hostHome, spec.hostSubdir)
	for _, rel := range spec.items {
		src := filepath.Join(srcRoot, rel)
		info, err := os.Stat(src)
		if err != nil {
			continue
		}
		dst := filepath.Join(dstDir, rel)
		if info.IsDir() {
			if err := copyDirBounded(src, dst, 4); err != nil {
				return err
			}
		} else {
			if err := copyFile(src, dst, 0o600); err != nil {
				return err
			}
		}
	}
	for srcRel, dstRel := range spec.extraFiles {
		src := filepath.Join(hostHome, srcRel)
		if info, err := os.Stat(src); err == nil && !info.IsDir() {
			if err := copyFile(src, filepath.Join(dstDir, dstRel), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyDirBounded(src, dst string, maxDepth int) error {
	if maxDepth < 0 {
		return nil
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		// Never copy runtime locks, sockets, or DB files even inside allowlisted subdirs.
		if strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".db-wal") || strings.HasSuffix(name, ".db-shm") {
			continue
		}
		s := filepath.Join(src, name)
		d := filepath.Join(dst, name)
		if e.IsDir() {
			if err := copyDirBounded(s, d, maxDepth-1); err != nil {
				return err
			}
		} else if e.Type().IsRegular() {
			if err := copyFile(s, d, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	werr := out.Close()
	if cerr != nil {
		return cerr
	}
	return werr
}
