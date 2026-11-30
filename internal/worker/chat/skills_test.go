package chat

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const testSkillV1 = "---\nname: syre-scheduler\ndescription: test skill.\n---\n\n# v1\n"
const testSkillV2 = "---\nname: syre-scheduler\ndescription: test skill.\n---\n\n# v2\n"

func mtime(t *testing.T, p string) time.Time {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

func TestInstallSkillsIsIdempotentAndUpdatesInPlace(t *testing.T) {
	plugin := filepath.Join(t.TempDir(), "agent-plugins", "syre")
	home := t.TempDir()
	skill := filepath.Join(plugin, "skills", "syre-scheduler", "SKILL.md")
	manifest := filepath.Join(plugin, ".claude-plugin", "plugin.json")

	changed, err := InstallSkills(plugin, home, "claude", []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV1}})
	if err != nil || !changed {
		t.Fatalf("first install: changed=%v err=%v", changed, err)
	}
	if b, _ := os.ReadFile(skill); string(b) != testSkillV1 {
		t.Fatalf("SKILL.md = %q", b)
	}
	if b, _ := os.ReadFile(manifest); !strings.Contains(string(b), `"name":"syre"`) {
		t.Fatalf("plugin.json = %q", b)
	}
	// Backdate the files so a rewrite would show.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, p := range []string{skill, manifest} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	changed, err = InstallSkills(plugin, home, "claude", []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV1}})
	if err != nil || changed {
		t.Fatalf("second install: changed=%v err=%v", changed, err)
	}
	if !mtime(t, skill).Equal(old) || !mtime(t, manifest).Equal(old) {
		t.Fatal("installing the same skill again rewrote it")
	}
	// New content from the hub replaces it.
	changed, err = InstallSkills(plugin, home, "claude", []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV2}})
	if err != nil || !changed {
		t.Fatalf("update: changed=%v err=%v", changed, err)
	}
	if b, _ := os.ReadFile(skill); string(b) != testSkillV2 {
		t.Fatalf("SKILL.md after update = %q", b)
	}
	// A skill the hub no longer sends leaves syred's folder; no temp files remain.
	changed, err = InstallSkills(plugin, home, "claude", []protocol.AgentSkill{{Name: "syre-other", Content: testSkillV1}})
	if err != nil || !changed {
		t.Fatalf("replace: changed=%v err=%v", changed, err)
	}
	if _, err := os.Stat(skill); !os.IsNotExist(err) {
		t.Fatalf("stale skill kept: %v", err)
	}
	_ = filepath.WalkDir(plugin, func(p string, d os.DirEntry, _ error) error {
		if strings.HasPrefix(d.Name(), ".syre-skill-") {
			t.Errorf("temp file left: %s", p)
		}
		return nil
	})
	// claude and the other per-session agents leave the user's own folders alone.
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("claude install wrote into the home folder: %v", entries)
	}
	if _, err := InstallSkills(plugin, home, "claude", []protocol.AgentSkill{{Name: "../evil", Content: "x"}}); err == nil {
		t.Error("a skill name with a path was accepted")
	}
}

func TestInstallSkillsCopiesIntoCursorAgyAndMuseUserFolders(t *testing.T) {
	plugin := filepath.Join(t.TempDir(), "agent-plugins", "syre")
	home := t.TempDir()
	// The user's own skill, which syred must never remove.
	own := filepath.Join(home, ".cursor", "skills", "mine", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte("---\nname: mine\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for agent, dir := range map[string]string{"cursor": ".cursor/skills", "agy": ".gemini/config/skills", "muse": ".config/muse/skills"} {
		if _, err := InstallSkills(plugin, home, agent, []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV1}}); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(home, filepath.FromSlash(dir), "syre-scheduler", "SKILL.md")
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v", agent, err)
		}
		// The frontmatter stays first; the marker follows it.
		if !strings.HasPrefix(string(b), "---\nname: syre-scheduler\ndescription: test skill.\n---\n"+skillCopyMarker) || !strings.HasSuffix(string(b), "# v1\n") {
			t.Fatalf("%s copy = %q", agent, b)
		}
		changed, err := InstallSkills(plugin, home, agent, []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV1}})
		if err != nil || changed {
			t.Fatalf("%s: second install changed=%v err=%v", agent, changed, err)
		}
	}
	removed, err := RemoveSkillCopies(plugin, home)
	if err != nil || len(removed) != 4 {
		t.Fatalf("removed %v, err %v", removed, err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Fatalf("the user's own skill was removed: %v", err)
	}
	if _, err := os.Stat(plugin); !os.IsNotExist(err) {
		t.Fatalf("plugin folder kept: %v", err)
	}
}

// skillsEngine records the open options the manager hands it.
type skillsEngine struct {
	agent string
	mu    sync.Mutex
	opts  []protocol.AgentChatOpen
}

func (e *skillsEngine) Agent() string { return e.agent }
func (e *skillsEngine) Probe(context.Context, Account) protocol.AgentAccount {
	return protocol.AgentAccount{}
}
func (e *skillsEngine) Open(_ context.Context, _ Account, o protocol.AgentChatOpen, emit Emit) (Session, error) {
	e.mu.Lock()
	e.opts = append(e.opts, o)
	e.mu.Unlock()
	emit(protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: "s1"})
	return &silentSession{e: &silentEngine{closed: make(chan struct{})}}, nil
}

func TestManagerInstallsChatSkillsBeforeTheEngineStarts(t *testing.T) {
	plugin := filepath.Join(t.TempDir(), "agent-plugins", "syre")
	home := t.TempDir()
	eng := &skillsEngine{agent: "cursor"}
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.Engines = map[string]Engine{"cursor": eng}
		o.Accounts = staticResolver{}
		o.SkillPluginDir, o.SkillHome = plugin, home
	})
	cwd := t.TempDir()
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: "cursor", Cwd: cwd,
		Skills: []protocol.AgentSkill{{Name: "syre-scheduler", Content: testSkillV1}}})
	tm.Open(protocol.AgentChatOpen{ChatID: "c2", Agent: "cursor", Cwd: cwd})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "hi"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c2", TurnID: "t2", Text: "hi"})
	waitUntil(t, "both engines opened", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return len(eng.opts) == 2
	})
	eng.mu.Lock()
	defer eng.mu.Unlock()
	byChat := map[string]protocol.AgentChatOpen{}
	for _, o := range eng.opts {
		byChat[o.ChatID] = o
	}
	if byChat["c1"].SkillPluginDir != plugin || byChat["c2"].SkillPluginDir != "" {
		t.Fatalf("plugin dirs: c1=%q c2=%q", byChat["c1"].SkillPluginDir, byChat["c2"].SkillPluginDir)
	}
	for _, p := range []string{
		filepath.Join(plugin, "skills", "syre-scheduler", "SKILL.md"),
		filepath.Join(home, ".cursor", "skills", "syre-scheduler", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("not installed: %v", err)
		}
	}
}

// Each engine hands the plugin folder to its agent the way the agent loads skills.
func TestSkillPluginDirReachesEachAgent(t *testing.T) {
	plugin := t.TempDir()

	// claude: --plugin-dir.
	e, l := newTestClaude(t, fakeClaudeOpts{})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "claude"}, protocol.AgentChatOpen{Cwd: t.TempDir(), SkillPluginDir: plugin}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	rec.wait(t, isKind(protocol.EventSessionReady))
	if got := argValue(l.last().spec.Args, "--plugin-dir"); got != plugin {
		t.Errorf("claude --plugin-dir = %q (argv %v)", got, l.last().spec.Args)
	}

	// codex: skills/extraRoots/set on its app-server, before the thread starts.
	ce, f, _ := newTestCodex(t, true)
	openCodex(t, ce, protocol.AgentChatOpen{Cwd: t.TempDir(), SkillPluginDir: plugin})
	call := f.lastCall("skills/extraRoots/set")
	if call == nil {
		t.Fatal("codex: skills/extraRoots/set not called")
	}
	roots, _ := call["params"].(map[string]any)["extraRoots"].([]any)
	if len(roots) != 1 || roots[0] != filepath.Join(plugin, "skills") {
		t.Errorf("codex extraRoots = %v", call)
	}
	f.mu.Lock()
	order := slices.IndexFunc(f.calls, func(c map[string]any) bool { return c["method"] == "skills/extraRoots/set" }) <
		slices.IndexFunc(f.calls, func(c map[string]any) bool { return c["method"] == "thread/start" })
	f.mu.Unlock()
	if !order {
		t.Error("codex: extra skill root set after the thread started")
	}

	// copilot: --plugin-dir at launch.
	if got := strings.Join(copilotAdapter.argv(acpLaunch{PluginDir: plugin}), " "); got != "--acp --plugin-dir "+plugin {
		t.Errorf("copilot argv = %q", got)
	}
	// grok: _meta.pluginDirs on session/new.
	_, _, logPath := openFake(t, fakeOpts{agent: "grok", fixture: "grok"}, protocol.AgentChatOpen{SkillPluginDir: "/p/syre"})
	if log := readLog(t, logPath); !strings.Contains(log, `"pluginDirs":["/p/syre"]`) {
		t.Errorf("grok session/new lacks pluginDirs: %s", log)
	}
	// cursor, agy and muse read their user folders: no flag that their ACP mode ignores.
	for _, ad := range []*acpAdapter{cursorAdapter, agyAdapter, museAdapter} {
		if slices.Contains(ad.argv(acpLaunch{PluginDir: plugin}), "--plugin-dir") || ad.SkillsMeta {
			t.Errorf("%s gets the plugin folder per session", ad.Agent)
		}
	}
}
