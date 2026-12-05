package agentprofile

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestLayeredAllowlistExcludesSessionsAndCaches(t *testing.T) {
	hostHome := t.TempDir()
	claudeHost := filepath.Join(hostHome, ".claude")
	_ = os.MkdirAll(filepath.Join(claudeHost, "projects", "huge"), 0o700)
	_ = os.MkdirAll(filepath.Join(claudeHost, "cache"), 0o700)
	_ = os.MkdirAll(filepath.Join(claudeHost, "skills", "local-xcode"), 0o700)
	_ = os.WriteFile(filepath.Join(claudeHost, "CLAUDE.md"), []byte("# Host rules"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHost, "skills", "local-xcode", "SKILL.md"), []byte("xcode"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHost, "projects", "huge", "session.jsonl"), []byte("huge"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHost, "cache", "blob"), []byte("cache"), 0o600)
	_ = os.WriteFile(filepath.Join(hostHome, ".claude.json"), []byte(`{"mcpServers":{"xcode":{"command":"xcode-mcp"}}}`), 0o600)

	dst := filepath.Join(t.TempDir(), "slot-claude")
	if err := SeedLayeredConfig("claude", hostHome, dst); err != nil {
		t.Fatalf("SeedLayeredConfig: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "CLAUDE.md")); err != nil {
		t.Fatalf("expected CLAUDE.md copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".claude.json")); err != nil {
		t.Fatalf("expected .claude.json copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "skills", "local-xcode", "SKILL.md")); err != nil {
		t.Fatalf("expected host skill copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "projects")); !os.IsNotExist(err) {
		t.Fatalf("projects/ must NOT be copied in layered mode")
	}
	if _, err := os.Stat(filepath.Join(dst, "cache")); !os.IsNotExist(err) {
		t.Fatalf("cache/ must NOT be copied in layered mode")
	}

	// Now compile layered Claude profile: merges Syre MCP + preserves Xcode MCP + pre-trusts worktree + tag-filters skills.
	prof := &protocol.AgentProfile{
		Name:         "Default Fleet",
		DirectivesMD: "# Syre global directives",
		Skills: []protocol.AgentProfileSkill{
			{Name: "universal", SkillMD: "always included"},
			{Name: "go-test", Tags: []string{"golang"}, SkillMD: "go test ./..."},
			{Name: "tf-plan", Tags: []string{"terraform"}, SkillMD: "terraform plan"},
		},
		MCPServers: map[string]protocol.AgentProfileMCPServer{
			"github": {Transport: "stdio", Command: "gh-mcp", SecretEnvKeys: []string{"GITHUB_TOKEN"}},
		},
		Plugins: map[string][]protocol.AgentProfilePlugin{
			"claude": {{ID: "superpowers"}},
		},
	}
	compiled, err := Compile(CompileInput{
		Provider:     "claude",
		WorktreePath: "/work/repo",
		Mode:         protocol.SetupLayered,
		Profile:      prof,
		IssueTags:    []string{"GoLang"},
		MCPSecrets:   map[string]string{"github:GITHUB_TOKEN": "tok-secret"},
	}, dst)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Directives merged.
	md := string(compiled.Files["CLAUDE.md"])
	if !strings.Contains(md, "# Host rules") || !strings.Contains(md, "# Syre global directives") {
		t.Fatalf("expected merged CLAUDE.md, got:\n%s", md)
	}
	// Tag-filtered skills: universal + go-test present, tf-plan absent.
	if _, ok := compiled.Files["skills/universal/SKILL.md"]; !ok {
		t.Fatalf("missing universal skill")
	}
	if _, ok := compiled.Files["skills/go-test/SKILL.md"]; !ok {
		t.Fatalf("missing golang skill")
	}
	if _, ok := compiled.Files["skills/tf-plan/SKILL.md"]; ok {
		t.Fatalf("terraform skill should have been filtered out")
	}
	// .claude.json preserves xcode MCP, adds github MCP with secret, and pre-trusts /work/repo.
	var doc map[string]any
	if err := json.Unmarshal(compiled.Files[".claude.json"], &doc); err != nil {
		t.Fatalf("unmarshal .claude.json: %v", err)
	}
	mcps := doc["mcpServers"].(map[string]any)
	if mcps["xcode"] == nil || mcps["github"] == nil {
		t.Fatalf("expected both xcode and github MCPs, got %+v", mcps)
	}
	ghEnv := mcps["github"].(map[string]any)["env"].(map[string]any)
	if ghEnv["GITHUB_TOKEN"] != "tok-secret" {
		t.Fatalf("expected injected secret, got %+v", ghEnv)
	}
	projs := doc["projects"].(map[string]any)
	if !projs["/work/repo"].(map[string]any)["hasTrustDialogAccepted"].(bool) {
		t.Fatalf("expected pre-trusted worktree in .claude.json")
	}
}

func TestCodexGrokAndProfileCache(t *testing.T) {
	prof := &protocol.AgentProfile{
		ID:           "prof_1",
		Name:         "Fleet",
		DirectivesMD: "Be concise.",
		MCPServers: map[string]protocol.AgentProfileMCPServer{
			"docs": {Command: "docs-mcp", Args: []string{"--stdio"}},
		},
	}
	prof.ContentHash = prof.ComputeContentHash()

	// Codex TOML + trust level.
	codexOut, err := Compile(CompileInput{
		Provider:     "codex",
		WorktreePath: "/work/app",
		Mode:         protocol.SetupManaged,
		Profile:      prof,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	toml := string(codexOut.Files["config.toml"])
	if !strings.Contains(toml, `[mcp_servers."docs"]`) || !strings.Contains(toml, `trust_level = "trusted"`) {
		t.Fatalf("unexpected codex config.toml:\n%s", toml)
	}

	// Grok emits --system-prompt CLI extra arg.
	grokOut, err := Compile(CompileInput{
		Provider: "grok",
		Mode:     protocol.SetupManaged,
		Profile:  prof,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(grokOut.CLIExtraArgs) != 2 || grokOut.CLIExtraArgs[0] != "--system-prompt" {
		t.Fatalf("unexpected grok CLIExtraArgs: %v", grokOut.CLIExtraArgs)
	}

	// Content-hash cache round-trip.
	cache := NewCache(t.TempDir())
	if err := cache.Put(prof); err != nil {
		t.Fatal(err)
	}
	got, ok := cache.Get(prof.ContentHash)
	if !ok || got.Name != "Fleet" || got.ContentHash != prof.ContentHash {
		t.Fatalf("cache.Get = (%+v, %v)", got, ok)
	}
}
