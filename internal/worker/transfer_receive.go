package worker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/stage"
	"github.com/BryanSant/syre/internal/transferkey"
)

// syred receive (SYR-M32P9): the forced command of a peer line, run by sshd when a peer
// daemon connects with its transfer key. The session is line framed at the start, then
// raw:
//
//	sender → stdin:  one JSON line (receiveHello: a signed grant, or a probe)
//	stdout → sender: one JSON line (receiveReply: accepted, refused or probe ok)
//	sender → stdin:  the encoded stream, to EOF (only after "accepted")
//	stdout → sender: one JSON line with the receipt
//
// The grant is checked (hub signature, this receiver, the --from sender and the key on
// its peer line, expiry) and spent in the ledger before a byte of data is read; the
// encoding and byte cap come only from the verified grant, and the data goes only to
// the grant's staging name in this daemon's staging dir.

// maxHelloLine bounds the first line a sender may send.
const maxHelloLine = 64 << 10

// receiveHello is the sender's first line.
type receiveHello struct {
	Grant *protocol.SignedTransferGrant `json:"grant,omitzero"`
	// Probe asks only whether this sender could send to receiver To under hub HubID.
	Probe bool   `json:"probe,omitzero"`
	HubID string `json:"hub_id,omitempty"`
	To    string `json:"to,omitempty"`
}

// receiveReply is a line the receiver sends.
type receiveReply struct {
	Accepted bool                      `json:"accepted,omitzero"`
	Probe    bool                      `json:"probe,omitzero"`
	Refused  string                    `json:"refused,omitempty"`
	Receipt  *protocol.TransferReceipt `json:"receipt,omitzero"`
}

// ReceiveOptions configure one syred receive.
type ReceiveOptions struct {
	StateDir string // the receiving daemon's state dir
	From     string // --from: the sender the peer line names
	// OriginalCommand is SSH_ORIGINAL_COMMAND; Forced reports that sshd ran this as a
	// forced command (the variable is set). A login with another key that types
	// `syred receive` is refused.
	Forced bool
	// PeerKey finds the key of the peer line that let the sender in (tests replace it).
	PeerKey func(hubID, peerID string) (string, error)
	Now     func() time.Time
}

// ReceiveStateDir is the state dir syred receive uses: dir (the peer line's
// --state-dir) or the default one.
func ReceiveStateDir(dir string) string {
	if strings.TrimSpace(dir) != "" {
		return dir
	}
	return defaultStateDir()
}

// RunReceive serves one syred receive session on in/out.
func RunReceive(ctx context.Context, o ReceiveOptions, in io.Reader, out io.Writer) error {
	reply := func(r receiveReply) error {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = out.Write(append(b, '\n'))
		return err
	}
	refuse := func(err error) error {
		_ = reply(receiveReply{Refused: err.Error()})
		return err
	}
	if !o.Forced {
		return refuse(errors.New("syred receive only runs as the forced command of a peer line"))
	}
	if !hubkey.ValidWorkerID(o.From) {
		return refuse(fmt.Errorf("invalid --from %q", o.From))
	}
	if strings.TrimSpace(o.StateDir) == "" {
		return refuse(errors.New("no state directory"))
	}
	if o.PeerKey == nil {
		o.PeerKey = hubkey.LocalPeerKey
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	br := bufio.NewReaderSize(in, 64<<10)
	line, err := readHelloLine(br)
	if err != nil {
		return refuse(err)
	}
	var h receiveHello
	if err := json.Unmarshal(line, &h); err != nil {
		return refuse(transferkey.ErrMalformed)
	}
	if h.Probe {
		if err := receiverKnows(o, h.HubID, h.To); err != nil {
			return refuse(err)
		}
		return reply(receiveReply{Probe: true})
	}
	if h.Grant == nil {
		return refuse(transferkey.ErrMalformed)
	}
	g, err := verifyReceivedGrant(o, *h.Grant, now())
	if err != nil {
		return refuse(err)
	}
	if _, err := stage.CheckSpace(o.StateDir, g.MaxBytes); err != nil {
		return refuse(err)
	}
	if err := transferkey.LedgerFor(o.StateDir).Spend(g, now()); err != nil {
		return refuse(err)
	}
	if err := reply(receiveReply{Accepted: true}); err != nil {
		return err
	}
	rec, err := stage.Receive(ctx, o.StateDir, g, protocol.TransferPathDirect, br)
	if err != nil {
		rec.OK, rec.Error = false, err.Error()
	}
	if rerr := reply(receiveReply{Receipt: &rec}); rerr != nil && err == nil {
		err = rerr
	}
	return err
}

// readHelloLine reads the first line, at most maxHelloLine bytes.
func readHelloLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		if err != nil {
			return nil, fmt.Errorf("read the grant: %w", err)
		}
		line = append(line, chunk...)
		if len(line) > maxHelloLine {
			return nil, transferkey.ErrMalformed
		}
		if !isPrefix {
			return line, nil
		}
	}
}

// receiverKnows checks that this state dir holds daemon to's identity, the hub's grant
// key and a peer line for the sender: what a real transfer would need.
func receiverKnows(o ReceiveOptions, hubID, to string) error {
	if !hubkey.ValidHubID(hubID) || !hubkey.ValidWorkerID(to) {
		return transferkey.ErrMalformed
	}
	if _, err := os.Stat(transferkey.DaemonKeyPath(o.StateDir, to)); err != nil {
		return transferkey.ErrWrongReceiver
	}
	if _, err := transferkey.LoadHubKey(o.StateDir, hubID); err != nil {
		return transferkey.ErrBadSignature
	}
	if k, err := o.PeerKey(hubID, o.From); err != nil || k == "" {
		return transferkey.ErrWrongKey
	}
	return nil
}

// verifyReceivedGrant checks sg for the direct path: the hub key this daemon pinned for
// the grant's hub, a receiver whose identity lives in this state dir, the --from
// sender and the key on that sender's peer line.
func verifyReceivedGrant(o ReceiveOptions, sg protocol.SignedTransferGrant, now time.Time) (protocol.TransferGrant, error) {
	// The hub id picks which pinned key to verify with; it is read before the
	// signature is checked and trusted only once Verify passes.
	var peek protocol.TransferGrant
	raw, err := base64.StdEncoding.DecodeString(sg.Payload)
	if err != nil || json.Unmarshal(raw, &peek) != nil || !hubkey.ValidHubID(peek.HubID) || !hubkey.ValidWorkerID(peek.To) {
		return peek, transferkey.ErrMalformed
	}
	hubKey, err := transferkey.LoadHubKey(o.StateDir, peek.HubID)
	if err != nil {
		return peek, transferkey.ErrBadSignature
	}
	if _, err := os.Stat(transferkey.DaemonKeyPath(o.StateDir, peek.To)); err != nil {
		return peek, transferkey.ErrWrongReceiver
	}
	senderKey, err := o.PeerKey(peek.HubID, o.From)
	if err != nil || senderKey == "" {
		return peek, transferkey.ErrWrongKey
	}
	// The grant's times are the hub's: check them against the hub's clock as the daemon
	// last measured it (SYR-Q73K8), so a machine whose clock is off still accepts a
	// fresh grant and refuses an expired one.
	now = now.Add(clockskew.HubOffset(o.StateDir, peek.HubID, now))
	return transferkey.Verify(sg, transferkey.Expect{HubKey: hubKey, To: peek.To, From: o.From, SenderKey: senderKey, Now: now})
}
