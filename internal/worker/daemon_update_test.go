package worker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
)

// fakeInstall points the update at a fake installed syred and skips running the new one.
func fakeInstall(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), release.ExeName("syred", updatePlatform()))
	if err := os.WriteFile(exe, []byte("old syred"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExe, oldCheck := updateExe, checkUpdateBinary
	updateExe = func() (string, error) { return exe, nil }
	checkUpdateBinary = func(string, string) error { return nil }
	t.Cleanup(func() { updateExe, checkUpdateBinary = oldExe, oldCheck })
	return exe
}

func publishTestRelease(t *testing.T) (*release.TestSite, release.Signed, string) {
	t.Helper()
	site, err := release.NewTestSite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release.SetKeyForTest(site.SPKI))
	if err := site.Publish("0.6.0", []release.Platform{updatePlatform()}, map[string][]byte{"syre": []byte("new hub"), "syred": []byte("new syred")}, true); err != nil {
		t.Fatal(err)
	}
	c := release.NewClient("test")
	c.Bases = []string{site.URL()}
	signed, err := c.Sums(t.Context(), "0.6.0")
	if err != nil {
		t.Fatal(err)
	}
	return site, signed, filepath.Join(site.Dir, "0.6.0", release.SyredArchiveName("0.6.0", updatePlatform()))
}

// serveChunks answers the daemon's chunk requests from archive until it reports a state
// in stopAt, which it returns.
func serveChunks(t *testing.T, hc *hubConn, archive string, stopAt ...protocol.UpdateState) protocol.WorkerUpdateStatus {
	t.Helper()
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(20 * time.Second)
	for {
		select {
		case env := <-hc.msgs:
			switch env.Type {
			case protocol.MsgWorkerUpdateChunkRequest:
				req, _ := protocol.DecodePayload[protocol.WorkerUpdateChunkRequest](env)
				end := min(int(req.Offset)+req.Length, len(raw))
				hc.send(t, protocol.MsgWorkerUpdateChunk, "", protocol.WorkerUpdateChunk{
					Version: req.Version, Archive: req.Archive, Offset: req.Offset,
					Data: raw[req.Offset:end], EOF: end == len(raw),
				})
			case protocol.MsgWorkerUpdateStatus:
				st, _ := protocol.DecodePayload[protocol.WorkerUpdateStatus](env)
				for _, s := range stopAt {
					if st.State == s {
						return st
					}
				}
			}
		case <-deadline:
			t.Fatalf("no update status %v", stopAt)
		}
	}
}

func TestDaemonSelfUpdate(t *testing.T) {
	exe := fakeInstall(t)
	_, signed, archive := publishTestRelease(t)
	hub := newFakeHub(t)
	d, _ := startTestDaemonWith(t, hub, nil, func(d *Daemon) { d.SetVersion("0.5.0") })
	hc := hub.accept(t)
	hc.waitFor(t, 10*time.Second, "hello", isType(protocol.MsgWorkerHello))
	fi, _ := os.Stat(archive)
	hc.send(t, protocol.MsgWorkerUpdate, "", protocol.WorkerUpdate{
		Version: "0.6.0", Archive: filepath.Base(archive), Size: fi.Size(),
		Sums: string(signed.Raw), SumsSig: signed.Sig,
	})
	st := serveChunks(t, hc, archive, protocol.UpdateStateRestarting, protocol.UpdateStateFailed)
	if st.State != protocol.UpdateStateRestarting {
		t.Fatalf("update ended %s: %s", st.State, st.Error)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "new syred" {
		t.Fatalf("installed syred = %q, want the new one", got)
	}
	waitForCond(t, 5*time.Second, func() bool { return d.PendingRestart() != nil })
	if r := d.PendingRestart(); r.Exe != exe {
		t.Fatalf("restart exe %s, want %s", r.Exe, exe)
	}
}

func TestDaemonSelfUpdateRejectsForgedSums(t *testing.T) {
	exe := fakeInstall(t)
	_, signed, archive := publishTestRelease(t)
	hub := newFakeHub(t)
	_, _ = startTestDaemonWith(t, hub, func(*config.WorkerConfig) {}, func(d *Daemon) { d.SetVersion("0.5.0") })
	hc := hub.accept(t)
	hc.waitFor(t, 10*time.Second, "hello", isType(protocol.MsgWorkerHello))
	fi, _ := os.Stat(archive)
	hc.send(t, protocol.MsgWorkerUpdate, "", protocol.WorkerUpdate{
		Version: "0.6.0", Archive: filepath.Base(archive), Size: fi.Size(),
		Sums: string(signed.Raw) + "0000000000000000000000000000000000000000000000000000000000000000  x\n", SumsSig: signed.Sig,
	})
	st := serveChunks(t, hc, archive, protocol.UpdateStateRestarting, protocol.UpdateStateFailed)
	if st.State != protocol.UpdateStateFailed {
		t.Fatalf("forged sums accepted: %+v", st)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old syred" {
		t.Fatalf("installed syred changed: %q", got)
	}
}

// A daemon updates only from the daemon-only archive, never the combined one.
func TestDaemonSelfUpdateRefusesCombinedArchive(t *testing.T) {
	exe := fakeInstall(t)
	site, signed, _ := publishTestRelease(t)
	combined := filepath.Join(site.Dir, "0.6.0", release.ArchiveName("0.6.0", updatePlatform()))
	hub := newFakeHub(t)
	_, _ = startTestDaemonWith(t, hub, nil, func(d *Daemon) { d.SetVersion("0.5.0") })
	hc := hub.accept(t)
	hc.waitFor(t, 10*time.Second, "hello", isType(protocol.MsgWorkerHello))
	fi, _ := os.Stat(combined)
	hc.send(t, protocol.MsgWorkerUpdate, "", protocol.WorkerUpdate{
		Version: "0.6.0", Archive: filepath.Base(combined), Size: fi.Size(),
		Sums: string(signed.Raw), SumsSig: signed.Sig,
	})
	st := serveChunks(t, hc, combined, protocol.UpdateStateRestarting, protocol.UpdateStateFailed)
	if st.State != protocol.UpdateStateFailed {
		t.Fatalf("combined archive accepted: %+v", st)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old syred" {
		t.Fatalf("installed syred changed: %q", got)
	}
}

func TestDaemonSelfUpdateDevBuildUnsupported(t *testing.T) {
	fakeInstall(t)
	_, signed, archive := publishTestRelease(t)
	hub := newFakeHub(t)
	_, _ = startTestDaemonWith(t, hub, nil, func(d *Daemon) { d.SetVersion("dev") })
	hc := hub.accept(t)
	hc.waitFor(t, 10*time.Second, "hello", isType(protocol.MsgWorkerHello))
	hc.send(t, protocol.MsgWorkerUpdate, "", protocol.WorkerUpdate{Version: "0.6.0", Archive: filepath.Base(archive), Sums: string(signed.Raw), SumsSig: signed.Sig})
	st := serveChunks(t, hc, archive, protocol.UpdateStateUnsupported, protocol.UpdateStateFailed, protocol.UpdateStateRestarting)
	if st.State != protocol.UpdateStateUnsupported {
		t.Fatalf("state %s", st.State)
	}
}

// A validly signed release no newer than the running one is refused: no downgrades.
func TestDaemonSelfUpdateRefusesDowngrade(t *testing.T) {
	for _, running := range []string{"0.6.0", "0.7.0"} {
		t.Run(running, func(t *testing.T) {
			exe := fakeInstall(t)
			_, signed, archive := publishTestRelease(t)
			hub := newFakeHub(t)
			_, _ = startTestDaemonWith(t, hub, nil, func(d *Daemon) { d.SetVersion(running) })
			hc := hub.accept(t)
			hc.waitFor(t, 10*time.Second, "hello", isType(protocol.MsgWorkerHello))
			fi, _ := os.Stat(archive)
			hc.send(t, protocol.MsgWorkerUpdate, "", protocol.WorkerUpdate{
				Version: "0.6.0", Archive: filepath.Base(archive), Size: fi.Size(),
				Sums: string(signed.Raw), SumsSig: signed.Sig,
			})
			st := serveChunks(t, hc, archive, protocol.UpdateStateUnsupported, protocol.UpdateStateFailed, protocol.UpdateStateRestarting)
			if st.State != protocol.UpdateStateUnsupported {
				t.Fatalf("state %s (%s), want unsupported", st.State, st.Error)
			}
			if got, _ := os.ReadFile(exe); string(got) != "old syred" {
				t.Fatalf("installed syred changed: %q", got)
			}
		})
	}
}

func waitForCond(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met")
}
