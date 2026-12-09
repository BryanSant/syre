package worker

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

// agentInstallTimeout bounds one install (an installer downloads a release; npm may
// fetch a large dependency tree).
const agentInstallTimeout = 10 * time.Minute

// lookInstallTool finds a tool an install runs (npm). Replaced in unit tests.
var lookInstallTool = drivers.FindBinary

// refreshShellPATH re-reads the login shell's (on Windows the registry's) PATH, which an
// installer may just have extended. Replaced in unit tests.
var refreshShellPATH = func(ctx context.Context) { shellenv.Default().Refresh(ctx) }

// agentInstallCommand is how agent's CLI is installed on this machine: its official
// installer, else its npm package when npm is on PATH (pi always takes npm). The reason
// is non-empty when Syre can't install it here, and says what to do instead.
func agentInstallCommand(agent protocol.AgentCLI) (AgentCommand, protocol.AgentUpdateMethod, string) {
	spec, ok := agentUpdateSpecs[agent]
	if !ok {
		return AgentCommand{}, "", "Syre does not install " + string(agent)
	}
	viaNPM := func() (AgentCommand, bool) {
		if len(spec.packages) == 0 {
			return AgentCommand{}, false
		}
		npm, ok := lookInstallTool("npm")
		if !ok {
			return AgentCommand{}, false
		}
		args := slices.Concat([]string{"install", "-g"}, spec.npmInstallFlags, []string{spec.packages[0] + "@latest"})
		return AgentCommand{Binary: npm, Args: args}, true
	}
	if !spec.installFromNPM {
		if cmd, ok := spec.installer.command(""); ok {
			return cmd, protocol.AgentUpdateInstaller, ""
		}
	}
	if cmd, ok := viaNPM(); ok {
		return cmd, protocol.AgentUpdateNPM, ""
	}
	return AgentCommand{}, "", agentInstallUnsupported(agent, spec)
}

// agentInstallUnsupported says why agent can't be installed here and what would let it.
func agentInstallUnsupported(agent protocol.AgentCLI, spec agentUpdateSpec) string {
	hasInstaller := spec.installer.unix != ""
	if runtime.GOOS == "windows" {
		hasInstaller = spec.installer.windows != ""
	}
	switch {
	case hasInstaller && !spec.installFromNPM && runtime.GOOS == "windows":
		return fmt.Sprintf("%s's installer needs PowerShell, which is not on PATH", agent)
	case hasInstaller && !spec.installFromNPM:
		return fmt.Sprintf("%s's installer needs curl and bash, which are not both on PATH", agent)
	case len(spec.packages) > 0:
		return fmt.Sprintf("%s installs from npm (%s), and npm is not on PATH: install Node.js first", agent, spec.packages[0])
	case runtime.GOOS == "windows":
		return fmt.Sprintf("%s has no Windows installer: install it in WSL", agent)
	}
	return fmt.Sprintf("%s has no installer Syre can run on %s", agent, runtime.GOOS)
}

func (d *Daemon) handleAgentInstallMessage(env protocol.Envelope) bool {
	if env.Type != protocol.MsgWorkerAgentInstall {
		return false
	}
	req, err := protocol.DecodePayload[protocol.WorkerAgentInstall](env)
	if err != nil || req.Agent == "" {
		return true
	}
	go d.runAgentInstall(req)
	return true
}

// runAgentInstall installs agent's CLI when it isn't installed, then tells the hub the
// machine's agents. An installed CLI is never installed again (updates do that).
func (d *Daemon) runAgentInstall(req protocol.WorkerAgentInstall) {
	a := req.Agent
	agent := string(a)
	send := func(st protocol.WorkerAgentInstallStatus) {
		st.Agent = a
		d.sendJSON(protocol.MsgWorkerAgentInstallStatus, st)
	}
	if !a.Valid() {
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallUnsupported, Error: "Syre does not install " + agent})
		return
	}
	// A daemon that runs no agent CLI of the host (tests, the e2e suite) installs none.
	if agentDiscoveryDisabled() {
		send(protocol.WorkerAgentInstallStatus{
			State: protocol.AgentInstallUnsupported,
			Error: DisableAgentDiscoveryEnv + " is set: this machine runs no agent CLI of its own",
		})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentInstallTimeout)
	defer cancel()
	if bin, ok := findAgentBinary(agent); ok {
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallPresent, Version: agentVersion(ctx, a, bin)})
		d.agentsChanged()
		return
	}
	cmd, method, reason := agentInstallCommand(a)
	if reason != "" {
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallUnsupported, Error: reason})
		return
	}
	// One install or update of an agent at a time.
	if !d.agentUpd.beginUpdate(agent) {
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallFailed, Method: method, Error: "an install or update of " + agent + " is already running"})
		return
	}
	defer d.agentUpd.endUpdate(agent)

	send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallInstalling, Method: method})
	out, runErr := runAgentUpgradeCmd(ctx, cmd)
	refreshShellPATH(ctx)
	bin, ok := findAgentBinary(agent)
	if !ok {
		why := "the installer finished, but " + agent + " is not on PATH"
		if runErr != nil {
			why = "the installer failed: " + runErr.Error()
		}
		d.logger.Warn("agent CLI install failed", "agent", agent, "method", method, "err", why)
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallFailed, Method: method, Error: why + ": " + textutil.TruncateBytes(strings.TrimSpace(string(out)), 300)})
		return
	}
	ver, err := agentHealth(ctx, a, bin)
	if err != nil {
		send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallFailed, Method: method, Error: "installed, but " + err.Error()})
		return
	}
	d.logger.Info("agent CLI installed", "agent", agent, "method", method, "version", ver, "bin", bin)
	send(protocol.WorkerAgentInstallStatus{State: protocol.AgentInstallInstalled, Version: ver, Method: method})
	d.agentsChanged()
}

// agentsChanged re-checks this machine's agents after one was installed: the
// subscriptions it keeps find their CLI, capabilities are probed again, and the hub gets
// the new lists and facts.
func (d *Daemon) agentsChanged() {
	if d.accounts != nil {
		d.accounts.Load()
	}
	if d.caps != nil {
		d.caps.Invalidate("")
		d.requestCapabilities()
	}
	if d.registry != nil && d.hubConnected() {
		d.sendJSON(protocol.MsgWorkerAgents, protocol.WorkerAgents{Agents: d.advertisedAgents()})
	}
	d.refreshFactsSoon()
}
