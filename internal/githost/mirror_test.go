package githost_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	wgithost "github.com/BryanSant/syre/internal/worker/githost"
)

type sent struct {
	machine, msgType string
	payload          any
}

// fakeFleet is the test's Dispatcher: it records what is sent and delivers replies.
type fakeFleet struct {
	mu       sync.Mutex
	handlers map[string]fleet.Handler
	watchers []fleet.Watcher
	sent     []sent
	offline  map[string]bool
}

func (f *fakeFleet) AddQueue(fleet.Queue) {}
func (f *fakeFleet) Kick()                {}
func (f *fakeFleet) Send(machine, msgType string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offline[machine] {
		return fleet.ErrNoLink
	}
	f.sent = append(f.sent, sent{machine, msgType, payload})
	return nil
}
func (f *fakeFleet) Reply(context.Context, fleet.Link, string, any) error { return nil }
func (f *fakeFleet) ReplyFrame(context.Context, fleet.Link, []byte) error { return nil }
func (f *fakeFleet) Handle(msgType string, h fleet.Handler)               { f.handlers[msgType] = h }
func (f *fakeFleet) HandleFrame(byte, fleet.FrameHandler)                 {}
func (f *fakeFleet) Watch(_ string, w fleet.Watcher)                      { f.watchers = append(f.watchers, w) }
func (f *fakeFleet) Machine(_ context.Context, id string) (fleet.Machine, bool) {
	return fleet.Machine{ID: id, Name: "box-" + id}, true
}

func (f *fakeFleet) take() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

func (f *fakeFleet) deliver(t *testing.T, machine, msgType string, payload any) {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	f.handlers[msgType](context.Background(), fleet.Link{Machine: machine, Seq: 1}, env)
}

// fakeMachines knows one machine, "box" (m-1), and its fleet key.
type fakeMachines struct{ key string }

func (f fakeMachines) Machine(_ context.Context, ref string) (fleet.Machine, error) {
	if ref == "box" || ref == "m-1" {
		return fleet.Machine{ID: "m-1", Name: "box"}, nil
	}
	return fleet.Machine{}, fmt.Errorf("%w: machine %s", githost.ErrNotFound, ref)
}

func (f fakeMachines) ByKey(_ context.Context, fp string) (fleet.Machine, bool, error) {
	if fp != "" && fp == f.key {
		return fleet.Machine{ID: "m-1", Name: "box"}, true, nil
	}
	return fleet.Machine{}, false, nil
}

type mirrorWorld struct {
	*world
	fleet *fakeFleet
	blobs *blob.Disk
	root  string
	key   ssh.PublicKey
}

func newMirrorWorld(t *testing.T) *mirrorWorld {
	t.Helper()
	disk, err := blob.NewDisk(filepath.Join(t.TempDir(), "blobs"), 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	machineKey, _ := ssh.NewPublicKey(pub)
	ff := &fakeFleet{handlers: map[string]fleet.Handler{}, offline: map[string]bool{}}
	w := newWorld(t, func(d *githost.Deps) {
		d.Fleet, d.Machines, d.Blobs = ff, fakeMachines{key: ssh.FingerprintSHA256(machineKey)}, disk
	})
	events.On(w.bus, "githost.mirror-pushed-refs", w.svc.OnRefsUpdated)
	return &mirrorWorld{world: w, fleet: ff, blobs: disk, root: t.TempDir(), key: machineKey}
}

// apply plays the machine: it runs syred's mirror sync on the message sent to m-1,
// downloading only what the hub admits, and delivers the answer.
func (m *mirrorWorld) apply(t *testing.T, msg protocol.GitMirror) protocol.GitMirrorSynced {
	t.Helper()
	download := func(ctx context.Context, scope, digest, dst string) (int64, error) {
		if !m.svc.AcceptsDownload(ctx, "m-1", scope, blob.Digest(digest)) {
			return 0, errors.New("refused")
		}
		r, info, err := m.blobs.Get(ctx, blob.Digest(digest))
		if err != nil {
			return 0, err
		}
		defer r.Close()
		f, err := os.Create(dst)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		_, err = io.Copy(f, r)
		return info.Size, err
	}
	res := wgithost.Mirror(context.Background(), m.root, msg, download)
	m.fleet.deliver(t, "m-1", protocol.MsgGitMirrorSynced, res)
	return res
}

func (m *mirrorWorld) mirrorMsg(t *testing.T) protocol.GitMirror {
	t.Helper()
	got := m.fleet.take()
	if len(got) != 1 || got[0].machine != "m-1" || got[0].msgType != protocol.MsgGitMirror {
		t.Fatalf("sent %+v", got)
	}
	return got[0].payload.(protocol.GitMirror)
}

func (m *mirrorWorld) state(t *testing.T) githost.MirrorView {
	t.Helper()
	v, ok, err := m.svc.Mirror(context.Background(), "repo-1")
	if err != nil || !ok {
		t.Fatalf("mirror: %v %v", ok, err)
	}
	return v
}

// A hosted repo mirrored to a machine: the first sync carries everything, each push an
// incremental bundle; the machine downloads only its own pending bundle; a mirror that
// lost its copy is sent everything; an answer a newer sync replaced is ignored; a machine
// that was offline gets its sync when it links.
func TestMirrorFollowsPushes(t *testing.T) {
	m := newMirrorWorld(t)
	ctx := context.Background()
	work := filepath.Join(t.TempDir(), "work")
	mustGit(t, t.TempDir(), "clone", "-q", m.url(t, personToken), work)
	first := commit(t, work, "README.md", "hello\n")
	mustGit(t, work, "push", "-q", "origin", "main")
	m.events(t)

	if _, _, err := m.svc.SetMirror(ctx, "repo-1", "nobody"); !errors.Is(err, githost.ErrNotFound) {
		t.Fatalf("an unknown machine: %v", err)
	}
	v, ok, err := m.svc.SetMirror(ctx, "repo-1", "box")
	if err != nil || !ok || v.MachineID != "m-1" || v.State != githost.MirrorPending || v.Machine != "box-m-1" {
		t.Fatalf("set mirror: %+v %v %v", v, ok, err)
	}
	msg := m.mirrorMsg(t)
	if msg.Bundle == nil || msg.Dir != "p7qk3m/r8x2k1.git" || msg.Head != "main" || msg.Refs["refs/heads/main"] != first {
		t.Fatalf("first sync %+v", msg)
	}
	if ds, _ := m.svc.ReferencedDigests(ctx); len(ds) != 1 || string(ds[0]) != msg.Bundle.Digest {
		t.Fatalf("pending bundles %v", ds)
	}
	if m.svc.AcceptsDownload(ctx, "m-2", msg.SyncID, blob.Digest(msg.Bundle.Digest)) || m.svc.AcceptsDownload(ctx, "m-1", "other", blob.Digest(msg.Bundle.Digest)) {
		t.Fatal("download scope")
	}
	if res := m.apply(t, msg); res.Error != "" {
		t.Fatalf("first sync: %+v", res)
	}
	if v := m.state(t); v.State != githost.MirrorSynced || v.SyncedAt.IsZero() || !strings.HasSuffix(filepath.ToSlash(v.Path), "p7qk3m/r8x2k1.git") {
		t.Fatalf("after the first sync %+v", v)
	}
	mirror := filepath.Join(m.root, "p7qk3m", "r8x2k1.git")

	// A push: an incremental bundle.
	second := commit(t, work, "main.go", "package main\n")
	mustGit(t, work, "push", "-q", "origin", "main")
	m.events(t)
	msg = m.mirrorMsg(t)
	if msg.Bundle == nil || msg.Refs["refs/heads/main"] != second {
		t.Fatalf("second sync %+v", msg)
	}
	if res := m.apply(t, msg); res.Error != "" || mustGit(t, mirror, "rev-parse", "main") != second {
		t.Fatalf("second sync: %+v", res)
	}
	// The same refs again (a redelivered event): nothing is sent.
	if err := m.svc.OnRefsUpdated(ctx, events.Meta{}, githost.RefsUpdated{RepoID: "repo-1"}); err != nil {
		t.Fatal(err)
	}
	if got := m.fleet.take(); len(got) != 0 {
		t.Fatalf("a synced mirror was sent %+v", got)
	}

	// The machine lost its copy: the incremental bundle fails, and everything is sent.
	if err := os.RemoveAll(mirror); err != nil {
		t.Fatal(err)
	}
	third := commit(t, work, "b.go", "package main\n")
	mustGit(t, work, "push", "-q", "origin", "main")
	m.events(t)
	if res := m.apply(t, m.mirrorMsg(t)); !res.Missing {
		t.Fatalf("a lost mirror: %+v", res)
	}
	msg = m.mirrorMsg(t)
	if res := m.apply(t, msg); res.Error != "" || mustGit(t, mirror, "rev-parse", "main") != third || m.state(t).State != githost.MirrorSynced {
		t.Fatalf("resent everything: %+v %+v", res, m.state(t))
	}

	// Two pushes in a row: the answer to the first is ignored, the second's counts.
	mustGit(t, work, "push", "-q", "origin", "main:side")
	m.events(t)
	older := m.mirrorMsg(t)
	mustGit(t, work, "push", "-q", "origin", ":side")
	m.events(t)
	newer := m.mirrorMsg(t)
	m.apply(t, older)
	if v := m.state(t); v.State != githost.MirrorPending {
		t.Fatalf("a replaced sync's answer counted: %+v", v)
	}
	if res := m.apply(t, newer); res.Error != "" || m.state(t).State != githost.MirrorSynced {
		t.Fatalf("newer: %+v", res)
	}

	// Offline: the push leaves the mirror pending; linking sends it.
	m.fleet.mu.Lock()
	m.fleet.offline["m-1"] = true
	m.fleet.mu.Unlock()
	fourth := commit(t, work, "c.go", "package main\n")
	mustGit(t, work, "push", "-q", "origin", "main")
	m.events(t)
	if v := m.state(t); v.State != githost.MirrorPending || v.RequestedAt.IsZero() {
		t.Fatalf("offline: %+v", v)
	}
	m.fleet.mu.Lock()
	m.fleet.offline["m-1"] = false
	m.fleet.mu.Unlock()
	for _, w := range m.fleet.watchers {
		if w.Linked != nil {
			w.Linked(ctx, fleet.Link{Machine: "m-1", Seq: 2}, nil)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	var got []sent
	for len(got) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		got = m.fleet.take()
	}
	if len(got) != 1 {
		t.Fatalf("nothing sent on link: %+v", got)
	}
	if res := m.apply(t, got[0].payload.(protocol.GitMirror)); res.Error != "" || mustGit(t, mirror, "rev-parse", "main") != fourth {
		t.Fatalf("after linking: %+v", res)
	}
	if v := m.state(t); v.State != githost.MirrorSynced || v.Error != "" {
		t.Fatalf("after linking: %+v", v)
	}

	// Stop mirroring: the copy stays, the record goes.
	if _, ok, err := m.svc.SetMirror(ctx, "repo-1", ""); err != nil || ok {
		t.Fatalf("clear: %v %v", ok, err)
	}
	if _, ok, _ := m.svc.Mirror(ctx, "repo-1"); ok {
		t.Fatal("still mirrored")
	}
}

// People's SSH keys: added from an authorized_keys line, found by fingerprint, removed;
// weak, odd or duplicate keys and a machine's fleet key are refused; a machine signs in
// with its fleet key.
func TestSSHKeys(t *testing.T) {
	m := newMirrorWorld(t)
	ctx := context.Background()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	key, _ := ssh.NewPublicKey(pub)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " bryan@laptop"
	k, err := m.svc.AddSSHKey(ctx, "", line, "bryan")
	if err != nil || k.Name != "bryan@laptop" || k.Fingerprint != ssh.FingerprintSHA256(key) || strings.Contains(k.PublicKey, "laptop") {
		t.Fatalf("add: %+v %v", k, err)
	}
	if _, err := m.svc.AddSSHKey(ctx, "again", line, "bryan"); !errors.Is(err, githost.ErrInvalid) {
		t.Fatalf("duplicate: %v", err)
	}
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	smallKey, _ := ssh.NewPublicKey(&small.PublicKey)
	for _, bad := range []string{"", "not a key", string(ssh.MarshalAuthorizedKey(smallKey)), `command="x" ` + line,
		line + "\n" + line, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(m.key)))} {
		if _, err := m.svc.AddSSHKey(ctx, "x", bad, "bryan"); !errors.Is(err, githost.ErrInvalid) {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
	p, err := m.svc.PrincipalForKey(ctx, ssh.FingerprintSHA256(key))
	if err != nil || p.Kind != hubapi.PrincipalPerson || p.Name != "ssh key bryan@laptop" {
		t.Fatalf("person: %+v %v", p, err)
	}
	if p, err := m.svc.PrincipalForKey(ctx, ssh.FingerprintSHA256(m.key)); err != nil || p.Kind != hubapi.PrincipalMachine || p.MachineID != "m-1" {
		t.Fatalf("machine: %+v %v", p, err)
	}
	if _, err := m.svc.PrincipalForKey(ctx, "SHA256:nope"); !errors.Is(err, hubapi.ErrUnauthorized) {
		t.Fatalf("unknown: %v", err)
	}
	list, _ := m.svc.ListSSHKeys(ctx)
	if len(list) != 1 || list[0].LastUsedAt.IsZero() {
		t.Fatalf("list %+v", list)
	}
	if _, err := m.svc.DeleteSSHKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.PrincipalForKey(ctx, ssh.FingerprintSHA256(key)); !errors.Is(err, hubapi.ErrUnauthorized) {
		t.Fatalf("after delete: %v", err)
	}
}
