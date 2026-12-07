package controller

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/stage"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// The test binary plays three parts besides the tests:
//
//   - ssh (fakeSSHDEnv, run through an `ssh` shim first on PATH): it authenticates the
//     -i key against $HOME/.ssh/authorized_keys the way sshd would and runs that line's
//     forced command with SSH_ORIGINAL_COMMAND set, or refuses like a closed port
//     (fakeSSHDRefuseEnv) or a missing key;
//   - syred receive: the forced command of a peer line names the daemon's executable,
//     which in these tests is this binary.
const (
	fakeSSHDEnv       = "SYRE_TEST_FAKE_SSHD"
	fakeSSHDRefuseEnv = "SYRE_TEST_FAKE_SSHD_REFUSE"
)

func transferTestMain() (int, bool) {
	if os.Getenv(fakeSSHDEnv) != "" {
		return fakeSSHD(os.Args[1:]), true
	}
	if len(os.Args) > 1 && os.Args[1] == "receive" {
		o := worker.ReceiveOptions{}
		for _, a := range os.Args[2:] {
			if v, ok := strings.CutPrefix(a, "--from="); ok {
				o.From = v
			}
			if v, ok := strings.CutPrefix(a, "--state-dir="); ok {
				o.StateDir = v
			}
		}
		o.StateDir = worker.ReceiveStateDir(o.StateDir)
		_, o.Forced = os.LookupEnv("SSH_ORIGINAL_COMMAND")
		if err := worker.RunReceive(context.Background(), o, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "receive:", err)
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func fakeSSHD(args []string) int {
	var key, dest string
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-i" && i+1 < len(args):
			key = args[i+1]
			i++
		case args[i] == "--":
			if i+1 < len(args) {
				dest, rest = args[i+1], args[i+2:]
			}
			i = len(args)
		}
	}
	if os.Getenv(fakeSSHDRefuseEnv) != "" {
		fmt.Fprintf(os.Stderr, "ssh: connect to host %s port 22: Connection refused\n", dest)
		return 255
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Warning: Identity file not accessible")
		return 255
	}
	blob := strings.Fields(string(pub))[1]
	home, _ := os.UserHomeDir()
	ak, _ := os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys"))
	for _, line := range strings.Split(string(ak), "\n") {
		if !strings.Contains(line, " "+blob+" ") {
			continue
		}
		cmdText, ok := forcedCommand(line)
		if !ok {
			break
		}
		cmd := exec.Command("sh", "-c", cmdText)
		cmd.Env = append(os.Environ(), "SSH_ORIGINAL_COMMAND="+strings.Join(rest, " "))
		cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, fakeSSHDEnv+"=") })
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode()
			}
			return 255
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "%s: Permission denied (publickey).\n", dest)
	return 255
}

// forcedCommand is the command="..." option of an authorized_keys line.
func forcedCommand(line string) (string, bool) {
	_, after, ok := strings.Cut(line, `command="`)
	if !ok {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(after); i++ {
		switch {
		case after[i] == '\\' && i+1 < len(after) && after[i+1] == '"':
			b.WriteByte('"')
			i++
		case after[i] == '"':
			return b.String(), true
		default:
			b.WriteByte(after[i])
		}
	}
	return "", false
}

func TestSelectPaths(t *testing.T) {
	t.Parallel()
	bundle, wt := protocol.TransferKindBundle, protocol.TransferKindWorktree
	R, D, L := protocol.TransferPathRemote, protocol.TransferPathDirect, protocol.TransferPathRelay
	cases := []struct {
		name string
		in   pathInput
		want []string
	}{
		{"direct then relay by default even with shared remote", pathInput{kind: bundle, remoteURL: "github.com/o/r", receiverCheckout: "/b/r", directTarget: "b"}, []string{D, L}},
		{"shared remote only when explicitly opted in", pathInput{kind: bundle, remoteURL: "github.com/o/r", receiverCheckout: "/b/r", directTarget: "b", allowed: []string{R}}, []string{R}},
		{"direct, relay, then opted-in remote", pathInput{kind: bundle, remoteURL: "github.com/o/r", receiverCheckout: "/b/r", directTarget: "b", allowed: []string{D, L, R}}, []string{D, L, R}},
		{"same-host guest skips direct and uses local relay", pathInput{kind: bundle, directTarget: "b", sameHostGuest: true}, []string{L}},
		{"no checkout on the receiver", pathInput{kind: bundle, remoteURL: "github.com/o/r", directTarget: "b"}, []string{D, L}},
		{"no remote", pathInput{kind: bundle, receiverCheckout: "/b/r", directTarget: "b"}, []string{D, L}},
		{"a worktree never uses the remote", pathInput{kind: wt, remoteURL: "github.com/o/r", receiverCheckout: "/b/r", directTarget: "b", allowed: []string{R, D, L}}, []string{D, L}},
		{"no address: relay", pathInput{kind: wt}, []string{L}},
		{"recently unreachable: relay", pathInput{kind: wt, directTarget: "b", directUnreachable: true}, []string{L}},
		{"limited to relay", pathInput{kind: bundle, remoteURL: "x", receiverCheckout: "/b", directTarget: "b", allowed: []string{L}}, []string{L}},
		{"direct only", pathInput{kind: wt, directTarget: "b", allowed: []string{D}}, []string{D}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, skipped := selectPaths(c.in)
			if !slices.Equal(got, c.want) {
				t.Fatalf("paths %v, want %v (skipped %+v)", got, c.want, skipped)
			}
			for _, s := range skipped {
				if slices.Contains(got, s.Path) || !strings.HasPrefix(s.Error, "skipped: ") {
					t.Fatalf("skipped %+v with plan %v", s, got)
				}
			}
		})
	}
}

// --- two real daemons on a test hub ----------------------------------------------------

type transferRig struct {
	th     *testHub
	a, b   string // worker ids
	stateA string
	stateB string
	repoA  string
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// installFakeSSH puts a fake ssh first on PATH and gives the hub a fixed known_hosts line
// for the receiver. TestMain does it once for the whole package: both are process-wide,
// so a test that set them itself could not run in parallel with the others.
func installFakeSSH(dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	shim := filepath.Join(dir, "ssh-shim")
	if err := os.MkdirAll(shim, 0o755); err != nil {
		return err
	}
	script := "#!/bin/sh\n" + fakeSSHDEnv + "=1 exec '" + exe + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "ssh"), []byte(script), 0o755); err != nil {
		return err
	}
	os.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	knownHostsFor = func(context.Context, string) []string {
		return []string{"receiver.test ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"}
	}
	return nil
}

// newTransferRig starts a hub and two syreds, A (with a repo) and B (the fake ssh from
// installFakeSSH carries the transfer). checkoutsB are B's checkout roots.
func newTransferRig(t *testing.T, checkoutsB []string) *transferRig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake ssh is a shell script")
	}

	r := &transferRig{th: newTestHub(t), a: ids.UUID(), b: ids.UUID(), stateA: t.TempDir(), stateB: t.TempDir(), repoA: t.TempDir()}
	start := func(id, name, state string, roots, allowed []string) {
		cfg := config.DefaultWorkerConfig()
		cfg.ControllerURL = r.th.wsURL("/ws/worker")
		cfg.WorkerID, cfg.Name, cfg.StateDir = id, name, state
		cfg.CheckoutRoots = roots
		// The work root (Syre's checkouts) is the first allowed root.
		cfg.AllowedRoots = allowed
		cfg.EnableMockDriver = true // task migration runs a mock task (migrate_test.go)
		d := newTestDaemon(t, cfg, drivers.DefaultRegistry, nil)
		d.HeartbeatInterval, d.FactsInterval = time.Hour, time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = d.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	start(r.a, "sender", r.stateA, nil, []string{filepath.Dir(r.repoA)})
	start(r.b, "receiver", r.stateB, checkoutsB, checkoutsB)
	ctx := context.Background()
	for _, w := range []struct{ id, state string }{{r.a, r.stateA}, {r.b, r.stateB}} {
		waitFor(t, 10*time.Second, "daemon connected with its key and the hub's", func() bool {
			_, kerr := r.th.st.GetTransferKey(ctx, w.id)
			m, _ := filepath.Glob(filepath.Join(w.state, "transfer-hub-*.pub"))
			return r.th.h.IsWorkerConnected(w.id) && kerr == nil && len(m) == 1
		})
	}

	gitT(t, r.repoA, "init", "-q", "-b", "main")
	body := strings.Repeat("a line of source that compresses well\n", 4000)
	if err := os.WriteFile(filepath.Join(r.repoA, "main.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.repoA, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.repoA, "add", ".")
	gitT(t, r.repoA, "commit", "-q", "-m", "first")
	// WIP: an edit, an untracked file and ignored build output.
	_ = os.WriteFile(filepath.Join(r.repoA, "main.txt"), []byte(body+"wip edit\n"), 0o644)
	_ = os.WriteFile(filepath.Join(r.repoA, "new.txt"), []byte("untracked\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(r.repoA, "build"), 0o755)
	_ = os.WriteFile(filepath.Join(r.repoA, "build", "out.bin"), []byte("ignored"), 0o644)
	return r
}

func (r *transferRig) move(t *testing.T, kind string, paths ...string) (MoveResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req := MoveRequest{From: r.a, To: r.b, Kind: kind, Repo: r.repoA, Paths: paths, DirectTarget: "receiver.test"}
	return r.th.h.MoveRepoState(withAuditActor(ctx, "tester", auditSourceREST), req)
}

func tarNames(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var names []string
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	slices.Sort(names)
	return names
}

// tried is the attempts that ran (not skipped).
func tried(res MoveResult) []TransferAttempt {
	return slices.DeleteFunc(slices.Clone(res.Attempts), func(a TransferAttempt) bool { return strings.HasPrefix(a.Error, "skipped: ") })
}

// auditFor is the audit entry of one move.
func auditFor(t *testing.T, r *transferRig, res MoveResult, action string) map[string]any {
	t.Helper()
	for _, ev := range transferAudits(t, r.th.st, action) {
		var meta map[string]any
		if json.Unmarshal([]byte(ev.MetaJSON), &meta) == nil && meta["move_id"] == res.MoveID {
			if ev.User != "tester" {
				t.Fatalf("audit actor %q", ev.User)
			}
			return meta
		}
	}
	t.Fatalf("no %s audit for move %s", action, res.MoveID)
	return nil
}

func checkStagedBundle(t *testing.T, r *transferRig, res MoveResult) {
	t.Helper()
	if !strings.HasPrefix(res.StagedPath, stage.Dir(r.stateB)) {
		t.Fatalf("staged at %q, not under B's staging dir", res.StagedPath)
	}
	clone := t.TempDir()
	gitT(t, clone, "init", "-q")
	gitT(t, clone, "fetch", "-q", res.StagedPath, "refs/heads/main:refs/heads/main")
	if got, want := gitT(t, clone, "rev-parse", "main"), gitT(t, r.repoA, "rev-parse", "main"); got != want {
		t.Fatalf("B has main at %s, A at %s", got, want)
	}
}

// A direct transfer (ssh with A's key, forced to syred receive) of a bundle, which
// goes as it is, and of a worktree tarball, which goes zstd-encoded; both audited.
func TestMoveRepoStateDirect(t *testing.T) {
	t.Parallel()
	r := newTransferRig(t, nil)

	// A default move never touches a shared remote (TestMoveRepoStateViaSharedRemote
	// opts in): it goes over ssh.
	res, err := r.move(t, protocol.TransferKindBundle)
	if err != nil {
		t.Fatalf("bundle: %v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathDirect || res.Encoding != "none" || res.EncodedBytes != res.DecodedBytes {
		t.Fatalf("bundle result %+v", res)
	}
	// POST /api/transfers answers with the result as JSON.
	if b, err := json.Marshal(res); err != nil || res.DurationMS <= 0 || !strings.Contains(string(b), `"duration_ms":`) {
		t.Fatalf("result JSON %s: %v (duration %d ms)", b, err, res.DurationMS)
	}
	checkStagedBundle(t, r, res)
	meta := auditFor(t, r, res, AuditTransferComplete)
	if meta["path"] != "direct" || meta["outcome"] != "ok" || meta["encoding"] != "none" || meta["decoded_bytes"] == float64(0) {
		t.Fatalf("bundle audit %v", meta)
	}
	// The peer line went into B's authorized_keys on the first transfer, naming B's state dir.
	home, _ := os.UserHomeDir()
	ak, _ := os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys"))
	if !strings.Contains(string(ak), "receive --from="+r.a+" --state-dir="+r.stateB) {
		t.Fatalf("authorized_keys:\n%s", ak)
	}

	res, err = r.move(t, protocol.TransferKindWorktree)
	if err != nil {
		t.Fatalf("worktree: %v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathDirect || res.Encoding != "zstd" || res.EncodedBytes >= res.DecodedBytes/4 {
		t.Fatalf("worktree result %+v", res)
	}
	if got := tarNames(t, res.StagedPath); !slices.Equal(got, []string{".gitignore", "main.txt", "new.txt"}) {
		t.Fatalf("tarball has %v", got)
	}
	meta = auditFor(t, r, res, AuditTransferComplete)
	if meta["path"] != "direct" || meta["encoding"] != "zstd" || meta["encoded_bytes"].(float64) >= meta["decoded_bytes"].(float64) {
		t.Fatalf("worktree audit %v", meta)
	}

	// Generic files transfer sends only the requested relative paths with zstd encoding.
	resFiles, err := r.th.h.MoveRepoState(context.Background(), MoveRequest{
		From: r.a, To: r.b, Kind: protocol.TransferKindFiles,
		Dir: r.repoA, Files: []string{"main.txt"}, DirectTarget: "host-b",
	})
	if err != nil {
		t.Fatalf("files: %v (%+v)", err, resFiles)
	}
	if resFiles.Path != protocol.TransferPathDirect || resFiles.Encoding != "zstd" {
		t.Fatalf("files result %+v", resFiles)
	}
	if got := tarNames(t, resFiles.StagedPath); !slices.Equal(got, []string{"main.txt"}) {
		t.Fatalf("files tarball has %v, want [main.txt]", got)
	}
}

// When ssh to B fails, A relays the same encoded bytes through the hub; the hub
// forwards them without decoding (it counts the zstd bytes), and caches that the pair
// is unreachable so the next transfer goes straight to the relay.
func TestMoveRepoStateRelaysWhenDirectIsBlocked(t *testing.T) {
	r := newTransferRig(t, nil)
	t.Setenv(fakeSSHDRefuseEnv, "1")

	res, err := r.move(t, protocol.TransferKindWorktree)
	if err != nil {
		t.Fatalf("worktree: %v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathRelay || res.Encoding != "zstd" || res.RelayedBytes != res.EncodedBytes || res.EncodedBytes >= res.DecodedBytes/4 {
		t.Fatalf("worktree result %+v", res)
	}
	if a := tried(res); len(a) != 2 || a[0].Path != "direct" || !strings.Contains(a[0].Error, "Connection refused") ||
		a[1].Path != "relay" || a[1].Error != "" {
		t.Fatalf("attempts %+v", res.Attempts)
	}
	if got := tarNames(t, res.StagedPath); !slices.Equal(got, []string{".gitignore", "main.txt", "new.txt"}) {
		t.Fatalf("tarball has %v", got)
	}
	meta := auditFor(t, r, res, AuditTransferComplete)
	if meta["path"] != "relay" || meta["relayed_bytes"] != meta["encoded_bytes"] {
		t.Fatalf("audit %v", meta)
	}

	res, err = r.move(t, protocol.TransferKindBundle)
	if err != nil {
		t.Fatalf("bundle: %v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathRelay || res.Encoding != "none" || res.RelayedBytes != res.DecodedBytes {
		t.Fatalf("bundle result %+v", res)
	}
	if a := res.Attempts; len(a) != 2 || a[0].Path != "direct" || !strings.Contains(a[0].Error, "unreachable over ssh recently") || len(tried(res)) != 1 {
		t.Fatalf("the cached probe was not used: %+v", res.Attempts)
	}
	checkStagedBundle(t, r, res)

	// A fresh probe still says no; with sshd answering again it says yes.
	if p, err := r.th.h.ProbeTransfer(context.Background(), r.a, r.b, "receiver.test", true); err != nil || p.Reachable {
		t.Fatalf("probe while blocked: %+v %v", p, err)
	}
	t.Setenv(fakeSSHDRefuseEnv, "")
	os.Unsetenv(fakeSSHDRefuseEnv)
	if p, err := r.th.h.ProbeTransfer(context.Background(), r.a, r.b, "receiver.test", true); err != nil || !p.Reachable {
		t.Fatalf("probe: %+v %v", p, err)
	}
	if p, _ := r.th.h.ProbeTransfer(context.Background(), r.a, r.b, "receiver.test", false); !p.Cached || !p.Reachable {
		t.Fatalf("cached probe %+v", p)
	}
}

// A peer line missing on B (sshd refuses A's key) also falls back to the relay.
func TestMoveRepoStateRelaysWithoutAPeerLine(t *testing.T) {
	t.Parallel()
	r := newTransferRig(t, nil)
	if _, err := r.move(t, protocol.TransferKindBundle, protocol.TransferPathDirect); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".ssh", "authorized_keys")
	ak, _ := os.ReadFile(path)
	var kept []string
	for _, l := range strings.Split(string(ak), "\n") {
		if !strings.Contains(l, "syre-peer:"+r.a+"@") {
			kept = append(kept, l)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	// EnsurePeerLine would put it back; refuse that one request so B keeps no line.
	r.th.h.xfer.mu.Lock()
	r.th.h.xfer.probes = nil
	r.th.h.xfer.mu.Unlock()
	res, err := r.moveNoPeerLine(t)
	if err != nil {
		t.Fatalf("%v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathRelay || !strings.Contains(res.Attempts[0].Error, "Permission denied") {
		t.Fatalf("result %+v", res)
	}
	checkStagedBundle(t, r, res)
}

// moveNoPeerLine moves a bundle while B's daemon refuses to add peer lines.
func (r *transferRig) moveNoPeerLine(t *testing.T) (MoveResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Skip EnsurePeerLine by going through the grant step directly with the plan the
	// hub would make.
	h := r.th.h
	key, err := h.store.GetTransferKey(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	res := MoveResult{MoveID: ids.UUID(), Kind: protocol.TransferKindBundle}
	prep, err := requestAs[protocol.TransferPrepareResult](ctx, h, r.a, protocol.MsgTransferPrepare,
		protocol.TransferPreparePayload{TransferID: res.MoveID, Kind: res.Kind, Repo: r.repoA}, time.Minute)
	if err != nil || !prep.OK {
		t.Fatalf("prepare %+v %v", prep, err)
	}
	sg, g, err := h.grantFor(ctx, r.a, r.b, res.Kind, prep)
	if err != nil {
		t.Fatal(err)
	}
	if exp, err := requestAs[protocol.TransferExpectResult](ctx, h, r.b, protocol.MsgTransferExpect,
		protocol.TransferExpectPayload{Grant: sg, SenderPubKey: key.PublicKey}, time.Minute); err != nil || !exp.OK {
		t.Fatalf("expect %+v %v", exp, err)
	}
	route := &relayRoute{id: g.TransferID, from: r.a, to: r.b, done: make(chan protocol.TransferReceipt, 1)}
	h.xfer.mu.Lock()
	h.xfer.relays = map[string]*relayRoute{route.id: route}
	h.xfer.mu.Unlock()
	sent, err := requestAs[protocol.TransferSendResult](ctx, h, r.a, protocol.MsgTransferSend, protocol.TransferSendPayload{
		PrepareID: res.MoveID, Grant: sg, Relay: true, Direct: &protocol.TransferDirect{Target: "receiver.test"},
	}, time.Minute)
	if err != nil || !sent.OK {
		return res, fmt.Errorf("send %+v %w", sent, err)
	}
	res.Path = sent.Path
	res.Attempts = []TransferAttempt{{Path: "direct", Error: sent.DirectError}, {Path: "relay"}}
	c, err := requestAs[protocol.TransferCommitResult](ctx, h, r.b, protocol.MsgTransferCommit,
		protocol.TransferCommitPayload{TransferID: g.TransferID, Dest: g.Dest, SHA256: prep.SHA256}, time.Minute)
	if err != nil || !c.OK {
		return res, fmt.Errorf("commit %+v %w", c, err)
	}
	res.StagedPath = c.Path
	return res, nil
}

// With a remote both machines have, the bundle's refs go through it: A pushes them
// under refs/syre/transfer/<id>/, B fetches them into its checkout, and the remote
// keeps nothing afterwards.
func TestMoveRepoStateViaSharedRemote(t *testing.T) {
	t.Parallel()
	origin := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, origin, "init", "-q", "--bare")
	// B has a clone of the remote under its checkout root, which it reports (in the
	// worker.facts that follows worker.hello).
	rootsB, err := filepath.EvalSymlinks(t.TempDir()) // as B reports it (macOS: /private/var)
	if err != nil {
		t.Fatal(err)
	}
	cloneB := filepath.Join(rootsB, "repo")
	gitT(t, rootsB, "clone", "-q", origin, cloneB)
	r := newTransferRig(t, []string{rootsB})
	gitT(t, r.repoA, "remote", "add", "origin", origin)
	waitFor(t, 10*time.Second, "B's checkout of the remote reported", func() bool {
		path, _ := r.th.h.WorkerCheckoutPath(context.Background(), r.b, origin)
		return path != ""
	})

	// Default move does NOT touch the shared remote (uses direct SSH instead).
	resDirect, err := r.move(t, protocol.TransferKindBundle)
	if err != nil || resDirect.Path != protocol.TransferPathDirect {
		t.Fatalf("default move should use direct, got %+v err=%v", resDirect, err)
	}

	// Explicit opt-in uses the shared remote and cleans up its transfer refs.
	res, err := r.move(t, protocol.TransferKindBundle, protocol.TransferPathRemote)
	if err != nil {
		t.Fatalf("%v (%+v)", err, res)
	}
	if res.Path != protocol.TransferPathRemote || res.Repo != cloneB || len(res.Refs) != 1 {
		t.Fatalf("result %+v", res)
	}
	for ref, sha := range res.Refs {
		if !strings.HasPrefix(ref, protocol.TransferRemoteRefPrefix+res.MoveID+"/") || gitT(t, cloneB, "rev-parse", ref) != sha {
			t.Fatalf("B's %s", ref)
		}
	}
	meta := auditFor(t, r, res, AuditTransferComplete)
	if meta["path"] != "remote" {
		t.Fatalf("audit %v", meta)
	}
	waitFor(t, 10*time.Second, "the remote's transfer refs deleted", func() bool {
		cmd := exec.Command("git", "for-each-ref", "refs/syre/")
		cmd.Dir = origin
		out, _ := cmd.Output()
		return len(bytes.TrimSpace(out)) == 0
	})
	// A worktree tarball never goes through the remote.
	res, err = r.move(t, protocol.TransferKindWorktree)
	if err != nil || res.Path != protocol.TransferPathDirect {
		t.Fatalf("worktree %+v %v", res, err)
	}
}

// A failed transfer is audited with its refusal, and nothing is moved into place.
func TestMoveRepoStateAuditsFailures(t *testing.T) {
	r := newTransferRig(t, nil)
	res, err := r.move(t, protocol.TransferKindBundle, protocol.TransferPathDirect)
	if err != nil || res.Path != protocol.TransferPathDirect {
		t.Fatalf("direct move before the refusal: %+v %v", res, err)
	}
	t.Setenv(fakeSSHDRefuseEnv, "1")
	r.th.h.xfer.mu.Lock()
	r.th.h.xfer.probes = nil
	r.th.h.xfer.mu.Unlock()
	res, err = r.move(t, protocol.TransferKindBundle, protocol.TransferPathDirect)
	if err == nil {
		t.Fatalf("direct-only move with sshd refusing succeeded: %+v", res)
	}
	meta := auditFor(t, r, res, AuditTransferFailed)
	if meta["outcome"] != "failed" || !strings.Contains(fmt.Sprint(meta["refusal"]), "Connection refused") {
		t.Fatalf("audit %v", meta)
	}
	if res.StagedPath != "" {
		t.Fatalf("staged %q", res.StagedPath)
	}
}

// Only the machine a relay was arranged from may open it or feed it chunks.
func TestRelayOnlyForItsSender(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	pubC, _ := daemonKey(t, xferB)
	infoC := testWorkerInfo(xferB, "c")
	infoC.TransferPubKey = pubC
	c := th.connectWorker(t, infoC, nil, xferB)
	id := ids.UUID()
	route := &relayRoute{id: id, from: xferA, to: "someone", done: make(chan protocol.TransferReceipt, 1)}
	th.h.xfer.mu.Lock()
	th.h.xfer.relays = map[string]*relayRoute{id: route}
	th.h.xfer.mu.Unlock()
	c.send(protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: id})
	env := c.expect(protocol.MsgTransferRelayOpened, 5*time.Second)
	p, _ := protocol.DecodePayload[protocol.TransferRelayPayload](env)
	if p.OK || !strings.Contains(p.Error, "no relay") {
		t.Fatalf("opened %+v", p)
	}
	frame, _ := protocol.EncodeTransferChunk(id, 1, []byte("data"))
	th.h.onTransferChunk(context.Background(), &workerConn{id: xferB}, frame)
	route.open = true
	th.h.onTransferChunk(context.Background(), &workerConn{id: xferB}, frame)
	if route.bytes != 0 {
		t.Fatalf("forwarded %d bytes from another machine", route.bytes)
	}
}
