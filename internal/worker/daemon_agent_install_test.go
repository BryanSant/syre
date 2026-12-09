package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// installStatuses drains the agent install statuses the daemon sent.
func (f *fakeAgentUpdate) installStatuses() []protocol.WorkerAgentInstallStatus {
	f.t.Helper()
	var out []protocol.WorkerAgentInstallStatus
	for {
		msg, ok := f.d.queues.popControl()
		if !ok {
			return out
		}
		var env protocol.Envelope
		if err := json.Unmarshal(msg.data, &env); err != nil {
			f.t.Fatal(err)
		}
		if env.Type != protocol.MsgWorkerAgentInstallStatus {
			continue
		}
		st, err := protocol.DecodePayload[protocol.WorkerAgentInstallStatus](env)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, st)
	}
}

func installStates(sts []protocol.WorkerAgentInstallStatus) []protocol.AgentInstallState {
	out := make([]protocol.AgentInstallState, len(sts))
	for i, s := range sts {
		out[i] = s.State
	}
	return out
}

// newFakeAgentInstall is the update harness with npm and the PATH refresh stubbed too.
func newFakeAgentInstall(t *testing.T, npm bool) *fakeAgentUpdate {
	t.Helper()
	f := newFakeAgentUpdate(t)
	oldTool, oldRefresh := lookInstallTool, refreshShellPATH
	t.Cleanup(func() { lookInstallTool, refreshShellPATH = oldTool, oldRefresh })
	lookInstallTool = func(name string) (string, bool) {
		if name == "npm" && npm {
			return "/usr/bin/npm", true
		}
		return "", false
	}
	refreshShellPATH = func(context.Context) {}
	return f
}

// An installer that puts the CLI on PATH installs it; the version comes from the CLI.
func TestAgentInstallRunsTheInstaller(t *testing.T) {
	f := newFakeAgentInstall(t, false)
	f.upgrade = func(AgentCommand) error {
		f.write(f.path(".local", "bin", "claude"), "2.1.0")
		f.bin = f.path(".local", "bin", "claude")
		return nil
	}
	f.d.runAgentInstall(protocol.WorkerAgentInstall{Agent: protocol.AgentCLIClaude})
	sts := f.installStatuses()
	if got := installStates(sts); !slices.Equal(got, []protocol.AgentInstallState{protocol.AgentInstallInstalling, protocol.AgentInstallInstalled}) {
		t.Fatalf("states %v (%+v)", got, sts)
	}
	last := sts[len(sts)-1]
	if last.Version != "2.1.0" || last.Method != protocol.AgentUpdateInstaller {
		t.Fatalf("installed %+v", last)
	}
	if len(f.cmds) != 1 || !strings.Contains(strings.Join(f.cmds[0].Args, " "), "claude.ai/install") {
		t.Fatalf("ran %+v, want claude's installer", f.cmds)
	}
}

// An installed CLI is never installed again.
func TestAgentInstallLeavesAnInstalledCLI(t *testing.T) {
	f := newFakeAgentInstall(t, true)
	f.write(f.path(".local", "bin", "codex"), "0.50.0")
	f.bin = f.path(".local", "bin", "codex")
	f.d.runAgentInstall(protocol.WorkerAgentInstall{Agent: protocol.AgentCLICodex})
	sts := f.installStatuses()
	if len(sts) != 1 || sts[0].State != protocol.AgentInstallPresent || sts[0].Version != "0.50.0" {
		t.Fatalf("statuses %+v", sts)
	}
	if len(f.cmds) != 0 {
		t.Fatalf("ran %+v", f.cmds)
	}
}

// An installer that leaves no CLI on PATH failed, with its output.
func TestAgentInstallFailsWhenTheCLIIsNotFound(t *testing.T) {
	f := newFakeAgentInstall(t, false)
	f.upgrade = func(AgentCommand) error { return errors.New("exit status 1") }
	f.d.runAgentInstall(protocol.WorkerAgentInstall{Agent: protocol.AgentCLIClaude})
	sts := f.installStatuses()
	last := sts[len(sts)-1]
	if last.State != protocol.AgentInstallFailed || !strings.Contains(last.Error, "installer failed") {
		t.Fatalf("statuses %+v", sts)
	}
}

// pi installs from npm, without its scripts; with no npm it says to install Node.js.
func TestAgentInstallPiFromNPM(t *testing.T) {
	newFakeAgentInstall(t, true)
	cmd, method, reason := agentInstallCommand(protocol.AgentCLIPi)
	if reason != "" || method != protocol.AgentUpdateNPM {
		t.Fatalf("%v %q", method, reason)
	}
	if want := []string{"install", "-g", "--ignore-scripts", "@earendil-works/pi-coding-agent@latest"}; !slices.Equal(cmd.Args, want) {
		t.Fatalf("args %v, want %v", cmd.Args, want)
	}
	lookInstallTool = func(string) (string, bool) { return "", false }
	if _, _, reason := agentInstallCommand(protocol.AgentCLIPi); !strings.Contains(reason, "Node.js") {
		t.Fatalf("reason %q", reason)
	}
}

// Where an agent has no installer for the OS, it is not installed there, and says why.
func TestAgentInstallUnsupportedHere(t *testing.T) {
	f := newFakeAgentInstall(t, false)
	if runtime.GOOS != "windows" {
		t.Skip("kiro and muse install on this OS")
	}
	for _, a := range []protocol.AgentCLI{protocol.AgentCLIKiro, protocol.AgentCLIMuse} {
		f.d.runAgentInstall(protocol.WorkerAgentInstall{Agent: a})
		sts := f.installStatuses()
		if len(sts) != 1 || sts[0].State != protocol.AgentInstallUnsupported || !strings.Contains(sts[0].Error, "WSL") {
			t.Fatalf("%s: %+v", a, sts)
		}
	}
	if len(f.cmds) != 0 {
		t.Fatalf("ran %+v", f.cmds)
	}
}

// A test daemon (no agent discovery) installs nothing.
func TestAgentInstallRefusedWithoutDiscovery(t *testing.T) {
	f := newFakeAgentInstall(t, true)
	t.Setenv(DisableAgentDiscoveryEnv, "1")
	f.d.runAgentInstall(protocol.WorkerAgentInstall{Agent: protocol.AgentCLIClaude})
	if sts := f.installStatuses(); len(sts) != 1 || sts[0].State != protocol.AgentInstallUnsupported || len(f.cmds) != 0 {
		t.Fatalf("%+v %+v", sts, f.cmds)
	}
}
