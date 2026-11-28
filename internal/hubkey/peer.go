package hubkey

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Peer lines (SYR-DRQAZ, docs/design/transfer-channel.md): a receiving machine's
// authorized_keys holds one line per peer daemon that may send it data, restricted to
// `syred receive --from=<peer id>` with the same restrictions as the hub's line:
//
//	command="/home/me/.local/bin/syred receive --from=<A id>",no-pty,no-agent-forwarding,no-port-forwarding,no-X11-forwarding ssh-ed25519 AAAA... syre-peer:<A id>@<hub id>
//
// A daemon whose state dir is not the default one adds `--state-dir=<dir>` (SYR-M32P9),
// so the forced command finds that daemon's hub key, ledger and staging dir.
//
// The key alone moves nothing: syred receive also requires a fresh, hub-signed grant
// (internal/transferkey).

// PeerMarkerPrefix starts the comment of every peer line a hub manages.
const PeerMarkerPrefix = "syre-peer:"

// PeerMarker is the comment identifying peerID's line for hubID.
func PeerMarker(hubID, peerID string) string { return PeerMarkerPrefix + peerID + "@" + hubID }

// PeerEntry is one peer daemon's line: the hub that arranged it, the sending peer's
// worker id and daemon public key, and this machine's syred binary and OS. StateDir is
// the receiving daemon's state dir when it is not the default one ("" otherwise).
type PeerEntry struct {
	HubID     string
	PeerID    string
	PublicKey string
	Exe       string
	GOOS      string
	StateDir  string
}

// stateDirRe is what a state dir in a forced command may contain: no quotes, spaces or
// shell characters, so it needs no quoting on any shell.
var stateDirRe = regexp.MustCompile(`^[A-Za-z0-9/\\._:~+-]+$`)

func (e PeerEntry) validate() error {
	if e.StateDir != "" && !stateDirRe.MatchString(e.StateDir) {
		return fmt.Errorf("state dir %q can't go in a forced command", e.StateDir)
	}
	// The attach Entry has the same rules for every shared field.
	return Entry{HubID: e.HubID, PublicKey: e.PublicKey, Exe: e.Exe, GOOS: e.GOOS, WorkerID: e.PeerID}.validate()
}

// ReceiveCommand is the forced command of a peer line: `<exe> receive --from=<peer id>`
// (with `--state-dir=<dir>` when stateDir is set).
func ReceiveCommand(goos, exe, peerID, stateDir string) string {
	cmd := quoteExe(goos, exe) + " receive --from=" + peerID
	if stateDir != "" {
		cmd += " --state-dir=" + stateDir
	}
	return cmd
}

// PeerLine renders a complete peer line.
func PeerLine(e PeerEntry) string {
	f := strings.Fields(e.PublicKey)
	cmd := strings.ReplaceAll(ReceiveCommand(e.GOOS, e.Exe, strings.ToLower(e.PeerID), e.StateDir), `"`, `\"`)
	return `command="` + cmd + `",` + Options + " " + f[0] + " " + f[1] + " " + PeerMarker(e.HubID, strings.ToLower(e.PeerID))
}

// peerOf returns the peer id of hubID's peer line l ("" when l is not one).
func peerOf(l, hubID string) string {
	f := strings.Fields(body(l))
	if len(f) == 0 {
		return ""
	}
	m := f[len(f)-1]
	rest, ok := strings.CutPrefix(m, PeerMarkerPrefix)
	if !ok {
		return ""
	}
	id, hub, ok := strings.Cut(rest, "@")
	if !ok || hub != hubID || !ValidWorkerID(id) {
		return ""
	}
	return id
}

// peerKey is the "ssh-ed25519 AAAA..." key of a peer line: the two fields before
// the marker (the forced command before them may contain spaces).
func peerKey(l string) string {
	f := strings.Fields(body(l))
	if len(f) < 3 {
		return ""
	}
	return f[len(f)-3] + " " + f[len(f)-2]
}

// AddPeer returns content with e's line: a line for the same peer and hub is replaced
// in place (a rotated key or a moved binary), else the line is appended. Every other
// line is kept byte for byte; adding an identical line returns content unchanged.
func AddPeer(content string, e PeerEntry) (string, error) {
	if err := e.validate(); err != nil {
		return "", err
	}
	peer := strings.ToLower(e.PeerID)
	lines := splitLines(content)
	eol := fileEOL(lines)
	want := PeerLine(e)
	out := make([]string, 0, len(lines)+1)
	placed := false
	for _, l := range lines {
		if peerOf(l, e.HubID) != peer {
			out = append(out, l)
			continue
		}
		if placed {
			continue // a duplicate line for the same peer
		}
		placed = true
		t := terminator(l)
		if t == "" {
			t = eol
		}
		out = append(out, want+t)
	}
	if !placed {
		if n := len(out); n > 0 && terminator(out[n-1]) == "" {
			out[n-1] += eol
		}
		out = append(out, want+eol)
	}
	return strings.Join(out, ""), nil
}

// RemovePeers drops hubID's peer lines whose peer drop reports true (all of hubID's
// peer lines when drop is nil). It reports whether anything changed.
func RemovePeers(content, hubID string, drop func(peerID string) bool) (string, bool) {
	if !ValidHubID(hubID) {
		return content, false
	}
	lines := splitLines(content)
	out := make([]string, 0, len(lines))
	changed := false
	for _, l := range lines {
		if p := peerOf(l, hubID); p != "" && (drop == nil || drop(p)) {
			changed = true
			continue
		}
		out = append(out, l)
	}
	if !changed {
		return content, false
	}
	return strings.Join(out, ""), true
}

// SyncPeers re-keys and prunes hubID's peer lines to match keys (peer id to public
// key, the hub's current list): a line for a peer missing from keys goes, a line whose
// key differs gets the current one. It never adds a line (lines are added on a pair's
// first transfer). exe, goos and stateDir render re-keyed lines.
func SyncPeers(content, hubID, exe, goos, stateDir string, keys map[string]string) (string, bool, error) {
	if !ValidHubID(hubID) {
		return content, false, errors.New("invalid hub id")
	}
	out, changed := RemovePeers(content, hubID, func(p string) bool { return keys[p] == "" })
	for _, p := range Peers(out, hubID) {
		if sameKey(PeerKey(out, hubID, p), keys[p]) {
			continue
		}
		next, err := AddPeer(out, PeerEntry{HubID: hubID, PeerID: p, PublicKey: keys[p], Exe: exe, GOOS: goos, StateDir: stateDir})
		if err != nil {
			return content, false, err
		}
		out, changed = next, true
	}
	return out, changed, nil
}

// sameKey compares two public keys by type and blob, ignoring comments.
func sameKey(a, b string) bool {
	fa, fb := strings.Fields(a), strings.Fields(b)
	return len(fa) >= 2 && len(fb) >= 2 && fa[0] == fb[0] && fa[1] == fb[1]
}

// Peers lists the peer ids hubID has lines for in content, sorted.
func Peers(content, hubID string) []string {
	var out []string
	for _, l := range splitLines(content) {
		if p := peerOf(l, hubID); p != "" {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PeerKey is the public key ("ssh-ed25519 AAAA...") on peerID's line for hubID, or "".
func PeerKey(content, hubID, peerID string) string {
	for _, l := range splitLines(content) {
		if peerOf(l, hubID) == strings.ToLower(peerID) {
			return peerKey(l)
		}
	}
	return ""
}

// --- this machine's file ---------------------------------------------------------

// editLocal applies fn to this user's authorized_keys and writes it back when it
// changed, returning the path and whether it did.
func editLocal(fn func(string) (string, bool, error)) (string, bool, error) {
	path, err := localPath()
	if err != nil {
		return "", false, err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return path, false, err
	}
	content, changed, err := fn(string(old))
	if err != nil || !changed {
		return path, false, err
	}
	return path, true, write(path, content)
}

// InstallPeer allows e's peer on this machine and returns the file it changed.
func InstallPeer(e PeerEntry) (string, bool, error) {
	return editLocal(func(old string) (string, bool, error) {
		next, err := AddPeer(old, e)
		return next, err == nil && next != old, err
	})
}

// UninstallPeers removes hubID's peer lines whose peer drop reports true (all when nil).
func UninstallPeers(hubID string, drop func(string) bool) (string, bool, error) {
	return editLocal(func(old string) (string, bool, error) {
		next, changed := RemovePeers(old, hubID, drop)
		return next, changed, nil
	})
}

// SyncLocalPeers applies SyncPeers to this machine's file.
func SyncLocalPeers(hubID, exe, goos, stateDir string, keys map[string]string) (string, bool, error) {
	return editLocal(func(old string) (string, bool, error) {
		return SyncPeers(old, hubID, exe, goos, stateDir, keys)
	})
}

// LocalPeerKey is the key this machine's file allows for peerID under hubID ("" if none).
func LocalPeerKey(hubID, peerID string) (string, error) {
	path, err := localPath()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return PeerKey(string(b), hubID, peerID), nil
}
