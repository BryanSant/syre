package chat

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Agent skills from the hub (AgentChatOpen.Skills, SYR-BPFVN: the orchestrator's scheduler
// skill). syred keeps them in one folder it owns, laid out as a plugin:
//
//	<state dir>/agent-plugins/syre/.claude-plugin/plugin.json
//	<state dir>/agent-plugins/syre/skills/<name>/SKILL.md
//
// and hands that folder to the agent the way it loads skills (verified 2026-11-28 on
// claude 2.x, codex 0.171, grok, copilot, cursor-agent and agy 1.5):
//
//	claude   --plugin-dir <folder>             (skill syre:<name>)
//	copilot  --plugin-dir <folder>             (skill syre:<name>)
//	grok     session/new _meta.pluginDirs      (skill <name>)
//	codex    app-server skills/extraRoots/set  (<folder>/skills; skill syre:<name>)
//	cursor   ~/.cursor/skills/<name>           (its ACP mode ignores --plugin-dir)
//	agy      ~/.gemini/config/skills/<name>    (no per-session skill option)
//	muse     ~/.config/muse/skills/<name>      (no per-session skill option; `muse skills list`
//	                                            shows it as a user skill, verified on 1.4.25)
//	opencode OPENCODE_CONFIG_CONTENT skills.paths (<folder>/skills; `opencode debug skill`, 1.19.6)
//	pi       --skill <folder>/skills           (pi 1.8.0)
//
// kiro gets none (orchestrator.AgentLoadsSkills): its `acp` has no per-session skill
// option and no skill folder was verified. claude, copilot, grok, codex, opencode and pi
// load it per session: nothing outside syred's folder changes and only the orchestrator
// chat sees the skill. cursor, agy and muse only read skills from the user's own folder,
// so there the skill is copied in (and visible to the user's other sessions of that
// agent; its description scopes it to Syre Orchestrator). Every write happens only
// when the content differs, so installing again is a no-op and a hub with newer content
// updates it in place. RemoveSkillCopies takes the user-folder copies out again.

// SkillPluginName is the plugin name of syred's skill folder (claude, copilot and codex show
// its skills as syre:<name>).
const SkillPluginName = "syre"

// SkillPluginDir is syred's skill plugin folder under its state dir.
func SkillPluginDir(stateDir string) string {
	return filepath.Join(stateDir, "agent-plugins", SkillPluginName)
}

var skillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// skillPluginManifest is the plugin manifest claude, copilot and grok read.
const skillPluginManifest = `{"name":"syre","version":"1.0.0","description":"Skills Syre installs for its agent chats (managed by syred; rewritten on every chat open)."}` + "\n"

// userSkillsDir is the user skill folder of an agent that has no per-session way to load
// skills ("" for agents that do).
func userSkillsDir(agent, home string) string {
	switch agent {
	case "agy":
		return filepath.Join(home, ".gemini", "config", "skills")
	case "muse":
		return filepath.Join(home, ".config", "muse", "skills")
	}
	return ""
}

// skillCopyMarker starts the user-folder copies syred writes, so RemoveSkillCopies only
// removes files it wrote.
const skillCopyMarker = "<!-- managed by syred: Syre rewrites this file; edits are lost -->\n"

// InstallSkills writes skills into the plugin folder pluginDir, and for an agent that
// only reads its user folder, copies them into that folder under home. Skills in the
// plugin folder that are not in skills are removed. It reports whether anything changed.
func InstallSkills(pluginDir, home, agent string, skills []protocol.AgentSkill) (changed bool, err error) {
	want := map[string]bool{}
	for _, sk := range skills {
		if !skillNameRe.MatchString(sk.Name) {
			return changed, fmt.Errorf("invalid skill name %q", sk.Name)
		}
		want[sk.Name] = true
	}
	c, err := writeIfChanged(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(skillPluginManifest))
	if err != nil {
		return changed, err
	}
	changed = changed || c
	for _, sk := range skills {
		c, err := writeIfChanged(filepath.Join(pluginDir, "skills", sk.Name, "SKILL.md"), []byte(sk.Content))
		if err != nil {
			return changed, err
		}
		changed = changed || c
	}
	if entries, err := os.ReadDir(filepath.Join(pluginDir, "skills")); err == nil {
		for _, e := range entries {
			if !want[e.Name()] {
				if err := os.RemoveAll(filepath.Join(pluginDir, "skills", e.Name())); err != nil {
					return changed, err
				}
				changed = true
			}
		}
	}
	if dir := userSkillsDir(agent, home); dir != "" && home != "" {
		for _, sk := range skills {
			c, err := writeIfChanged(filepath.Join(dir, sk.Name, "SKILL.md"), []byte(withCopyMarker(sk.Content)))
			if err != nil {
				return changed, err
			}
			changed = changed || c
		}
	}
	return changed, nil
}

// withCopyMarker puts the marker after the frontmatter (which must stay first).
func withCopyMarker(content string) string {
	if rest, ok := strings.CutPrefix(content, "---\n"); ok {
		if i := strings.Index(rest, "\n---\n"); i >= 0 {
			end := len("---\n") + i + len("\n---\n")
			return content[:end] + skillCopyMarker + content[end:]
		}
	}
	return skillCopyMarker + content
}

// RemoveSkillCopies removes the skills syred copied into the user skill folders of
// agy and muse (the files that carry its marker) and the plugin folder pluginDir.
// It returns the paths it removed.
func RemoveSkillCopies(pluginDir, home string) ([]string, error) {
	var removed []string
	for _, agent := range []string{"agy", "muse"} {
		dir := userSkillsDir(agent, home)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name(), "SKILL.md")
			data, err := os.ReadFile(p)
			if err != nil || !bytes.Contains(data, []byte(skillCopyMarker)) {
				continue
			}
			if err := os.Remove(p); err != nil {
				return removed, err
			}
			_ = os.Remove(filepath.Dir(p)) // only when empty
			removed = append(removed, p)
		}
	}
	if pluginDir != "" {
		if _, err := os.Stat(pluginDir); err == nil {
			if err := os.RemoveAll(pluginDir); err != nil {
				return removed, err
			}
			removed = append(removed, pluginDir)
			_ = os.Remove(filepath.Dir(pluginDir)) // agent-plugins, only when empty
		}
	}
	return removed, nil
}

// writeIfChanged writes data to path (atomically, through a temp file in the same
// folder) unless it already holds exactly data.
func writeIfChanged(path string, data []byte) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".syre-skill-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0o644)
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return false, werr
	}
	return true, nil
}
