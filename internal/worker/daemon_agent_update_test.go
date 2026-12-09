package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// An update command's variables replace the user's: by name as the OS compares them
// (case-insensitively only on Windows).
func TestMergeEnvComparesKeysAsTheOSDoes(t *testing.T) {
	got := mergeEnv([]string{"Path=/a", "HOME=/h"}, []string{"PATH=/b"})
	want := []string{"Path=/a", "HOME=/h", "PATH=/b"}
	if runtime.GOOS == "windows" {
		want = []string{"HOME=/h", "PATH=/b"}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeEnv = %q, want %q", got, want)
	}
}

func TestExtractNodePackageName(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js", "@anthropic-ai/claude-code"},
		{"C:/Users/bryan/AppData/Roaming/npm/node_modules/@openai/codex/bin/codex.js", "@openai/codex"},
		{"/home/bryan/.local/share/pnpm/global/5/node_modules/grok-cli/dist/index.js", "grok-cli"},
		{"/usr/local/bin/claude", ""},
	}
	for _, tc := range cases {
		if got := extractNodePackageName(tc.path); got != tc.want {
			t.Errorf("extractNodePackageName(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestDetectAgentUpgradeNativeFallback(t *testing.T) {
	plan, reason := DetectAgentUpgrade("claude", "/home/bryan/.local/bin/claude", "/home/bryan/.local/bin/claude")
	if reason != "" {
		t.Fatalf("unexpected unsupported reason: %s", reason)
	}
	if plan.Method != "native" || plan.Latest.Binary != "/home/bryan/.local/bin/claude" || !slices.Equal(plan.Latest.Args, []string{"update"}) {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if exact, ok := plan.Exact("v2.0.1"); !ok || !slices.Equal(exact.Args, []string{"install", "2.0.1"}) {
		t.Fatalf("claude exact = %+v %v, want claude install 2.0.1", exact, ok)
	}
	if _, ok := plan.lkg.(lkgFS); !ok {
		t.Fatalf("claude keeps its LKG by %T, want its files", plan.lkg)
	}

	plan, reason = DetectAgentUpgrade("agy", "/usr/local/bin/agy", "/usr/local/bin/agy")
	if reason != "" || plan.Method != "native" {
		t.Fatalf("unexpected agy plan: %+v reason=%q", plan, reason)
	}
	if _, ok := plan.Exact("1.5.0"); ok {
		t.Fatal("agy installs no given version, yet the plan has a command for one")
	}
}

// touch creates an empty file (and its parents) for detection tests.
func touch(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestDetectAgentUpgradeUsesTheOwningNpmPrefix: an npm install is upgraded in the prefix
// it lives in, with that prefix's npm, never through whatever npm is on PATH.
func TestDetectAgentUpgradeUsesTheOwningNpmPrefix(t *testing.T) {
	prefix := t.TempDir()
	touch(t, filepath.Join(prefix, "bin", "npm"), "")
	touch(t, filepath.Join(prefix, "npm.cmd"), "")
	resolved := filepath.Join(prefix, "lib", "node_modules", "@openai", "codex", "bin", "codex.js")
	plan, reason := DetectAgentUpgrade("codex", filepath.Join(prefix, "bin", "codex"), resolved)
	if reason != "" {
		t.Fatalf("unsupported: %s", reason)
	}
	if plan.Method != protocol.AgentUpdateNPM || !strings.HasPrefix(plan.Latest.Binary, prefix) {
		t.Fatalf("plan = %+v, want npm from %s", plan, prefix)
	}
	want := []string{"install", "-g", "--prefix", prefix, "@openai/codex@latest"}
	if !slices.Equal(plan.Latest.Args, want) {
		t.Fatalf("args = %q, want %q", plan.Latest.Args, want)
	}
	if exact, ok := plan.Exact("0.50.0"); !ok || !slices.Equal(exact.Args, []string{"install", "-g", "--prefix", prefix, "@openai/codex@0.50.0"}) {
		t.Fatalf("exact = %+v %v", exact, ok)
	}
	if k, ok := plan.lkg.(lkgNPMPack); !ok || k.pkg != "@openai/codex" || k.prefix != prefix {
		t.Fatalf("npm LKG = %#v, want the package tarball", plan.lkg)
	}
}

// TestDetectAgentUpgradeReadsAWindowsNpmShim: on Windows PATH holds claude.cmd, a shim
// naming the package; the upgrade targets the shim's own prefix.
func TestDetectAgentUpgradeReadsAWindowsNpmShim(t *testing.T) {
	prefix := t.TempDir()
	touch(t, filepath.Join(prefix, "npm.cmd"), "")
	shim := filepath.Join(prefix, "claude.cmd")
	touch(t, shim, "@ECHO off\r\n"+`"%_prog%"  "%dp0%\node_modules\@anthropic-ai\claude-code\cli.js" %*`+"\r\n")
	plan, reason := DetectAgentUpgrade("claude", shim, shim)
	if reason != "" {
		t.Fatalf("unsupported: %s", reason)
	}
	if plan.Method != protocol.AgentUpdateNPM || !slices.Contains(plan.Latest.Args, "@anthropic-ai/claude-code@latest") || !slices.Contains(plan.Latest.Args, prefix) {
		t.Fatalf("plan = %+v, want npm in %s", plan, prefix)
	}
}

// TestDetectAgentUpgradeRefusesWhatSyreDoesNotOwn: Syre never installs a package it has
// not named for the agent and never touches an agent it doesn't know.
func TestDetectAgentUpgradeRefusesWhatSyreDoesNotOwn(t *testing.T) {
	cases := []struct {
		agent         protocol.AgentCLI
		bin, resolved string
	}{
		{"grok", "/usr/local/bin/grok", "/usr/local/lib/node_modules/grok-cli/dist/index.js"}, // a lookalike package
		{"npm", "/usr/local/bin/npm", "/usr/local/lib/node_modules/npm/bin/npm-cli.js"},
	}
	for _, c := range cases {
		if plan, reason := DetectAgentUpgrade(c.agent, c.bin, c.resolved); reason == "" {
			t.Errorf("%s at %s: plan %+v, want it left alone", c.agent, c.resolved, plan)
		}
	}
	if runtime.GOOS == "linux" {
		if _, reason := DetectAgentUpgrade("claude", "/mnt/c/Users/u/.local/bin/claude.exe", "/mnt/c/Users/u/.local/bin/claude.exe"); !strings.Contains(reason, "Windows") {
			t.Errorf("a Windows install seen from WSL: reason %q", reason)
		}
	}
}

// TestDetectAgentUpgradeNewAgents: opencode, kiro and pi upgrade only through their real
// packages and updaters (read from their releases), in the prefix that owns an npm
// install; a lookalike package, a moved one, or an unknown native install is left alone.
func TestDetectAgentUpgradeNewAgents(t *testing.T) {
	prefix := t.TempDir()
	touch(t, filepath.Join(prefix, "bin", "npm"), "")
	touch(t, filepath.Join(prefix, "npm.cmd"), "")
	mod := func(parts ...string) string {
		return filepath.Join(append([]string{prefix, "lib", "node_modules"}, parts...)...)
	}
	home := filepath.Join(t.TempDir(), "home")
	cases := []struct {
		name, bin, resolved string
		agent               protocol.AgentCLI
		method              protocol.AgentUpdateMethod
		args                []string // the plan's args, in full
		reason              string   // a refusal containing this
	}{
		{name: "opencode npm", agent: "opencode", bin: filepath.Join(prefix, "bin", "opencode"),
			resolved: mod("opencode-ai", "bin", "opencode.exe"), method: protocol.AgentUpdateNPM,
			args: []string{"install", "-g", "--prefix", prefix, "opencode-ai@latest"}},
		{name: "opencode native", agent: "opencode", bin: filepath.Join(home, ".opencode", "bin", "opencode"),
			resolved: filepath.Join(home, ".opencode", "bin", "opencode"), method: protocol.AgentUpdateNative,
			args: []string{"upgrade"}},
		{name: "opencode platform package", agent: "opencode", bin: filepath.Join(prefix, "bin", "opencode"),
			resolved: mod("opencode-linux-x64", "bin", "opencode"), reason: "which Syre does not know"},
		{name: "kiro native", agent: "kiro", bin: filepath.Join(home, ".local", "bin", "kiro-cli"),
			resolved: filepath.Join(home, ".local", "bin", "kiro-cli"), method: protocol.AgentUpdateNative,
			args: []string{"update"}},
		{name: "kiro lookalike npm package", agent: "kiro", bin: filepath.Join(prefix, "bin", "kiro-cli"),
			resolved: mod("kiro-cli", "dist", "index.js"), reason: "which Syre does not know"},
		{name: "pi npm", agent: "pi", bin: filepath.Join(prefix, "bin", "pi"),
			resolved: mod("@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"), method: protocol.AgentUpdateNPM,
			args: []string{"install", "-g", "--prefix", prefix, "@earendil-works/pi-coding-agent@latest"}},
		{name: "pi moved package", agent: "pi", bin: filepath.Join(prefix, "bin", "pi"),
			resolved: mod("@mariozechner", "pi-coding-agent", "dist", "cli.js"), reason: "moved to @earendil-works/pi-coding-agent"},
		{name: "pi native", agent: "pi", bin: filepath.Join(home, ".local", "bin", "pi"),
			resolved: filepath.Join(home, ".local", "bin", "pi"), method: protocol.AgentUpdateNative,
			args: []string{"update", "self"}},
		{name: "grok native", agent: "grok", bin: filepath.Join(home, ".local", "bin", "grok"),
			resolved: filepath.Join(home, ".grok", "downloads", "grok-1.0.104-linux-x86_64"), method: protocol.AgentUpdateNative,
			args: []string{"update"}},
		{name: "copilot native", agent: "copilot", bin: filepath.Join(home, ".local", "bin", "copilot"),
			resolved: filepath.Join(home, ".local", "bin", "copilot"), method: protocol.AgentUpdateNative,
			args: []string{"update"}},
		{name: "codex native", agent: "codex", bin: filepath.Join(home, ".local", "bin", "codex"),
			resolved: filepath.Join(home, ".codex", "packages", "standalone", "releases", "0.171.0-x86_64-unknown-linux-musl", "bin", "codex"),
			method:   protocol.AgentUpdateNative, args: []string{"update"}},
		{name: "muse launcher", agent: "muse", bin: filepath.Join(home, ".local", "bin", "muse"),
			resolved: filepath.Join(home, ".local", "bin", "muse"), method: protocol.AgentUpdateNative,
			args: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, reason := DetectAgentUpgrade(tc.agent, tc.bin, tc.resolved)
			if tc.reason != "" {
				if !strings.Contains(reason, tc.reason) {
					t.Fatalf("reason = %q (plan %+v), want one containing %q", reason, plan, tc.reason)
				}
				return
			}
			if reason != "" {
				t.Fatalf("unsupported: %s", reason)
			}
			if plan.Method != tc.method || !slices.Equal(plan.Latest.Args, tc.args) {
				t.Fatalf("plan = %+v, want %s %q", plan, tc.method, tc.args)
			}
		})
	}
}

// TestFindAgentCLIUsesTheDriversBinary: an agent whose executable is named otherwise
// (kiro runs kiro-cli) is found under that name, for updates and subscription sign-ins alike.
func TestFindAgentCLIUsesTheDriversBinary(t *testing.T) {
	dir := t.TempDir()
	name := "kiro-cli"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	touch(t, filepath.Join(dir, name), "#!/bin/sh\n")
	t.Setenv("PATH", dir)
	got, ok := findAgentCLI("kiro")
	if !ok || !strings.EqualFold(filepath.Base(got), name) {
		t.Fatalf("findAgentCLI(kiro) = %q, %v; want %s", got, ok, name)
	}
}
