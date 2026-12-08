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

	var (
		directives string
		skills     []protocol.AgentProfileSkill
		mcpServers map[string]protocol.AgentProfileMCPServer
		plugins    []protocol.AgentProfilePlugin
	)
	if in.Profile != nil {
		directives = strings.TrimSpace(in.Profile.DirectivesMD)
		skills = FilterSkills(in.Profile.Skills, in.IssueTags)
		mcpServers = in.Profile.MCPServers
		if in.Profile.Plugins != nil {
			plugins = in.Profile.Plugins[prov]
		}
	}

	switch prov {
	case "claude":
		if directives != "" {
			out.Files["CLAUDE.md"] = mergeMarkdown(filepath.Join(existingDir, "CLAUDE.md"), directives)
		}
		renderSkills(out.Files, "skills", skills)
		claudeJSON, err := buildClaudeJSON(filepath.Join(existingDir, ".claude.json"), mcpServers, in.MCPSecrets, in.CheckoutPath)
		if err != nil {
			return nil, err
		}
		if len(claudeJSON) > 0 {
			out.Files[".claude.json"] = claudeJSON
		}
		if len(plugins) > 0 {
			settingsJSON, err := mergeClaudePlugins(filepath.Join(existingDir, "settings.json"), plugins)
			if err != nil {
				return nil, err
			}
			out.Files["settings.json"] = settingsJSON
		}

	case "codex":
		if directives != "" {
			out.Files["AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
		}
		renderSkills(out.Files, "skills", skills)
		tomlBytes := buildCodexConfigTOML(filepath.Join(existingDir, "config.toml"), mcpServers, in.MCPSecrets, in.CheckoutPath)
		if len(tomlBytes) > 0 {
			out.Files["config.toml"] = tomlBytes
		}

	case "copilot":
		if directives != "" {
			out.Files["copilot/AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
		}
		renderSkills(out.Files, "copilot/skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "mcp-config.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["copilot/mcp-config.json"] = mcpJSON
		}

	case "agy":
		if directives != "" {
			md := mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
			out.Files["agy/AGENTS.md"] = md
			out.Files["agy/GEMINI.md"] = mergeMarkdown(filepath.Join(existingDir, "GEMINI.md"), directives)
		}
		renderSkills(out.Files, "agy/skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "mcp.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["agy/mcp.json"] = mcpJSON
		}

	case "grok":
		if directives != "" {
			out.Files["AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
			out.CLIExtraArgs = append(out.CLIExtraArgs, "--system-prompt", directives)
		}
		renderSkills(out.Files, "skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "mcp.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["mcp.json"] = mcpJSON
		}

	case "muse", "pi":
		if directives != "" {
			out.Files["AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
		}
		renderSkills(out.Files, "skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "mcp.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["mcp.json"] = mcpJSON
		}

	case "opencode":
		if directives != "" {
			out.Files["AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
		}
		renderSkills(out.Files, "skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "opencode.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["opencode.json"] = mcpJSON
		}

	case "kiro":
		if directives != "" {
			out.Files["AGENTS.md"] = mergeMarkdown(filepath.Join(existingDir, "AGENTS.md"), directives)
		}
		renderSkills(out.Files, "skills", skills)
		if len(mcpServers) > 0 {
			mcpJSON, err := buildGenericMCPJSON(filepath.Join(existingDir, "settings", "mcp.json"), mcpServers, in.MCPSecrets)
			if err != nil {
				return nil, err
			}
			out.Files["settings/mcp.json"] = mcpJSON
		}
	}

	return out, nil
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
