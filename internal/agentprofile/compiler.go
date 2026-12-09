package agentprofile

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// CompileInput configures one canonical AgentProfile compilation for a target CLI.
type CompileInput struct {
	Provider     string
	CheckoutPath string
	Mode         protocol.AgentSetupMode
	Profile      *protocol.AgentProfile
	IssueTags    []string
	MCPSecrets   map[string]string // "<serverName>:<envKey>" -> secret value
}

// CompiledSetup is the provider-native output ready to be materialized into a slot dir.
type CompiledSetup struct {
	Files        map[string][]byte
	CLIExtraArgs []string
}

// FilterSkills returns universal skills (no tags) plus any skill whose tags intersect issueTags.
func FilterSkills(skills []protocol.AgentProfileSkill, issueTags []string) []protocol.AgentProfileSkill {
	if len(skills) == 0 {
		return nil
	}
	tagSet := make(map[string]bool, len(issueTags))
	for _, t := range issueTags {
		if norm := strings.ToLower(strings.TrimSpace(t)); norm != "" {
			tagSet[norm] = true
		}
	}
	out := make([]protocol.AgentProfileSkill, 0, len(skills))
	for _, sk := range skills {
		if len(sk.Tags) == 0 {
			out = append(out, sk)
			continue
		}
		for _, st := range sk.Tags {
			if tagSet[strings.ToLower(strings.TrimSpace(st))] {
				out = append(out, sk)
				break
			}
		}
	}
	return out
}

// Compile projects a canonical AgentProfile into the native config layout for in.Provider.
// If existingDir is non-empty (e.g. after SeedLayeredConfig in layered mode), existing
// directives and JSON/TOML MCP configs are deep-merged rather than overwritten.
func Compile(in CompileInput, existingDir string) (*CompiledSetup, error) {
	out := &CompiledSetup{Files: map[string][]byte{}}
	prov := strings.ToLower(strings.TrimSpace(in.Provider))
	if in.Mode == protocol.SetupHostSpecific {
		return out, nil
	}

	c := &profileCompile{out: out, in: in, existingDir: existingDir}
	if in.Profile != nil {
		c.directives = strings.TrimSpace(in.Profile.DirectivesMD)
		c.skills = FilterSkills(in.Profile.Skills, in.IssueTags)
		c.mcpServers = in.Profile.MCPServers
		if in.Profile.Plugins != nil {
			c.plugins = in.Profile.Plugins[prov]
		}
	}

	var err error
	switch prov {
	case "claude":
		err = c.claude()
	case "codex":
		c.codex()
	case "copilot":
		err = c.generic("copilot/AGENTS.md", "copilot/skills", "mcp-config.json", "copilot/mcp-config.json")
	case "agy":
		err = c.agy()
	case "grok":
		err = c.grok()
	case "muse", "pi":
		err = c.generic("AGENTS.md", "skills", "mcp.json", "mcp.json")
	case "opencode":
		err = c.generic("AGENTS.md", "skills", "opencode.json", "opencode.json")
	case "kiro":
		err = c.generic("AGENTS.md", "skills", filepath.Join("settings", "mcp.json"), "settings/mcp.json")
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// profileCompile is one Compile: the profile's parts for the provider, and the
// files they compile to.
type profileCompile struct {
	out         *CompiledSetup
	in          CompileInput
	existingDir string
	directives  string
	skills      []protocol.AgentProfileSkill
	mcpServers  map[string]protocol.AgentProfileMCPServer
	plugins     []protocol.AgentProfilePlugin
}

// markdown writes the directives, merged over existingDir's existingName, to
// the file key when there are any.
func (c *profileCompile) markdown(key, existingName string) {
	if c.directives != "" {
		c.out.Files[key] = mergeMarkdown(filepath.Join(c.existingDir, existingName), c.directives)
	}
}

// genericMCP writes the MCP servers as a generic MCP JSON, merged over
// existingDir's existingRel, to the file key when there are any.
func (c *profileCompile) genericMCP(existingRel, key string) error {
	if len(c.mcpServers) > 0 {
		mcpJSON, err := buildGenericMCPJSON(filepath.Join(c.existingDir, existingRel), c.mcpServers, c.in.MCPSecrets)
		if err != nil {
			return err
		}
		c.out.Files[key] = mcpJSON
	}
	return nil
}

// generic compiles for a CLI that reads AGENTS.md directives, a skills
// directory and a generic MCP JSON.
func (c *profileCompile) generic(mdKey, skillsPrefix, mcpExistingRel, mcpKey string) error {
	c.markdown(mdKey, "AGENTS.md")
	renderSkills(c.out.Files, skillsPrefix, c.skills)
	return c.genericMCP(mcpExistingRel, mcpKey)
}

// claude compiles CLAUDE.md, skills, .claude.json and, with plugins,
// settings.json.
func (c *profileCompile) claude() error {
	c.markdown("CLAUDE.md", "CLAUDE.md")
	renderSkills(c.out.Files, "skills", c.skills)
	claudeJSON, err := buildClaudeJSON(filepath.Join(c.existingDir, ".claude.json"), c.mcpServers, c.in.MCPSecrets, c.in.CheckoutPath)
	if err != nil {
		return err
	}
	if len(claudeJSON) > 0 {
		c.out.Files[".claude.json"] = claudeJSON
	}
	if len(c.plugins) > 0 {
		settingsJSON, err := mergeClaudePlugins(filepath.Join(c.existingDir, "settings.json"), c.plugins)
		if err != nil {
			return err
		}
		c.out.Files["settings.json"] = settingsJSON
	}
	return nil
}

// codex compiles AGENTS.md, skills and config.toml.
func (c *profileCompile) codex() {
	c.markdown("AGENTS.md", "AGENTS.md")
	renderSkills(c.out.Files, "skills", c.skills)
	tomlBytes := buildCodexConfigTOML(filepath.Join(c.existingDir, "config.toml"), c.mcpServers, c.in.MCPSecrets, c.in.CheckoutPath)
	if len(tomlBytes) > 0 {
		c.out.Files["config.toml"] = tomlBytes
	}
}

// agy compiles AGENTS.md and GEMINI.md, skills and mcp.json under agy/.
func (c *profileCompile) agy() error {
	c.markdown("agy/AGENTS.md", "AGENTS.md")
	c.markdown("agy/GEMINI.md", "GEMINI.md")
	renderSkills(c.out.Files, "agy/skills", c.skills)
	return c.genericMCP("mcp.json", "agy/mcp.json")
}

// grok compiles AGENTS.md (also passed as --system-prompt), skills and
// mcp.json.
func (c *profileCompile) grok() error {
	if c.directives != "" {
		c.markdown("AGENTS.md", "AGENTS.md")
		c.out.CLIExtraArgs = append(c.out.CLIExtraArgs, "--system-prompt", c.directives)
	}
	renderSkills(c.out.Files, "skills", c.skills)
	return c.genericMCP("mcp.json", "mcp.json")
}

func mergeMarkdown(existingPath, syreMD string) []byte {
	var buf bytes.Buffer
	if existingPath != "" {
		if prev, err := os.ReadFile(existingPath); err == nil && len(bytes.TrimSpace(prev)) > 0 {
			buf.Write(bytes.TrimRight(prev, "\r\n"))
			buf.WriteString("\n\n<!-- Syre Agent Profile Directives -->\n")
		}
	}
	buf.WriteString(syreMD)
	buf.WriteByte('\n')
	return buf.Bytes()
}

func renderSkills(files map[string][]byte, basePrefix string, skills []protocol.AgentProfileSkill) {
	for _, sk := range skills {
		name := sanitizeSegment(sk.Name)
		if name == "" {
			continue
		}
		files[filepath.ToSlash(filepath.Join(basePrefix, name, "SKILL.md"))] = []byte(sk.SkillMD)
		for rel, content := range sk.SupportingFiles {
			clean := filepath.Clean(rel)
			if clean == "." || clean == ".." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
				continue
			}
			files[filepath.ToSlash(filepath.Join(basePrefix, name, clean))] = []byte(content)
		}
	}
}

func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	s = strings.ReplaceAll(s, "..", "")
	return s
}

func resolveMCPServerEnv(srvName string, srv protocol.AgentProfileMCPServer, secrets map[string]string) map[string]string {
	env := map[string]string{}
	for k, v := range srv.Env {
		env[k] = v
	}
	prefix := srvName + ":"
	for k, v := range secrets {
		if strings.HasPrefix(k, prefix) {
			envKey := strings.TrimPrefix(k, prefix)
			if envKey != "" && v != "" {
				env[envKey] = v
			}
		}
	}
	return env
}

func mcpServerEntryMap(srvName string, srv protocol.AgentProfileMCPServer, secrets map[string]string) map[string]any {
	entry := map[string]any{}
	transport := protocol.MCPTransport(strings.ToLower(strings.TrimSpace(string(srv.Transport))))
	if transport == "" {
		if srv.URL != "" {
			transport = protocol.MCPHTTP
		} else {
			transport = protocol.MCPStdio
		}
	}
	if transport == protocol.MCPHTTP || transport == protocol.MCPSSE {
		entry["type"] = transport
		entry["url"] = srv.URL
		if len(srv.Headers) > 0 {
			entry["headers"] = srv.Headers
		}
	} else {
		entry["command"] = srv.Command
		if len(srv.Args) > 0 {
			entry["args"] = srv.Args
		}
		if env := resolveMCPServerEnv(srvName, srv, secrets); len(env) > 0 {
			entry["env"] = env
		}
	}
	return entry
}

func buildClaudeJSON(existingPath string, servers map[string]protocol.AgentProfileMCPServer, secrets map[string]string, checkoutPath string) ([]byte, error) {
	doc := map[string]any{}
	if existingPath != "" {
		if raw, err := os.ReadFile(existingPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = json.Unmarshal(raw, &doc)
		}
	}
	if len(servers) > 0 {
		mcpMap, _ := doc["mcpServers"].(map[string]any)
		if mcpMap == nil {
			mcpMap = map[string]any{}
		}
		for name, srv := range servers {
			mcpMap[name] = mcpServerEntryMap(name, srv, secrets)
		}
		doc["mcpServers"] = mcpMap
	}
	if wt := strings.TrimSpace(checkoutPath); wt != "" {
		projs, _ := doc["projects"].(map[string]any)
		if projs == nil {
			projs = map[string]any{}
		}
		entry, _ := projs[wt].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
		}
		entry["hasTrustDialogAccepted"] = true
		projs[wt] = entry
		doc["projects"] = projs
	}
	if len(doc) == 0 {
		return nil, nil
	}
	return json.Marshal(doc)
}

func mergeClaudePlugins(existingPath string, plugins []protocol.AgentProfilePlugin) ([]byte, error) {
	doc := map[string]any{}
	if existingPath != "" {
		if raw, err := os.ReadFile(existingPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = json.Unmarshal(raw, &doc)
		}
	}
	enabled, _ := doc["enabledPlugins"].(map[string]any)
	if enabled == nil {
		enabled = map[string]any{}
	}
	for _, pl := range plugins {
		if id := strings.TrimSpace(pl.ID); id != "" {
			enabled[id] = true
		}
	}
	doc["enabledPlugins"] = enabled
	return json.Marshal(doc)
}

func buildGenericMCPJSON(existingPath string, servers map[string]protocol.AgentProfileMCPServer, secrets map[string]string) ([]byte, error) {
	doc := map[string]any{}
	if existingPath != "" {
		if raw, err := os.ReadFile(existingPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = json.Unmarshal(raw, &doc)
		}
	}
	mcpMap, _ := doc["mcpServers"].(map[string]any)
	if mcpMap == nil {
		mcpMap = map[string]any{}
	}
	for name, srv := range servers {
		mcpMap[name] = mcpServerEntryMap(name, srv, secrets)
	}
	doc["mcpServers"] = mcpMap
	return json.Marshal(doc)
}

func buildCodexConfigTOML(existingPath string, servers map[string]protocol.AgentProfileMCPServer, secrets map[string]string, checkoutPath string) []byte {
	var buf bytes.Buffer
	if existingPath != "" {
		if prev, err := os.ReadFile(existingPath); err == nil && len(bytes.TrimSpace(prev)) > 0 {
			buf.Write(bytes.TrimRight(prev, "\r\n"))
			buf.WriteString("\n\n")
		}
	}
	names := make([]string, 0, len(servers))
	for k := range servers {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		srv := servers[name]
		fmt.Fprintf(&buf, "[mcp_servers.%q]\n", name)
		if srv.URL != "" {
			fmt.Fprintf(&buf, "url = %q\n", srv.URL)
		} else {
			fmt.Fprintf(&buf, "command = %q\n", srv.Command)
			if len(srv.Args) > 0 {
				quoted := make([]string, len(srv.Args))
				for i, a := range srv.Args {
					quoted[i] = fmt.Sprintf("%q", a)
				}
				fmt.Fprintf(&buf, "args = [%s]\n", strings.Join(quoted, ", "))
			}
		}
		if env := resolveMCPServerEnv(name, srv, secrets); len(env) > 0 {
			envKeys := make([]string, 0, len(env))
			for k := range env {
				envKeys = append(envKeys, k)
			}
			slices.Sort(envKeys)
			fmt.Fprintf(&buf, "\n[mcp_servers.%q.env]\n", name)
			for _, k := range envKeys {
				fmt.Fprintf(&buf, "%s = %q\n", k, env[k])
			}
		}
		buf.WriteByte('\n')
	}
	if wt := strings.TrimSpace(checkoutPath); wt != "" {
		fmt.Fprintf(&buf, "[projects.%q]\ntrust_level = \"trusted\"\n", wt)
	}
	return buf.Bytes()
}
