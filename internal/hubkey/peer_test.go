package hubkey

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const peerPub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl syre-peer:x"

func peer(id string) PeerEntry {
	return PeerEntry{HubID: "hub1", PeerID: id, PublicKey: peerPub, Exe: "/home/me/.local/bin/syred", GOOS: "linux"}
}

func TestPeerLineIsRestrictedToReceive(t *testing.T) {
	got := PeerLine(peer(idA))
	want := `command="/home/me/.local/bin/syred receive --from=` + idA + `",no-pty,no-agent-forwarding,no-port-forwarding,no-X11-forwarding ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl syre-peer:` + idA + `@hub1`
	if got != want {
		t.Fatalf("line =\n%s\nwant\n%s", got, want)
	}
	e := peer(idA)
	e.Exe = "/opt/my apps/syred"
	if l := PeerLine(e); !strings.HasPrefix(l, `command="'/opt/my apps/syred' receive --from=`) || PeerKey(l, "hub1", idA) != strings.Join(strings.Fields(peerPub)[:2], " ") {
		t.Fatalf("line with a space = %s (key %q)", l, PeerKey(l, "hub1", idA))
	}
}

// A daemon with its own state dir names it in the forced command; re-keying keeps
// it, and a dir that would need shell quoting is refused.
func TestPeerLineNamesANonDefaultStateDir(t *testing.T) {
	e := peer(idA)
	e.StateDir = "/var/tmp/syre-m32p9/state-b"
	l := PeerLine(e)
	if !strings.HasPrefix(l, `command="/home/me/.local/bin/syred receive --from=`+idA+` --state-dir=/var/tmp/syre-m32p9/state-b",`) ||
		PeerKey(l, "hub1", idA) != strings.Join(strings.Fields(peerPub)[:2], " ") {
		t.Fatalf("line = %s", l)
	}
	got, changed, err := SyncPeers(l+"\n", "hub1", e.Exe, "linux", e.StateDir, map[string]string{idA: pub2})
	if err != nil || !changed || !strings.Contains(got, "--state-dir=/var/tmp/syre-m32p9/state-b") || PeerKey(got, "hub1", idA) != strings.Join(strings.Fields(pub2)[:2], " ") {
		t.Fatalf("sync: %v %v\n%s", changed, err, got)
	}
	for _, bad := range []string{"/my state", "/a;rm -rf", `/a"b`, "/a$(x)"} {
		e.StateDir = bad
		if _, err := AddPeer("", e); err == nil {
			t.Fatalf("state dir %q accepted", bad)
		}
	}
}

func TestAddPeerReplacesItsOwnLineOnly(t *testing.T) {
	base, _ := Add("ssh-ed25519 AAAAuser me@laptop\n", entry(idA))
	one, err := AddPeer(base, peer(idA))
	if err != nil || !strings.HasPrefix(one, base) || len(Peers(one, "hub1")) != 1 {
		t.Fatalf("add: %v\n%s", err, one)
	}
	if again, _ := AddPeer(one, peer(idA)); again != one {
		t.Fatal("adding the same line again changed the file")
	}
	both, _ := AddPeer(one, peer(idB))
	if got := Peers(both, "hub1"); len(got) != 2 {
		t.Fatalf("peers = %v", got)
	}
	// A rotated key replaces A's line in place.
	rot := peer(idA)
	rot.PublicKey = pub2
	rekeyed, _ := AddPeer(both, rot)
	if PeerKey(rekeyed, "hub1", idA) != strings.Join(strings.Fields(pub2)[:2], " ") || strings.Count(rekeyed, "syre-peer:"+idA) != 1 {
		t.Fatalf("rekeyed:\n%s", rekeyed)
	}
	if PeerKey(rekeyed, "hub1", idB) != strings.Join(strings.Fields(peerPub)[:2], " ") {
		t.Fatal("B's line changed")
	}
	// The hub's attach line is not a peer line, and another hub's peers are not ours.
	if !strings.Contains(rekeyed, Marker("hub1")) || len(Peers(rekeyed, "hub2")) != 0 {
		t.Fatalf("attach line or hub scoping:\n%s", rekeyed)
	}
	if _, err := AddPeer("", PeerEntry{HubID: "hub1", PeerID: "nope", PublicKey: peerPub, Exe: "/k"}); err == nil {
		t.Fatal("invalid peer id accepted")
	}
	if _, err := AddPeer("", PeerEntry{HubID: "hub1", PeerID: idA, PublicKey: peerPub, Exe: "/k\"; sh"}); err == nil {
		t.Fatal("quote in exe accepted")
	}
}

func TestSyncPeersPrunesAndRekeysButNeverAdds(t *testing.T) {
	c, _ := AddPeer("", peer(idA))
	c, _ = AddPeer(c, peer(idB))
	idC := "01890a5d-ac96-774b-bcce-b302099a8059"
	// A rotated, B is gone from the fleet, C is new (no line is added for it).
	got, changed, err := SyncPeers(c, "hub1", "/home/me/.local/bin/syred", "linux", "", map[string]string{idA: pub2, idC: peerPub})
	if err != nil || !changed {
		t.Fatalf("sync: %v %v", changed, err)
	}
	if p := Peers(got, "hub1"); len(p) != 1 || p[0] != idA {
		t.Fatalf("peers after sync = %v\n%s", p, got)
	}
	if !sameKey(PeerKey(got, "hub1", idA), pub2) {
		t.Fatal("A not re-keyed")
	}
	if same, changed, _ := SyncPeers(got, "hub1", "/home/me/.local/bin/syred", "linux", "", map[string]string{idA: pub2}); changed || same != got {
		t.Fatal("a second sync must be a no-op")
	}
}

func TestUninstallDropsPeerLinesWithTheHubLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses $HOME")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := Install(entry(idA)); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(entry(idB)); err != nil {
		t.Fatal(err)
	}
	path, changed, err := InstallPeer(peer(idB))
	if err != nil || !changed {
		t.Fatalf("install peer: %v %v", changed, err)
	}
	if k, _ := LocalPeerKey("hub1", idB); k == "" {
		t.Fatal("peer key not found")
	}
	// Another syred on the account remains: peer lines stay.
	if _, _, err := Uninstall("hub1", idA); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if len(Peers(string(b), "hub1")) != 1 {
		t.Fatalf("peer line dropped too early:\n%s", b)
	}
	if _, _, err := Uninstall("hub1", idB); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys"))
	if strings.Contains(string(b), "syre-") {
		t.Fatalf("left behind:\n%s", b)
	}
}
