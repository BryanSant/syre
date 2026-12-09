package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
)

// Self-update on the daemon (SYR-8S8HF, SYR-4NR3V). The hub sends worker.update with
// the release's signed SHA256SUMS; syred checks the signature with its own built-in
// release key, pulls the archive from the hub over the link in chunks (every transport
// carries it, and the machine never needs the internet), stops its sessions cleanly,
// reports what it interrupted, swaps its binary and restarts on it.

// updateChunkSize is how much one chunk request asks for.
const updateChunkSize = 1 << 20

// updateChunkTimeout bounds the wait for one chunk.
const updateChunkTimeout = 60 * time.Second

// defaultUpdateGrace is how long a cancelled turn may take to end before its agent is
// killed.
const defaultUpdateGrace = 10 * time.Second

// updateExe and checkUpdateBinary are replaced by tests (which must never replace the
// test binary or run the fake one).
var (
	updateExe         = selfupdate.Executable
	checkUpdateBinary = checkNewBinary
)

// updater is the daemon's self-update state.
type updater struct {
	mu          sync.Mutex
	version     string // the update in progress ("" when none)
	chunks      chan protocol.WorkerUpdateChunk
	confirmOnce sync.Once
}

// RestartContext tells the daemon how it was started, so an update can restart it.
type RestartContext struct {
	Home    string
	Service *running.Service
}

// SetRestartContext records how syred was started (call before Run).
func (d *Daemon) SetRestartContext(rc RestartContext) { d.restartCtx = rc }

// PendingRestart returns the restart an update asked for once Run has returned (nil when
// none). The caller runs it after the daemon has shut down.
func (d *Daemon) PendingRestart() *selfupdate.Restarter {
	d.upd.mu.Lock()
	defer d.upd.mu.Unlock()
	return d.pendingRestart
}

// updateUnsupported says why this syred cannot replace its own binary ("" when it can):
// in a container the image owns it unless the binary sits in a user-writable directory
// (such as host-injected ~/.local/bin/syred for guest machines).
func updateUnsupported() string {
	if runtime.GOOS == "linux" {
		for _, f := range []string{"/run/.containerenv", "/.dockerenv"} {
			if _, err := os.Stat(f); err == nil {
				if exe, err := updateExe(); err == nil && isDirWritable(filepath.Dir(exe)) {
					return ""
				}
				return "syred runs in a container; update it by pulling the new syred image"
			}
		}
	}
	return ""
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".syred-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()       // an empty probe file: nothing to lose
	_ = os.Remove(name) // a leftover probe is hidden and harmless
	return true
}

func (d *Daemon) handleUpdateMessage(env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgWorkerUpdate:
		req, err := protocol.DecodePayload[protocol.WorkerUpdate](env)
		if err != nil {
			return true
		}
		d.startUpdate(req)
		return true
	case protocol.MsgWorkerUpdateChunk:
		c, err := protocol.DecodePayload[protocol.WorkerUpdateChunk](env)
		if err != nil {
			return true
		}
		d.upd.mu.Lock()
		ch, ver := d.upd.chunks, d.upd.version
		d.upd.mu.Unlock()
		if ch != nil && c.Version == ver {
			select {
			case ch <- c:
			default:
			}
		}
		return true
	}
	return false
}

func (d *Daemon) sendUpdateStatus(st protocol.WorkerUpdateStatus) {
	d.sendJSON(protocol.MsgWorkerUpdateStatus, st)
}

// startUpdate runs one update in the background; a second order for the same version
// while one runs is ignored.
func (d *Daemon) startUpdate(req protocol.WorkerUpdate) {
	d.upd.mu.Lock()
	if d.upd.version != "" {
		d.upd.mu.Unlock()
		return
	}
	d.upd.version = req.Version
	d.upd.chunks = make(chan protocol.WorkerUpdateChunk, 1)
	d.upd.mu.Unlock()
	go func() {
		err := d.runUpdate(req)
		if err == nil {
			return // restarting
		}
		state := protocol.UpdateStateFailed
		var u unsupportedErr
		if errors.As(err, &u) {
			state = protocol.UpdateStateUnsupported
		}
		d.logger.Warn("self-update failed", "version", req.Version, "err", err)
		d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: req.Version, State: state, Error: err.Error()})
		d.upd.mu.Lock()
		d.upd.version, d.upd.chunks = "", nil
		d.upd.mu.Unlock()
	}()
}

type unsupportedErr string

func (e unsupportedErr) Error() string { return string(e) }

// updatePlatform is this daemon's release platform.
func updatePlatform() release.Platform {
	return release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
}

func (d *Daemon) runUpdate(req protocol.WorkerUpdate) error {
	exe, err := updateExe()
	if err != nil {
		return err
	}
	if pkg, ok := selfupdate.DetectPackage(exe); ok {
		return d.runPackageUpdate(req, pkg)
	}
	if why := updateUnsupported(); why != "" {
		return unsupportedErr(why)
	}
	if !release.Updatable(d.version) {
		return unsupportedErr(fmt.Sprintf("this syred is a development build (%s); update it from source", cmpOr(d.version, "dev")))
	}
	// A validly signed older release is still older: a hub (compromised, or downgraded)
	// cannot take this machine back to one with fixed bugs.
	if !release.Updatable(req.Version) || release.Compare(req.Version, d.version) <= 0 {
		return unsupportedErr(fmt.Sprintf("this syred is %s; it updates only to a newer release, not %s (downgrade it by hand)", d.version, req.Version))
	}
	plat := updatePlatform()
	want := release.SyredArchiveName(req.Version, plat)
	if req.Archive != want {
		return fmt.Errorf("the hub offered %s, but this machine needs %s", req.Archive, want)
	}
	// The hub is not trusted to vouch for the archive: the release key built into this
	// syred signs the sums, and the sums name the archive's hash.
	sums, err := release.ParseSums([]byte(req.Sums), req.SumsSig)
	if err != nil {
		return err
	}
	hash, ok := sums[want]
	if !ok {
		return fmt.Errorf("the release's SHA256SUMS has no entry for %s", want)
	}
	dir := filepath.Join(d.stateDir(), "updates", req.Version)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, want)
	if err := d.downloadUpdate(req, hash, archive); err != nil {
		return err
	}
	d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: req.Version, State: protocol.UpdateStateVerifying})
	name := release.ExeName("syred", plat)
	if err := release.ExtractBinaries(archive, dir, name); err != nil {
		return err
	}
	newBin := filepath.Join(dir, name)
	if err := checkUpdateBinary(newBin, req.Version); err != nil {
		return err
	}

	grace := time.Duration(req.GraceSeconds) * time.Second
	if grace <= 0 {
		grace = defaultUpdateGrace
	}
	// Keep the running binary: the watch restores it if the new one does not start.
	prev := filepath.Join(d.stateDir(), "updates", "previous", filepath.Base(exe))
	if err := selfupdate.SavePrevious(exe, prev); err != nil {
		return fmt.Errorf("keep a copy of the running syred: %w", err)
	}
	// Stop the sessions cleanly and say what was cut off; then swap and restart.
	interrupted, tasks := d.stopForUpdate(req.Version, grace)
	if err := atomicfile.ReplaceExecutable(newBin, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	d.restartUpdated(req.Version, exe, exe, prev, interrupted, tasks)
	return nil
}

// runPackageUpdate updates a syred a package manager owns through that package manager
// (SYR-CXR0R): never over the package's files.
func (d *Daemon) runPackageUpdate(req protocol.WorkerUpdate, pkg selfupdate.Package) error {
	if !pkg.CanUpgrade() {
		return unsupportedErr(fmt.Sprintf("%s installed syred; update it with %s", pkg.Manager, pkg.Hint()))
	}
	d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: req.Version, State: protocol.UpdateStateDownloading})
	if _, err := pkg.RunUpgrade(context.Background()); err != nil {
		return err
	}
	stable := pkg.Syred
	out, err := selfupdate.BinaryVersion(context.Background(), stable)
	if err != nil {
		return fmt.Errorf("%s after the upgrade: %w", stable, err)
	}
	if !strings.Contains(out, release.Normalize(req.Version)) {
		return fmt.Errorf("%s has no %s yet (it reports %q); the update is retried later", pkg.Manager, req.Version, out)
	}
	interrupted, tasks := d.stopForUpdate(req.Version, defaultUpdateGrace)
	d.restartUpdated(req.Version, stable, "", "", interrupted, tasks)
	return nil
}

// runsWork reports a session whose tree runs work an update would interrupt: a busy
// shell or an agent (its servers are the agent's own, not work).
func runsWork(a protocol.SessionActivity) bool {
	if _, busy := a.ShellCount(); busy > 0 {
		return true
	}
	return a.HasActiveAgents()
}

// restartUpdated reports what the update interrupted and makes Run end, so the process
// restarts on exe. With prev (the saved old binary) a watch rolls target back to it when
// the new binary does not confirm in time.
func (d *Daemon) restartUpdated(version, exe, target, prev string, interrupted []protocol.SessionActivity, tasks []string) {
	d.logger.Info("updated syred; restarting on the new binary", "from", d.version, "to", version)
	d.sendUpdateStatus(protocol.WorkerUpdateStatus{
		Version: version, State: protocol.UpdateStateRestarting,
		Interrupted: interrupted, InterruptedTasks: tasks,
	})
	// Give the link a moment to carry the report (it is spooled either way, and replayed
	// after the restart if this connection drops first).
	if d.spool != nil {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && !d.spool.Sent(); {
			time.Sleep(20 * time.Millisecond)
		}
	}
	r := &selfupdate.Restarter{Exe: exe, Args: os.Args[1:], Service: d.restartCtx.Service, Home: d.restartCtx.Home}
	if prev != "" && d.restartCtx.Home != "" {
		r.Watch = &selfupdate.Watch{
			Version:    release.Normalize(version),
			Confirm:    d.updateConfirmPath(),
			Previous:   prev,
			Target:     target,
			RolledBack: d.updateRolledBackPath(),
			Kind:       running.KindSyred,
			Timeout:    selfupdate.WatchTimeout(),
		}
		// Confirmed compares the version: a marker left by an earlier update does not
		// confirm this one, so a failed removal changes nothing.
		_ = os.Remove(r.Watch.Confirm)
	}
	d.upd.mu.Lock()
	d.pendingRestart = r
	d.upd.mu.Unlock()
	if d.stopRun != nil {
		d.stopRun()
	}
}

func (d *Daemon) updateConfirmPath() string {
	return filepath.Join(running.RunDir(d.restartCtx.Home), "update-ok-syred-"+d.cfg.WorkerID)
}

func (d *Daemon) updateRolledBackPath() string {
	return filepath.Join(running.RunDir(d.restartCtx.Home), "update-rolledback-syred-"+d.cfg.WorkerID)
}

// confirmUpdateLoop runs at startup: once this process has run a while without
// crashing it confirms its version to a rollback watch, and it reports a rollback an
// earlier update ended in.
func (d *Daemon) confirmUpdateLoop(ctx context.Context) {
	if d.restartCtx.Home == "" {
		return
	}
	if rb, ok := selfupdate.TakeRollBack(d.updateRolledBackPath()); ok {
		d.logger.Warn("an update did not start and was rolled back", "version", rb.Version, "reason", rb.Reason)
		d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: rb.Version, State: protocol.UpdateStateFailed, RolledBack: true,
			Error: "syred " + rb.Version + " did not start on this machine (" + rb.Reason + "); it was rolled back to " + cmpOr(d.version, "the previous version")})
	}
	t := time.NewTimer(updateConfirmAfter)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return
	case <-t.C:
	}
	d.confirmUpdate()
}

// confirmUpdate tells a rollback watch this binary works: when the hub link comes up,
// or after updateConfirmAfter without a crash (a hub that is away).
func (d *Daemon) confirmUpdate() {
	if d.restartCtx.Home == "" {
		return
	}
	d.upd.confirmOnce.Do(func() {
		if err := selfupdate.Confirm(d.updateConfirmPath(), release.Normalize(d.version)); err != nil {
			// Unconfirmed, the rollback watch puts the previous binary back when it times out.
			d.logger.Error("could not confirm the update; it will be rolled back", "version", d.version, "err", err)
		}
	})
}

// updateConfirmAfter is how long a freshly started syred runs before it confirms an
// update (a variable for tests).
var updateConfirmAfter = 15 * time.Second

func cmpOr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// checkNewBinary runs `<bin> --version` and checks it names version: the binary runs on
// this machine and is the release it claims to be.
func checkNewBinary(bin, version string) error {
	out, err := executil.ProbeCombined(context.Background(), 20*time.Second, bin, "--version")
	if err != nil {
		return fmt.Errorf("the new syred does not run here: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if !strings.Contains(string(out), release.Normalize(version)) {
		return fmt.Errorf("the new syred reports %q, not %s", strings.TrimSpace(string(out)), version)
	}
	return nil
}

// downloadUpdate pulls the archive from the hub in chunks, hashing on the way.
func (d *Daemon) downloadUpdate(req protocol.WorkerUpdate, hash, dst string) error {
	d.upd.mu.Lock()
	ch := d.upd.chunks
	d.upd.mu.Unlock()
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := release.WriteVerified(pr, req.Size, hash, dst, nil)
		// A writer that stops early leaves the chunk loop blocked in a pipe write:
		// closing the read side ends it.
		pr.CloseWithError(cmp.Or(err, io.ErrClosedPipe))
		errc <- err
	}()
	var off int64
	lastReport := time.Time{}
	fail := func(err error) error {
		pw.CloseWithError(err)
		// The writer fails on err itself; anything else it hit is reported too.
		if werr := <-errc; werr != nil && !errors.Is(werr, err) {
			return errors.Join(err, werr)
		}
		return err
	}
	for {
		var c protocol.WorkerUpdateChunk
		got := false
		for attempt := 0; attempt < 3 && !got; attempt++ {
			d.sendJSON(protocol.MsgWorkerUpdateChunkRequest, protocol.WorkerUpdateChunkRequest{
				Version: req.Version, Archive: req.Archive, Offset: off, Length: updateChunkSize,
			})
			t := time.NewTimer(updateChunkTimeout)
		wait:
			for {
				select {
				case c = <-ch:
					if c.Offset != off {
						continue wait // a late answer to an earlier request
					}
					got = true
					break wait
				case <-t.C:
					break wait
				}
			}
			t.Stop()
		}
		if !got {
			return fail(errors.New("the hub stopped sending the update"))
		}
		if c.Error != "" {
			return fail(errors.New(c.Error))
		}
		if len(c.Data) > 0 {
			if _, err := pw.Write(c.Data); err != nil {
				return fail(err)
			}
			off += int64(len(c.Data))
		}
		if time.Since(lastReport) > 2*time.Second || c.EOF {
			lastReport = time.Now()
			d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: req.Version, State: protocol.UpdateStateDownloading, Done: off, Total: req.Size})
		}
		if c.EOF {
			break
		}
		if len(c.Data) == 0 {
			return fail(errors.New("the hub sent an empty update chunk"))
		}
		if req.Size > 0 && off > req.Size {
			return fail(errors.New("the update is larger than announced"))
		}
	}
	pw.Close()
	return <-errc
}

// stopForUpdate cancels every running turn with the agent's own interrupt, waits up to
// grace for it to end, closes every agent process, and stops the PTY tasks. It returns
// the sessions that were busy (their last activity) and the tasks it stopped.
func (d *Daemon) stopForUpdate(version string, grace time.Duration) ([]protocol.SessionActivity, []string) {
	busy := map[string]bool{}
	var chats []string
	if d.chat != nil {
		for _, c := range d.chat.Chats() {
			if c.TurnActive {
				busy[c.ChatID] = true
			}
			if c.Open || c.TurnActive {
				chats = append(chats, c.ChatID)
			}
		}
	}
	var interrupted []protocol.SessionActivity
	if d.activity != nil {
		for _, a := range d.activity.Snapshot() {
			if a.ChatID == "" {
				continue
			}
			if busy[a.ChatID] || runsWork(a) {
				busy[a.ChatID] = true
				interrupted = append(interrupted, a)
			}
		}
	}
	for id := range busy {
		found := false
		for _, a := range interrupted {
			if a.ChatID == id {
				found = true
				break
			}
		}
		if !found {
			interrupted = append(interrupted, protocol.SessionActivity{ChatID: id, State: "working"})
		}
	}
	tasks := d.runner.ActiveTaskIDs()
	// Spooled, and before anything stops: the hub knows the cancelled turns and stopped
	// tasks that follow are the update's doing.
	d.sendUpdateStatus(protocol.WorkerUpdateStatus{Version: version, State: protocol.UpdateStateStopping,
		Interrupted: interrupted, InterruptedTasks: tasks})
	if d.chat != nil {
		var wg sync.WaitGroup
		for _, id := range chats {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), grace+15*time.Second)
				defer cancel()
				if err := d.chat.CloseChatWait(ctx, id, true, grace); err != nil {
					d.logger.Warn("update: a chat did not close before the restart", "chat_id", id, "err", err)
				}
			})
		}
		wg.Wait()
	}
	if len(tasks) > 0 {
		d.runner.ShutdownAll(grace)
	}
	return interrupted, tasks
}
