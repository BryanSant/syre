package sshutil

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestParseTargetRejectsInjection(t *testing.T) {
	bad := []string{
		"",
		"-oProxyCommand=sh -c 'id>/tmp/pwn'",
		"-oProxyCommand=id",
		"-p",
		"host -oProxyCommand=id",
		"host\tother",
		"host\nother",
		"user@-oProxyCommand=id",
		"-user@host",
		"us er@host",
		"host;id",
		"host$(id)",
		"host`id`",
		"a@b@c",
		"host:0",
		"host:70000",
		"host:22x",
		"[::1",
		"[1.2.3.4]:22",
		"hóst",
	}
	for _, in := range bad {
		if _, err := ParseTarget(in); err == nil {
			t.Errorf("ParseTarget(%q) accepted an unsafe target", in)
		}
	}
}

func TestParseTargetAcceptsNormalShapes(t *testing.T) {
	cases := map[string]Target{
		"bocabox":               {Host: "bocabox"},
		"bsant@bocabox.local":   {User: "bsant", Host: "bocabox.local"},
		"daybreak-wsl:2222":     {Host: "daybreak-wsl", Port: "2222"},
		"me@10.0.0.5:22":        {User: "me", Host: "10.0.0.5", Port: "22"},
		"[fe80::1]:2200":        {Host: "fe80::1", Port: "2200"},
		"fe80::1":               {Host: "fe80::1"},
		"  starscream.example ": {Host: "starscream.example"},
	}
	for in, want := range cases {
		got, err := ParseTarget(in)
		if err != nil {
			t.Errorf("ParseTarget(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseTarget(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestSSHAndSCPArgvSeparateTargetWithDoubleDash(t *testing.T) {
	tgt := Target{User: "me", Host: "fe80::1", Port: "2200"}
	args := sshArgs(tgt, nil, "uname -s")
	i := slices.Index(args, "--")
	if i < 0 || args[i+1] != "me@fe80::1" || args[i+2] != "uname -s" || len(args) != i+3 {
		t.Fatalf("ssh argv must end with -- dest cmd: %q", args)
	}
	if !slices.Contains(args, "StrictHostKeyChecking=yes") || slices.Contains(args, "StrictHostKeyChecking=accept-new") {
		t.Fatalf("ssh must use strict host key checking: %q", args)
	}
	if j := slices.Index(args, "-p"); j < 0 || j > i || args[j+1] != "2200" {
		t.Fatalf("port option must precede --: %q", args)
	}

	sargs := scpArgs(tgt, nil, "dist/syred", "~/.local/bin/syred")
	k := slices.Index(sargs, "--")
	if k < 0 || sargs[k+1] != "dist/syred" || sargs[k+2] != "me@[fe80::1]:~/.local/bin/syred" {
		t.Fatalf("scp argv must end with -- src dest: %q", sargs)
	}
	if j := slices.Index(sargs, "-P"); j < 0 || j > k || sargs[j+1] != "2200" {
		t.Fatalf("scp port option must precede --: %q", sargs)
	}
	if j := slices.Index(sargs, "Compression=yes"); j < 1 || j > k || sargs[j-1] != "-o" {
		t.Fatalf("scp must compress the copy (SYR-ZJB0H): %q", sargs)
	}
	if slices.Contains(args, "Compression=yes") {
		t.Fatalf("plain ssh commands stay uncompressed: %q", args)
	}
}

func TestFingerprintSHA256(t *testing.T) {
	// `ssh-keygen -lf` prints this fingerprint for the ed25519 key blob below.
	const want = "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU"
	const blob = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	fp, err := FingerprintSHA256(blob)
	if err != nil {
		t.Fatal(err)
	}
	if fp != want {
		t.Fatalf("fingerprint = %q, want %q", fp, want)
	}
	if normalizeFingerprint(strings.TrimPrefix(fp, "SHA256:")+"=") != fp {
		t.Fatal("normalizeFingerprint must accept bare and padded forms")
	}
	if _, err := FingerprintSHA256("not base64!"); err == nil {
		t.Fatal("invalid blob must error")
	}
}

func TestClassifyHostKeyError(t *testing.T) {
	if classifyHostKeyError(errors.New("No ED25519 host key is known for box and you have requested strict checking.\nHost key verification failed.")) != hostKeyUnknown {
		t.Fatal("unknown key not detected")
	}
	if classifyHostKeyError(errors.New("@@@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @@@\nHost key verification failed.")) != hostKeyChanged {
		t.Fatal("changed key must be classified as changed, not unknown")
	}
	if classifyHostKeyError(errors.New("Connection refused")) != hostKeyOK {
		t.Fatal("unrelated errors are not host key problems")
	}
}

// fakeSSH records every invocation and simulates a remote host. A POSIX host runs the
// scripts with the real sh, in a home of its own, with a fake uname, sha256sum and
// syred (fakeSyredScript); a Windows host (windows set) answers each PowerShell step
// from windows.
type fakeSSH struct {
	mu        sync.Mutex
	calls     [][]string
	stdins    [][]byte
	knownKey  bool // host key already trusted
	hostBlob  string
	trustFile string // set when UserKnownHostsFile override is used

	// unreachable fails every ssh connection with this error.
	unreachable error
	// unameS and unameM are what uname prints (default Linux, x86_64).
	unameS, unameM string
	// syredAt is where the host's syred is.
	syredAt fakeSyredPlace
	// syred answers the fake syred by subcommand ("id", "install", "status",
	// "version" for --version, "install-hooks", "hub-key", "uninstall",
	// "start-detached"); "id" defaults to testWorkerID.
	syred map[string]fakeCmd
	// hash is what sha256sum prints for the found syred.
	hash string
	// windows answers a Windows host's steps.
	windows map[scriptStep]fakeCmd

	home, bin, log, answersDir string
}

// fakeSyredPlace is where a fake host has syred.
type fakeSyredPlace int

const (
	fakeSyredManaged fakeSyredPlace = iota // ~/.local/bin/syred
	fakeSyredOnPath                        // only on PATH
	fakeSyredMissing                       // none
)

// fakeCmd is a fake command's answer.
type fakeCmd struct {
	out  string
	code int
}

// fakeSyredScript logs its arguments (and a hub key's stdin) and answers from
// $FAKE_DIR/<subcommand>.out and .code.
const fakeSyredScript = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_LOG"
if [ "$1" = hub-key ]; then IFS= read -r k; printf 'stdin:%s\n' "$k" >> "$FAKE_LOG"; fi
k=$1
[ "$k" = --version ] && k=version
[ -f "$FAKE_DIR/$k.out" ] && cat "$FAKE_DIR/$k.out"
[ -f "$FAKE_DIR/$k.code" ] && exit "$(cat "$FAKE_DIR/$k.code")"
exit 0
`

// syredPath is the managed syred on the fake host.
func (f *fakeSSH) syredPath() string { return filepath.Join(f.home, ".local", "bin", "syred") }

// setup creates the fake POSIX host.
func (f *fakeSSH) setup(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	f.home, f.bin, f.log = filepath.Join(root, "home"), filepath.Join(root, "bin"), filepath.Join(root, "syred.log")
	answers := filepath.Join(root, "answers")
	for _, d := range []string{filepath.Join(f.home, ".local", "bin"), f.bin, answers} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	unameS, unameM := cmp.Or(f.unameS, "Linux"), cmp.Or(f.unameM, "x86_64")
	write(filepath.Join(f.bin, "uname"), "#!/bin/sh\ncase \"$1\" in -s) echo "+unameS+";; -m) echo "+unameM+";; esac\n", 0o755)
	write(filepath.Join(f.bin, "sha256sum"), "#!/bin/sh\n[ -n '"+f.hash+"' ] && echo '"+f.hash+"  '\"$2\"\nexit 0\n", 0o755)
	switch f.syredAt {
	case fakeSyredManaged:
		write(f.syredPath(), fakeSyredScript, 0o755)
	case fakeSyredOnPath:
		write(filepath.Join(f.bin, "syred"), fakeSyredScript, 0o755)
	case fakeSyredMissing:
	}
	syred := map[string]fakeCmd{"id": {out: testWorkerID + "\n"}}
	maps.Copy(syred, f.syred)
	for k, a := range syred {
		write(filepath.Join(answers, k+".out"), a.out, 0o644)
		write(filepath.Join(answers, k+".code"), strconv.Itoa(a.code), 0o644)
	}
	f.syred = syred
	f.answersDir = answers
}

func (f *fakeSSH) run(_ context.Context, name string, args []string, stdin []byte, onLine func(string)) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.stdins = append(f.stdins, stdin)
	switch name {
	case "ssh-keyscan":
		return "# box:22 SSH-2.0-OpenSSH\nbox ssh-ed25519 " + f.hostBlob + "\n", nil
	case "scp":
		// The copy lands as ~/.local/bin/syred.new: a fake syred, whatever was sent.
		if f.windows == nil {
			if err := os.WriteFile(f.syredPath()+".new", []byte(fakeSyredScript), 0o644); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	if slices.Contains(args, "-G") {
		return "user me\nhostname box\nport 22\n", nil
	}
	trusted := f.knownKey
	for _, a := range args {
		if strings.HasPrefix(a, "UserKnownHostsFile=") {
			f.trustFile = strings.Trim(strings.TrimPrefix(a, "UserKnownHostsFile="), `"`)
			if b, err := os.ReadFile(f.trustFile); err == nil && strings.Contains(string(b), f.hostBlob) {
				trusted = true
			}
		}
	}
	if !trusted {
		return "", errors.New("No ED25519 host key is known for box and you have requested strict checking.\nHost key verification failed.")
	}
	if f.unreachable != nil {
		return "", f.unreachable
	}
	out, err := f.remote(args[len(args)-1], stdin)
	if onLine != nil {
		for _, l := range strings.Split(out, "\n") {
			onLine(l)
		}
	}
	return out, err
}

// remote runs one remote command with its stdin.
func (f *fakeSSH) remote(cmd string, stdin []byte) (string, error) {
	if f.windows != nil {
		script, ok := decodeWindowsScript(stdin)
		if _, isPS := decodePS(cmd); !isPS || !ok {
			return "", errors.New("'sh' is not recognized as an internal or external command")
		}
		return psAnswers(script, f.windows), nil
	}
	if cmd != (posixShell{}).command() {
		return "", fmt.Errorf("unexpected remote command %q", cmd)
	}
	c := exec.Command("sh", "-s")
	c.Stdin = bytes.NewReader(stdin)
	c.Env = []string{"HOME=" + f.home, "PATH=" + f.bin + ":/usr/bin:/bin", "FAKE_LOG=" + f.log, "FAKE_DIR=" + f.answersDir}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return string(out), fmt.Errorf("%w: %s", err, stderr.String())
	}
	return string(out), nil
}

var psStepRe = regexp.MustCompile(`(if \(\()?Step '([a-z_]+)' \{`)

// psAnswers plays a PowerShell script of steps (psScript) against answers: each step
// prints its answer, a failed fatal step ends the script, and so does a find that
// reports syred missing.
func psAnswers(script string, answers map[scriptStep]fakeCmd) string {
	var b strings.Builder
	for _, m := range psStepRe.FindAllStringSubmatch(script, -1) {
		st := scriptStep(m[2])
		a := answers[st]
		fmt.Fprintf(&b, "\r\n%s%s\r\n%s\r\n%s%s %d\r\n", markerBegin, st, strings.TrimRight(a.out, "\r\n"), markerEnd, st, a.code)
		if (m[1] != "" && a.code != 0) || (st == stepFind && strings.HasPrefix(a.out, "missing:")) {
			break
		}
	}
	return b.String()
}

// syredCalls is every fake syred invocation's arguments (and "stdin:<line>" after a
// hub-key add), in order.
func (f *fakeSSH) syredCalls() []string {
	b, _ := os.ReadFile(f.log)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// sshConnections counts the ssh connections that ran a remote command.
func (f *fakeSSH) sshConnections() int {
	n := 0
	for _, c := range f.calls {
		if c[0] == "ssh" && !slices.Contains(c, "-G") {
			n++
		}
	}
	return n
}

const testWorkerID = "01890a5d-ac96-774b-bcce-b302099a8057"

func withFakeSSH(t *testing.T, f *fakeSSH) {
	t.Helper()
	if f.windows == nil {
		if runtime.GOOS == "windows" {
			t.Skip("the fake POSIX host runs sh")
		}
		f.setup(t)
	}
	prevRun, prevKH := run, userKnownHostsPath
	kh := filepath.Join(t.TempDir(), "known_hosts")
	run = f.run
	userKnownHostsPath = func() (string, error) { return kh, nil }
	t.Cleanup(func() { run, userKnownHostsPath = prevRun, prevKH })
}

const testHostBlob = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

const testHubPub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl syre-hub:hub1"

func testGrant() *HubKeyGrant { return &HubKeyGrant{HubID: "hub1", PublicKey: testHubPub} }

// The hub key reaches `syred hub-key add` over stdin, before the daemon is installed
// (without a controller URL or credential), and never appears in argv.
func TestBootstrapAllowsHubKeyOverStdin(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "me@box", HubKey: testGrant()})
	if !res.OK || res.SyredPath != f.syredPath() {
		t.Fatalf("bootstrap failed: %+v", res)
	}
	for _, c := range f.calls {
		for _, a := range c {
			if strings.Contains(a, "AAAAC3NzaC1lZDI1NTE5") {
				t.Fatalf("hub key in argv: %q", c)
			}
		}
		if c[0] == "ssh" && !slices.Contains(c, "--") {
			t.Fatalf("ssh invocation without --: %q", c)
		}
	}
	calls := f.syredCalls()
	key := slices.Index(calls, "hub-key add --hub hub1 --worker "+testWorkerID)
	inst := slices.Index(calls, "install --name box --host-group box")
	if key < 0 || inst < 0 || key > inst || calls[key+1] != "stdin:"+testHubPub {
		t.Fatalf("want hub-key add (the key on stdin) before install; calls %q", calls)
	}
	for _, c := range calls {
		if strings.Contains(c, "--controller") || strings.Contains(c, "--credential") {
			t.Fatalf("install must not get a controller URL or credential: %q", c)
		}
	}
}

// A bootstrap of a host that has syred takes two connections, one per script, and
// reports each stage as its step starts.
func TestBootstrapTakesTwoConnections(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob}
	withFakeSSH(t, f)
	var stages []string
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target: "me@box", HubKey: testGrant(),
		OnStage: func(stage, _, _ string) { stages = append(stages, stage) },
	})
	if !res.OK {
		t.Fatalf("bootstrap failed: %+v", res)
	}
	if n := f.sshConnections(); n != 2 {
		t.Fatalf("ssh connections = %d, want 2: %q", n, f.calls)
	}
	want := []string{"connecting", "installing_daemon", "installing_hooks", "authorizing_hub", "configuring_service", "ready"}
	if !slices.Equal(stages, want) {
		t.Fatalf("stages = %q, want %q", stages, want)
	}
	var recorded []string
	for _, st := range res.Stages {
		recorded = append(recorded, st.Stage+"="+string(st.Status))
	}
	if !slices.Equal(recorded, []string{"connecting=ok", "installing_daemon=ok", "installing_hooks=ok", "authorizing_hub=ok", "configuring_service=ok"}) {
		t.Fatalf("recorded stages = %q", recorded)
	}
}

func TestBootstrapRejectsInjectedTargetWithoutRunningSSH(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "-oProxyCommand=sh -c 'id'"})
	if res.OK || len(f.calls) != 0 {
		t.Fatalf("injected target must be rejected before exec: res=%+v calls=%q", res, f.calls)
	}
}

func TestBootstrapUnknownHostKeyRequiresConfirmation(t *testing.T) {
	f := &fakeSSH{knownKey: false, hostBlob: testHostBlob}
	withFakeSSH(t, f)
	fp, _ := FingerprintSHA256(testHostBlob)

	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "me@box", HubKey: testGrant()})
	if res.OK || !res.HostKeyConfirmationRequired || res.Stage != StageHostKeyConfirmation {
		t.Fatalf("expected host key confirmation, got %+v", res)
	}
	if len(res.HostKeys) != 1 || res.HostKeys[0].Fingerprint != fp || res.HostKeys[0].Type != "ssh-ed25519" {
		t.Fatalf("unexpected host keys %+v", res.HostKeys)
	}
	if !strings.Contains(res.Error, fp) {
		t.Fatalf("error should name the fingerprint: %q", res.Error)
	}

	// A wrong confirmation is refused.
	res = BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "me@box", AcceptHostKey: "SHA256:wrong"})
	if res.OK || !strings.Contains(res.Error, "does not match") {
		t.Fatalf("mismatched fingerprint must fail, got %+v", res)
	}

	// The confirmed fingerprint lets bootstrap proceed and is persisted.
	res = BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "me@box", AcceptHostKey: fp, HubKey: testGrant()})
	if !res.OK {
		t.Fatalf("confirmed bootstrap failed: %+v", res)
	}
	kh, _ := userKnownHostsPath()
	b, err := os.ReadFile(kh)
	if err != nil || !strings.Contains(string(b), "box ssh-ed25519 "+testHostBlob) {
		t.Fatalf("confirmed key not persisted to known_hosts: %q err=%v", b, err)
	}
	// Created 0600 like ssh's own; Windows has no mode bits (the file takes ~/.ssh's ACL).
	if info, _ := os.Stat(kh); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("known_hosts mode = %o", info.Mode().Perm())
	}
	if _, err := os.Stat(f.trustFile); !os.IsNotExist(err) {
		t.Fatal("temporary known_hosts must be cleaned up")
	}
}

func TestBootstrapChangedHostKeyIsFatal(t *testing.T) {
	prev := run
	t.Cleanup(func() { run = prev })
	var calls int
	run = func(context.Context, string, []string, []byte, func(string)) (string, error) {
		calls++
		return "", errors.New("@@@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @@@\nHost key verification failed.")
	}
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box", AcceptHostKey: "SHA256:anything"})
	if res.OK || !strings.Contains(res.Error, "CHANGED") || calls != 1 {
		t.Fatalf("changed host key must abort without keyscan: res=%+v calls=%d", res, calls)
	}
}

// scriptRun collects each step's output and exit code from the marker lines, telling
// onBegin as each starts; lines outside a step are ignored.
func TestScriptRunParsesSteps(t *testing.T) {
	var begun []scriptStep
	r := &scriptRun{onBegin: func(s scriptStep) { begun = append(begun, s) }}
	r.parse("noise\n\n@@syre:begin id\r\n" + testWorkerID + "\r\n\n@@syre:end id 0\n@@syre:begin install\nboom\n@@syre:end install 3\n@@syre:begin hooks\npartial")
	if !slices.Equal(begun, []scriptStep{stepID, stepInstall, stepHooks}) {
		t.Fatalf("begun = %q", begun)
	}
	if res, ok := r.step(stepID); !ok || res.code != 0 || strings.TrimSpace(res.out) != testWorkerID {
		t.Fatalf("id = %+v %v", res, ok)
	}
	if res, ok := r.step(stepInstall); !ok || res.code != 3 || res.failure() != "boom" {
		t.Fatalf("install = %+v %v", res, ok)
	}
	if _, ok := r.step(stepHooks); ok || r.ok(stepHooks) {
		t.Fatal("a step without its end marker did not finish")
	}
	if (stepResult{code: 2}).failure() != "exit status 2" {
		t.Fatal("an empty failure names its exit code")
	}
}
