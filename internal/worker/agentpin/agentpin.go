// Package agentpin holds the agent CLI pins in force on this machine (pushed by the hub
// with the machine's directives) and turns a pinned agent's own self-updater off in the
// sessions syred launches, so a pin holds its version deterministically instead of the
// CLI replacing itself (docs/design/agent-cli-updates.md).
package agentpin

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
)

// switches are each agent's documented way to turn its own self-updater off for one
// process. An agent missing here has none Syre trusts (agy and kiro have only
// undocumented strings in their binaries; pi has no self-updater).
type switches struct {
	// env turns the updater off without changing which version runs, so syred's own
	// probes (--version, --help) always carry it: a probe never starts an update.
	env map[string]string
	// pinnedEnv and pinnedArgs are added only while the agent is pinned. Args go before
	// the CLI's own (a subcommand comes after them).
	pinnedEnv  map[string]string
	pinnedArgs []string
}

var agentSwitches = map[protocol.AgentCLI]switches{
	// code.claude.com/docs/en/setup: DISABLE_AUTOUPDATER stops the background updater and
	// leaves `claude update` / `claude install` (syred's own) working.
	protocol.AgentCLIClaude: {env: map[string]string{"DISABLE_AUTOUPDATER": "1"}},
	// The launcher script (~/.local/bin/muse) skips its update when MUSE_NO_AUTO_UPDATE is
	// set, and runs the binary .muse-version names either way.
	protocol.AgentCLIMuse: {env: map[string]string{"MUSE_NO_AUTO_UPDATE": "1"}},
	// grok's bundled user guide (headless mode, "Update Check Suppression").
	protocol.AgentCLIGrok:     {env: map[string]string{"GROK_DISABLE_AUTOUPDATER": "1"}},
	protocol.AgentCLIOpenCode: {env: map[string]string{"OPENCODE_DISABLE_AUTOUPDATE": "1"}},
	// copilot --help: --no-auto-update stops the download, and it also makes copilot run
	// the version of its own binary instead of a newer one in its package cache. That
	// changes which version runs, so it applies only while pinned.
	protocol.AgentCLICopilot: {pinnedArgs: []string{"--no-auto-update"}},
	// codex reads check_for_update_on_startup from its config, and -c overrides any key.
	protocol.AgentCLICodex: {pinnedArgs: []string{"-c", "check_for_update_on_startup=false"}},
}

var (
	mu   sync.RWMutex
	pins protocol.AgentPins
)

// Set replaces the pins in force on this machine (nil: none).
func Set(p protocol.AgentPins) {
	mu.Lock()
	pins = maps.Clone(p)
	mu.Unlock()
}

// Hold pins agent locally at version until the hub's next push (which carries the same
// pin after a rollback): the restored version's health check and the next sessions run
// with the self-updater off at once.
func Hold(agent protocol.AgentCLI, version string) {
	mu.Lock()
	if pins == nil {
		pins = protocol.AgentPins{}
	}
	pins[agent] = version
	mu.Unlock()
}

// Pin is agent's pin on this machine: its version ("" holds the installed one) and
// whether it is pinned at all.
func Pin(agent string) (string, bool) {
	a, ok := protocol.ParseAgentCLI(agent)
	if !ok {
		return "", false
	}
	mu.RLock()
	defer mu.RUnlock()
	v, ok := pins[a]
	return v, ok
}

func switchesOf(agent string) (switches, bool) {
	a, ok := protocol.ParseAgentCLI(agent)
	if !ok {
		return switches{}, false
	}
	s, ok := agentSwitches[a]
	return s, ok
}

// LaunchEnv is the environment a session of agent gets on top of its own: the
// self-updater switches when the agent is pinned (nil otherwise).
func LaunchEnv(agent string) map[string]string {
	s, ok := switchesOf(agent)
	if !ok {
		return nil
	}
	if _, pinned := Pin(agent); !pinned {
		return nil
	}
	out := maps.Clone(s.env)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, s.pinnedEnv)
	if len(out) == 0 {
		return nil
	}
	return out
}

// LaunchArgs are the arguments a session of agent puts before its own while the agent is
// pinned (nil otherwise).
func LaunchArgs(agent string) []string {
	s, ok := switchesOf(agent)
	if !ok || len(s.pinnedArgs) == 0 {
		return nil
	}
	if _, pinned := Pin(agent); !pinned {
		return nil
	}
	return append([]string(nil), s.pinnedArgs...)
}

// ProbeEnv is the environment for syred's own runs of agent's CLI (version and health
// probes): the switches that never change which version runs, and, while pinned, the
// session's too, so a probe sees the version a session would run.
func ProbeEnv(agent string) map[string]string {
	s, ok := switchesOf(agent)
	if !ok {
		return nil
	}
	out := maps.Clone(s.env)
	if out == nil {
		out = map[string]string{}
	}
	if _, pinned := Pin(agent); pinned {
		maps.Copy(out, s.pinnedEnv)
	}
	return out
}

// WithLaunchEnv appends agent's LaunchEnv to env (KEY=VALUE pairs), replacing a key env
// already sets, so a value inherited from the daemon can't turn the updater back on.
func WithLaunchEnv(agent string, env []string) []string {
	add := LaunchEnv(agent)
	if len(add) == 0 {
		return env
	}
	out := make([]string, 0, len(env)+len(add))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := add[k]; !ok {
			out = append(out, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(add)) {
		out = append(out, k+"="+add[k])
	}
	return out
}
