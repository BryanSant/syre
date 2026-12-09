package sshutil

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
)

// BootstrapOptions controls 1-click SSH syred installation/startup on a remote host.
type BootstrapOptions struct {
	Target string // SSH alias or [user@]host[:port]
	// HubKey is the hub's own SSH key, allowed in the remote authorized_keys with a
	// forced command (`syred attach`) so the hub can attach to the daemon afterwards
	// (SYR-K1B60). The daemon is installed without a controller URL: it serves the hub
	// on its local socket and needs neither a machine credential nor the hub's address.
	HubKey     *HubKeyGrant
	Sandbox    bool
	EnableMock bool
	// AcceptHostKey is the SHA256 fingerprint ("SHA256:...") of the remote host key the
	// operator confirmed. It is only consulted when the host is not yet in known_hosts:
	// without it, an unknown host stops at the "host_key_confirmation" stage and the
	// result lists the offered keys. A changed host key is never accepted.
	AcceptHostKey string
	// HubVersion is the running hub's version (e.g. "0.6.0" or "dev"). When it is a
	// release version, bootstrap verifies the remote syred's version against it and
	// fetches that exact release from syre.dev if missing or mismatched.
	HubVersion string
	// CacheDir is where downloaded compressed release archives are cached on the hub
	// (e.g. <DataDir>/updates). Empty uses a temporary directory cleaned up after bootstrap.
	CacheDir string
	// ReleaseClient overrides the release client used to fetch syred (tests).
	ReleaseClient *release.Client
	// Logger receives debug/diagnostic details kept out of user-facing errors.
	Logger  *slog.Logger
	OnStage func(stage, label, detail string)
}

// HubKeyGrant is the hub key to allow: the hub's id (its authorized_keys marker) and
// its public key ("ssh-ed25519 AAAA...").
type HubKeyGrant struct {
	HubID     string
	PublicKey string
}

// BootstrapStage records one discrete step in the zero-touch SSH onboarding pipeline.
type BootstrapStage struct {
	Stage  string               `json:"stage"` // "connecting" | "host_key_confirmation" | "installing_daemon" | "installing_hooks" | "authorizing_hub" | "configuring_service" | "ready"
	Label  string               `json:"label"`
	Status protocol.StageStatus `json:"status"`
	Detail string               `json:"detail,omitempty"`
}

// StageHostKeyConfirmation is the stage reported when an unknown host key needs the
// operator's confirmation before bootstrap can continue.
const StageHostKeyConfirmation = "host_key_confirmation"

// BootstrapResult reports the outcome of an SSH worker bootstrap attempt.
type BootstrapResult struct {
	OK             bool             `json:"ok"`
	Target         string           `json:"target"`
	RemoteOS       string           `json:"remote_os,omitempty"`
	RemoteArch     string           `json:"remote_arch,omitempty"`
	Stage          string           `json:"stage,omitempty"`
	Stages         []BootstrapStage `json:"stages,omitempty"`
	HooksInstalled bool             `json:"hooks_installed,omitzero"`
	ServiceMode    string           `json:"service_mode,omitempty"` // "systemd" | "launchd" | "schtasks" | "nohup"
	Message        string           `json:"message,omitempty"`
	Error          string           `json:"error,omitempty"`
	// WorkerID is the remote daemon's identity (`syred id`): its workers.id. Name is
	// the --name it was installed with.
	WorkerID string `json:"worker_id,omitempty"`
	Name     string `json:"name,omitempty"`
	// SyredPath is the remote syred binary the service and the hub key run.
	SyredPath string `json:"syred_path,omitempty"`
	// StartDeferred is set when syred was installed on Windows but is not running yet:
	// the SSH session was not elevated, so `syred install` registered a logon task
	// (an S4U task needs an administrator), which only runs while the user is signed in.
	StartDeferred bool `json:"start_deferred,omitzero"`
	// HostKeyConfirmationRequired is set (with HostKeys) when the remote host key is
	// unknown. Re-submit with accept_host_key set to the confirmed fingerprint.
	HostKeyConfirmationRequired bool      `json:"host_key_confirmation_required,omitzero"`
	HostKeys                    []HostKey `json:"host_keys,omitempty"`
}

// session runs ssh/scp against one validated target with shared extra options.
type session struct {
	t         Target
	extraOpts []string
}

func (s *session) ssh(ctx context.Context, remoteCmd string, stdin []byte) (string, error) {
	return run(ctx, "ssh", sshArgs(s.t, s.extraOpts, remoteCmd), stdin)
}

func (s *session) scp(ctx context.Context, src, remotePath string) error {
	_, err := run(ctx, "scp", scpArgs(s.t, s.extraOpts, src, remotePath), nil)
	return err
}

// windowsStartWait is how long the bootstrap waits for syred to come up on Windows
// (`syred status --start --wait`) before reporting it starts at the next logon.
const windowsStartWait = 20 * time.Second

var uuidLine = regexp.MustCompile(`(?m)^\s*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\s*$`)

// BootstrapRemoteWorker connects over SSH, makes sure syred is on the remote host
// (copying a matching build from the controller when it is not), learns its worker id
// (`syred id`), installs agent hooks (`syred install-hooks`) and registers and
// starts the daemon with `syred install`: a systemd user unit on Linux, a LaunchAgent
// on macOS, a hidden logon task on Windows. It is idempotent, so the hub also uses it to
// restart a configured host whose daemon is down.
func BootstrapRemoteWorker(parentCtx context.Context, opts BootstrapOptions) BootstrapResult {
	t, err := ParseTarget(opts.Target)
	if err != nil {
		return BootstrapResult{OK: false, Target: strings.TrimSpace(opts.Target), Stage: "connecting", Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Minute)
	defer cancel()

	r := &bootstrapRun{ctx: ctx, opts: opts, t: t, target: t.String(), sess: &session{t: t}, name: t.Host}
	defer r.cleanup()
	for _, phase := range []func() *BootstrapResult{
		r.connect,          // Stage 1: connecting & detecting remote OS/arch (strict host key checking)
		r.installDaemon,    // Stage 2: installing daemon
		r.learnWorkerID,    // (still stage 2) the daemon's identity
		r.installHooks,     // Stage 3: agent hooks & skills
		r.authorizeHub,     // Stage 4: allow the hub key
		r.configureService, // Stage 5: register and start the daemon
	} {
		if stop := phase(); stop != nil {
			return *stop
		}
	}
	return r.ready()
}

// bootstrapRun is one BootstrapRemoteWorker call: the target and SSH session, the
// stages recorded so far, and what each phase learns for the next.
type bootstrapRun struct {
	ctx      context.Context
	opts     BootstrapOptions
	t        Target
	target   string
	sess     *session
	stages   []BootstrapStage
	cleanups []func()

	// Learned by connect.
	rOS, rArch string
	sh         remoteShell
	// Learned by installDaemon and learnWorkerID.
	exe      string
	managed  string
	name     string
	workerID string
	// Learned by installHooks and configureService.
	hooksInstalled bool
	serviceMode    string
	startDeferred  bool
}

// notify reports a stage starting to the caller's OnStage, if any.
func (r *bootstrapRun) notify(stage, label, detail string) {
	if r.opts.OnStage != nil {
		r.opts.OnStage(stage, label, detail)
	}
}

// ok records a stage that finished with status.
func (r *bootstrapRun) ok(stage, label string, status protocol.StageStatus, detail string) {
	r.stages = append(r.stages, BootstrapStage{Stage: stage, Label: label, Status: status, Detail: detail})
}

// fail records stage as failed with msg and returns the failed result, carrying the
// remote OS and arch once connect has learned them.
func (r *bootstrapRun) fail(stage, label, msg string) *BootstrapResult {
	r.stages = append(r.stages, BootstrapStage{Stage: stage, Label: label, Status: protocol.StageError, Detail: msg})
	return &BootstrapResult{
		OK:         false,
		Target:     r.target,
		RemoteOS:   r.rOS,
		RemoteArch: r.rArch,
		Stage:      stage,
		Stages:     r.stages,
		Error:      msg,
	}
}

// cleanup runs the registered cleanups, last registered first.
func (r *bootstrapRun) cleanup() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

const unameCmd = "uname -s && uname -m"

// connect checks the host key (asking for confirmation of an unknown one) and detects
// the remote OS and architecture, through uname or, on Windows, PowerShell.
func (r *bootstrapRun) connect() *BootstrapResult {
	r.notify("connecting", "Connecting", "Detecting remote OS and architecture over SSH")
	unameOut, err := r.sess.ssh(r.ctx, unameCmd, nil)
	switch classifyHostKeyError(err) {
	case hostKeyChanged:
		return r.fail("connecting", "Connecting",
			fmt.Sprintf("SSH host key for %s has CHANGED (possible man-in-the-middle). Refusing to continue; verify the host and fix ~/.ssh/known_hosts on the controller. ssh said: %v", r.target, err))
	case hostKeyUnknown:
		var stop *BootstrapResult
		if unameOut, stop, err = r.trustUnknownHostKey(); stop != nil {
			return stop
		}
	case hostKeyOK:
	}
	rOS, rArch, ok := parseUname(unameOut)
	if err != nil || !ok || isWindowsUname(rOS) {
		// No POSIX uname (Windows OpenSSH lands in PowerShell or cmd.exe), or a Git
		// Bash/MSYS uname on PATH: ask PowerShell instead.
		probe, perr := r.sess.ssh(r.ctx, encodePS(windowsProbeScript), nil)
		arch, wok := parseWindowsProbe(probe)
		switch {
		case perr == nil && wok:
			rOS, rArch = "windows", arch
		case err != nil:
			return r.fail("connecting", "Connecting", fmt.Sprintf("SSH connection failed: %v", err))
		default:
			return r.fail("connecting", "Connecting", "unable to detect remote OS/arch")
		}
	}
	r.rOS, r.rArch = rOS, rArch
	r.ok("connecting", "Connecting", protocol.StageOK, rOS+"/"+rArch)
	r.sh = posixShell{}
	if rOS == "windows" {
		r.sh = windowsShell{}
	}
	return nil
}

// trustUnknownHostKey handles a host whose key is not in known_hosts: without a
// confirmed fingerprint it stops at host_key_confirmation listing the offered keys;
// with one it trusts exactly that key for this run, records it in known_hosts, and
// re-runs uname.
func (r *bootstrapRun) trustUnknownHostKey() (string, *BootstrapResult, error) {
	keys, kerr := scanHostKeys(r.ctx, r.t)
	if kerr != nil {
		return "", r.fail("connecting", "Connecting", fmt.Sprintf("SSH host key for %s is unknown and could not be fetched: %v", r.target, kerr)), nil
	}
	if strings.TrimSpace(r.opts.AcceptHostKey) == "" {
		r.notify(StageHostKeyConfirmation, "Confirm host key", describeHostKeys(keys))
		r.stages = append(r.stages, BootstrapStage{Stage: StageHostKeyConfirmation, Label: "Confirm host key", Status: protocol.StageError, Detail: describeHostKeys(keys)})
		return "", &BootstrapResult{
			OK:                          false,
			Target:                      r.target,
			Stage:                       StageHostKeyConfirmation,
			Stages:                      r.stages,
			HostKeyConfirmationRequired: true,
			HostKeys:                    keys,
			Error: fmt.Sprintf("Unknown SSH host key for %s. Verify and confirm the fingerprint to continue: %s",
				r.target, describeHostKeys(keys)),
		}, nil
	}
	key, ok := matchHostKey(keys, r.opts.AcceptHostKey)
	if !ok {
		return "", r.fail(StageHostKeyConfirmation, "Confirm host key",
			fmt.Sprintf("the host key offered by %s (%s) does not match the confirmed fingerprint %s", r.target, describeHostKeys(keys), r.opts.AcceptHostKey)), nil
	}
	khPath, cleanup, terr := writeTempKnownHosts(key.knownHosts)
	if terr != nil {
		return "", r.fail("connecting", "Connecting", fmt.Sprintf("prepare known_hosts: %v", terr)), nil
	}
	r.cleanups = append(r.cleanups, cleanup)
	// Trust exactly the confirmed key for this run; StrictHostKeyChecking=yes still
	// rejects any other key the real connection presents.
	r.sess.extraOpts = []string{"-o", fmt.Sprintf("UserKnownHostsFile=%q", khPath)}
	unameOut, err := r.sess.ssh(r.ctx, unameCmd, nil)
	if classifyHostKeyError(err) == hostKeyOK {
		if perr := appendKnownHost(key.knownHosts); perr == nil {
			r.ok(StageHostKeyConfirmation, "Confirm host key", protocol.StageOK, "trusted "+key.Fingerprint)
		} else {
			r.ok(StageHostKeyConfirmation, "Confirm host key", protocol.StageOK, "trusted "+key.Fingerprint+" for this run (known_hosts not updated: "+perr.Error()+")")
		}
	}
	return unameOut, nil, err
}

// installDaemon finds syred on the remote host, refuses one attached to another hub,
// and copies a binary over when it is missing or out of date.
func (r *bootstrapRun) installDaemon() *BootstrapResult {
	r.notify("installing_daemon", "Installing daemon", "Checking Syre Daemon on target machine")
	findOut, err := r.sess.ssh(r.ctx, r.sh.findSyred(), nil)
	if err != nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("look for syred failed: %v", err))
	}
	exe, found, managed := parseFind(findOut)
	if exe == "" || managed == "" {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("unexpected reply looking for syred: %q", strings.TrimSpace(findOut)))
	}
	r.exe, r.managed = exe, managed

	if found {
		if stop := r.refuseOtherHub(); stop != nil {
			return stop
		}
	}
	localBin, copyReason, stop := r.binaryToCopy(found)
	if stop != nil {
		return stop
	}
	if copyReason == "" {
		r.ok("installing_daemon", "Installing daemon", protocol.StageOK, "already installed: "+r.exe)
		return nil
	}
	return r.copySyred(localBin, copyReason)
}

// refuseOtherHub refuses to overwrite, authorize or restart a daemon that is already
// attached to another hub: the operator can stop it over SSH (`syred stop`) or remove
// it from the other hub first.
func (r *bootstrapRun) refuseOtherHub() *BootstrapResult {
	if r.opts.HubKey == nil || r.opts.HubKey.HubID == "" {
		return nil
	}
	st, serr := r.sess.ssh(r.ctx, r.sh.syred(r.exe, []string{"status", "--name", r.t.Host}, false), nil)
	if serr != nil {
		return nil
	}
	if activeHub := attachedOtherHub(st, r.opts.HubKey.HubID); activeHub != "" {
		return r.fail("installing_daemon", "Installing daemon",
			fmt.Sprintf("%s (%s); stop syred on %s (`syred stop`) or remove it from that hub first",
				protocol.AttachInUseMarker, activeHub, r.target))
	}
	return nil
}

// binaryToCopy decides whether the remote syred needs replacing and, if so, returns
// the local binary to copy and the stage detail's prefix ("transferred " or
// "updated "). A missing syred is fetched or built; a release hub matches versions;
// a dev hub keeps a matching local build in sync by SHA-256.
func (r *bootstrapRun) binaryToCopy(found bool) (string, string, *BootstrapResult) {
	switch {
	case !found:
		bin, cl, aerr := acquireDaemonBinary(r.ctx, r.target, r.rOS, r.rArch, r.opts, r.notify)
		if aerr != nil {
			return "", "", r.fail("installing_daemon", "Installing daemon", aerr.Error())
		}
		r.cleanups = append(r.cleanups, cl)
		return bin, "transferred ", nil
	case release.Updatable(r.opts.HubVersion):
		verOut, verr := r.sess.ssh(r.ctx, r.sh.syred(r.exe, []string{"--version"}, false), nil)
		remoteVer := ""
		if verr == nil {
			remoteVer = parseSyredVersion(verOut)
		}
		if remoteVer == "" || release.Compare(remoteVer, r.opts.HubVersion) != 0 {
			bin, cl, aerr := acquireDaemonBinary(r.ctx, r.target, r.rOS, r.rArch, r.opts, r.notify)
			if aerr != nil {
				return "", "", r.fail("installing_daemon", "Installing daemon", aerr.Error())
			}
			r.cleanups = append(r.cleanups, cl)
			return bin, "updated ", nil
		}
	default:
		// Dev/unreleased hub: if a matching local build exists (and remote download
		// isn't forced), keep the remote syred in sync with it by SHA-256.
		if !forceRemoteSyred() {
			if lb := FindSyred(r.rOS, r.rArch); lb != "" {
				if want, err := release.FileSHA256(lb); err == nil {
					out, herr := r.sess.ssh(r.ctx, r.sh.fileHash(r.exe), nil)
					if got := parseHash(out); herr == nil && got != "" && got != want {
						return lb, "updated ", nil
					}
				}
			}
		}
	}
	return "", "", nil
}

// copySyred installs localBin as the managed remote syred and records the stage.
func (r *bootstrapRun) copySyred(localBin, copyReason string) *BootstrapResult {
	r.notify("installing_daemon", "Installing daemon", fmt.Sprintf("Copying Syre Daemon to %s", r.target))
	if _, err := r.sess.ssh(r.ctx, r.sh.prepareInstall(r.managed), nil); err != nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("create the syred directory failed: %v", err))
	}
	if err := r.sess.scp(r.ctx, localBin, r.sh.scpPath(r.managed)); err != nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("scp syred failed: %v", err))
	}
	if _, err := r.sess.ssh(r.ctx, r.sh.finishCopy(r.managed), nil); err != nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("install the copied syred failed: %v", err))
	}
	r.exe = r.managed
	r.ok("installing_daemon", "Installing daemon", protocol.StageOK, copyReason+r.exe)
	return nil
}

// runFlags are the flags naming the daemon: `run --name <host>` uses the same.
func (r *bootstrapRun) runFlags() []string {
	return []string{"--name", r.name, "--host-group", r.name}
}

// learnWorkerID asks syred for the daemon's identity before it starts (so the two can
// never race to create it).
func (r *bootstrapRun) learnWorkerID() *BootstrapResult {
	idOut, err := r.sess.ssh(r.ctx, r.sh.syred(r.exe, append([]string{"id"}, r.runFlags()...), false), nil)
	if err != nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("syred id failed (is the remote syred too old?): %v", err))
	}
	m := uuidLine.FindStringSubmatch(idOut)
	if m == nil {
		return r.fail("installing_daemon", "Installing daemon", fmt.Sprintf("syred id printed no worker id: %q", strings.TrimSpace(idOut)))
	}
	r.workerID = strings.ToLower(m[1])
	return nil
}

// installHooks installs the agent hooks and skills (`syred install-hooks`); a failure
// skips the stage rather than failing the bootstrap.
func (r *bootstrapRun) installHooks() *BootstrapResult {
	r.notify("installing_hooks", "Installing hooks", "Installing Claude/Antigravity/Codex telemetry hooks")
	if _, hErr := r.sess.ssh(r.ctx, r.sh.syred(r.exe, []string{"install-hooks"}, false), nil); hErr == nil {
		r.hooksInstalled = true
		r.ok("installing_hooks", "Installing hooks", protocol.StageOK, "agent hooks active")
	} else {
		r.ok("installing_hooks", "Installing hooks", protocol.StageSkipped, hErr.Error())
	}
	return nil
}

// authorizeHub allows the hub key (forced command `syred attach`), so the hub can
// attach to the daemon over SSH with its own key from now on.
func (r *bootstrapRun) authorizeHub() *BootstrapResult {
	if r.opts.HubKey == nil {
		return nil
	}
	r.notify("authorizing_hub", "Authorizing the hub", "Allowing the hub's SSH key to attach to syred")
	args := []string{"hub-key", "add", "--hub", r.opts.HubKey.HubID, "--worker", r.workerID}
	out, err := r.sess.ssh(r.ctx, r.sh.syred(r.exe, args, true), []byte(r.opts.HubKey.PublicKey+"\n"))
	if err != nil {
		return r.fail("authorizing_hub", "Authorizing the hub", fmt.Sprintf("allow the hub key failed: %v", err))
	}
	r.ok("authorizing_hub", "Authorizing the hub", protocol.StageOK, strings.TrimSpace(out))
	return nil
}

// configureService registers and starts the daemon (`syred install`), serving the hub
// on its local socket (no controller URL, no credential), falling back to nohup where
// there is no systemd user manager.
func (r *bootstrapRun) configureService() *BootstrapResult {
	r.notify("configuring_service", "Starting syred", "Registering syred to start automatically and starting it")
	installArgs := append([]string{"install"}, r.runFlags()...)
	if r.opts.Sandbox {
		installArgs = append(installArgs, "--sandbox")
	}
	if r.opts.EnableMock {
		installArgs = append(installArgs, "--enable-mock-driver")
	}
	r.serviceMode = map[string]string{"linux": "systemd", "darwin": "launchd", "windows": "schtasks"}[r.rOS]
	if _, err := r.sess.ssh(r.ctx, r.sh.syred(r.exe, installArgs, false), nil); err != nil {
		if r.rOS == "windows" || !install.NoUserManager(err) {
			return r.fail("configuring_service", "Starting syred", fmt.Sprintf("syred install failed: %v", err))
		}
		if stop := r.startNohup(); stop != nil {
			return stop
		}
	}
	if r.rOS == "windows" {
		// An administrator's (elevated) SSH session registers an S4U task, which /Run starts
		// with nobody signed in; anyone else gets a logon task (InteractiveToken), which only
		// runs while the user is signed in. The first /Run can be ignored (the previous
		// version still exiting): start it now and wait for the daemon itself (its local
		// socket) before calling it deferred.
		args := []string{"status", "--name", r.name, "--start", "--wait", windowsStartWait.String()}
		if st, err := r.sess.ssh(r.ctx, r.sh.syred(r.exe, args, false), nil); err == nil && notRunning(st) {
			r.startDeferred = true
		}
	}
	detail := "started via " + r.serviceMode
	if r.rOS == "windows" && !r.startDeferred {
		detail = "running (started via schtasks)"
	}
	if r.startDeferred {
		detail = "installed as a logon task (the SSH user is not an administrator); starts at the next Windows login of this user"
	}
	r.ok("configuring_service", "Starting syred", protocol.StageOK, detail)
	return nil
}

// startNohup runs syred under nohup where there is no systemd user manager
// (container, WSL without systemd), from a config written over stdin. The hub
// restarts it the same way. (install failed before writing anything: on a home
// shared with the container's host, the config and unit names belong to the host's
// own syred.)
func (r *bootstrapRun) startNohup() *BootstrapResult {
	base := install.NohupBase(r.name)
	cfg, merr := install.NohupConfig{
		Name: r.name, HostGroup: r.name,
		Sandbox: r.opts.Sandbox, EnableMockDriver: r.opts.EnableMock,
	}.Marshal()
	if merr != nil {
		return r.fail("configuring_service", "Starting syred", fmt.Sprintf("render worker config: %v", merr))
	}
	if _, err := r.sess.ssh(r.ctx, install.WriteNohupConfigCmd(base), cfg); err != nil {
		return r.fail("configuring_service", "Starting syred", fmt.Sprintf("write ~/.syre/%s.toml failed: %v", base, err))
	}
	if _, err := r.sess.ssh(r.ctx, install.NohupStartCmd(r.exe, base), nil); err != nil {
		return r.fail("configuring_service", "Starting syred", fmt.Sprintf("start syred failed: %v", err))
	}
	r.serviceMode = "nohup"
	return nil
}

// ready reports the finished bootstrap.
func (r *bootstrapRun) ready() BootstrapResult {
	msg := fmt.Sprintf("Connected %s (%s/%s, %s, hooks=%t)", r.target, r.rOS, r.rArch, r.serviceMode, r.hooksInstalled)
	if r.startDeferred {
		msg = fmt.Sprintf("Installed syred on %s; it will start at the next Windows login of the SSH user (a logon task: no one is signed in now). %s", r.target, install.HeadlessHint)
		r.notify("ready", "Installed", msg)
	} else {
		r.notify("ready", "Ready", fmt.Sprintf("syred started on %s (%s/%s)", r.target, r.rOS, r.rArch))
	}
	return BootstrapResult{
		OK:             true,
		Target:         r.target,
		RemoteOS:       r.rOS,
		RemoteArch:     r.rArch,
		Stage:          "ready",
		Stages:         r.stages,
		HooksInstalled: r.hooksInstalled,
		ServiceMode:    r.serviceMode,
		Message:        msg,
		WorkerID:       r.workerID,
		Name:           r.name,
		SyredPath:      r.exe,
		StartDeferred:  r.startDeferred,
	}
}

// parseUname parses `uname -s && uname -m`.
func parseUname(out string) (osName, arch string, ok bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return "", "", false
	}
	return strings.ToLower(strings.TrimSpace(lines[0])), normalizeArch(strings.ToLower(strings.TrimSpace(lines[1]))), true
}

// isWindowsUname reports a Git Bash / MSYS / Cygwin uname, i.e. a Windows host.
func isWindowsUname(osName string) bool {
	for _, p := range []string{"mingw", "msys", "cygwin", "windows"} {
		if strings.HasPrefix(osName, p) {
			return true
		}
	}
	return false
}

// parseFind parses findSyred's reply: "found:<path>" or "missing:<path>", and
// "managed:<path>", where the hub installs its own copy.
func parseFind(out string) (path string, found bool, managed string) {
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		l = strings.TrimSpace(l)
		if p, ok := strings.CutPrefix(l, "found:"); ok && p != "" && path == "" {
			path, found = p, true
		}
		if p, ok := strings.CutPrefix(l, "missing:"); ok && p != "" && path == "" {
			path = p
		}
		if p, ok := strings.CutPrefix(l, "managed:"); ok && p != "" {
			managed = p
		}
	}
	return path, found, managed
}

// parseHash returns the first SHA-256 hex digest in a hash command's output, lower case.
func parseHash(out string) string {
	for _, f := range strings.Fields(out) {
		if len(f) == 64 && strings.Trim(strings.ToLower(f), "0123456789abcdef") == "" {
			return strings.ToLower(f)
		}
	}
	return ""
}

// notRunning reports `syred status` output saying the daemon is not running.
func notRunning(status string) bool {
	for _, l := range strings.Split(strings.ReplaceAll(status, "\r", ""), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "Running" {
			return strings.HasPrefix(strings.TrimSpace(v), "no")
		}
	}
	return false
}

// attachedOtherHub reports the hub id from `syred status` output when the daemon is
// currently connected to a hub other than myHubID ("" otherwise).
func attachedOtherHub(status, myHubID string) string {
	var link, hub string
	for _, l := range strings.Split(strings.ReplaceAll(status, "\r", ""), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Link":
			link = strings.TrimSpace(v)
		case "Hub":
			hub = strings.TrimSpace(v)
		}
	}
	if link == "connected" && hub != "" && hub != myHubID {
		return hub
	}
	return ""
}

func normalizeArch(raw string) string {
	switch raw {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return raw
	}
}

// syredFileName is the cross-built binary name `make build-all` writes to dist/.
func syredFileName(targetOS, targetArch string) string {
	name := fmt.Sprintf("syred-%s-%s", targetOS, targetArch)
	if targetOS == "windows" {
		name += ".exe"
	}
	return name
}

// FindSyred returns the absolute path of a syred binary for targetOS/targetArch
// on the controller machine, or "". It looks next to the running syre executable,
// then in dist/ and bin/ of the working directory, and, for this machine's own
// platform, on PATH.
// SyredPathEnv names the syred binary the hub uses, instead of looking for one.
const SyredPathEnv = "SYRE_SYRED_PATH"

func FindSyred(targetOS, targetArch string) string {
	if p, ok := os.LookupEnv(SyredPathEnv); ok {
		// Set: this syred only (tests set a path that does not exist, so a hub they start
		// never installs or restarts the developer's real syred).
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
		return ""
	}
	cross := syredFileName(targetOS, targetArch)
	native := targetOS == runtime.GOOS && targetArch == runtime.GOARCH
	plain := "syred"
	if targetOS == "windows" {
		plain += ".exe"
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		dir := filepath.Dir(exe)
		if native {
			candidates = append(candidates, filepath.Join(dir, plain))
		}
		candidates = append(candidates, filepath.Join(dir, cross))
	}
	candidates = append(candidates, filepath.Join("dist", cross))
	if native {
		candidates = append(candidates, filepath.Join("bin", plain))
		if p, err := exec.LookPath(plain); err == nil {
			candidates = append(candidates, p)
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	return ""
}
