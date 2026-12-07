package worker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transfer/stage"
	"github.com/BryanSant/syre/internal/transferkey"
)

const (
	recvHub  = "hub1"
	recvFrom = "01890a5d-ac96-774b-bcce-b302099a8111"
	recvTo   = "01890a5d-ac96-774b-bcce-b302099a8222"
)

// receiveFixture is a receiving daemon's state dir (its identity and the pinned hub
// key), the hub's signing key and the sender's daemon key.
type receiveFixture struct {
	state     string
	hubKey    ed25519.PrivateKey
	senderPub string
}

func newReceiveFixture(t *testing.T) receiveFixture {
	t.Helper()
	f := receiveFixture{state: t.TempDir()}
	if _, err := transferkey.LoadOrCreate(f.state, recvTo); err != nil {
		t.Fatal(err)
	}
	pub, sk, _ := ed25519.GenerateKey(nil)
	f.hubKey = sk
	if err := transferkey.SaveHubKey(f.state, recvHub, transferkey.EncodeHubKey(pub)); err != nil {
		t.Fatal(err)
	}
	sp, err := transferkey.LoadOrCreate(t.TempDir(), recvFrom)
	if err != nil {
		t.Fatal(err)
	}
	f.senderPub = sp
	return f
}

func (f receiveFixture) grant(t *testing.T, mod func(*protocol.TransferGrant)) protocol.SignedTransferGrant {
	t.Helper()
	now := time.Now().UTC()
	id := ids.UUID()
	g := protocol.TransferGrant{TransferID: id, HubID: recvHub, From: recvFrom, To: recvTo,
		SenderKey: transferkey.Fingerprint(f.senderPub), Kind: protocol.TransferKindFiles, Encoding: protocol.TransferEncodingZstd,
		Dest: "worktree-" + id, MaxBytes: 1 << 20, IssuedAt: now, NotAfter: now.Add(5 * time.Minute)}
	if mod != nil {
		mod(&g)
	}
	sg, err := transferkey.Sign(f.hubKey, g)
	if err != nil {
		t.Fatal(err)
	}
	return sg
}

func (f receiveFixture) opts() ReceiveOptions {
	return ReceiveOptions{StateDir: f.state, From: recvFrom, Forced: true,
		PeerKey: func(hubID, peer string) (string, error) {
			if hubID == recvHub && peer == recvFrom {
				return f.senderPub, nil
			}
			return "", nil
		}}
}

// session runs one syred receive with hello and then body on stdin, returning the
// lines it answered.
func session(t *testing.T, o ReceiveOptions, hello any, body []byte) ([]receiveReply, error) {
	t.Helper()
	line, _ := json.Marshal(hello)
	in := io.MultiReader(bytes.NewReader(append(line, '\n')), bytes.NewReader(body))
	var out bytes.Buffer
	err := RunReceive(context.Background(), o, in, &out)
	var replies []receiveReply
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var r receiveReply
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			t.Fatalf("not a reply line: %q", sc.Text())
		}
		replies = append(replies, r)
	}
	return replies, err
}

func worktreeTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := strings.Repeat("compressible worktree data\n", 2000)
	_ = tw.WriteHeader(&tar.Header{Name: "notes.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(body))
	_ = tw.Close()
	return buf.Bytes()
}

func zstdOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, _ := encoding.NewWriter(&buf, protocol.TransferEncodingZstd, 0)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func TestReceiveStagesAGrantedTransfer(t *testing.T) {
	f := newReceiveFixture(t)
	tb := worktreeTar(t)
	enc := zstdOf(t, tb)
	sg := f.grant(t, nil)
	replies, err := session(t, f.opts(), receiveHello{Grant: &sg}, enc)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 2 || !replies[0].Accepted || replies[1].Receipt == nil || !replies[1].Receipt.OK {
		t.Fatalf("replies %+v", replies)
	}
	rec := replies[1].Receipt
	sum := sha256.Sum256(tb)
	if rec.DecodedBytes != int64(len(tb)) || rec.EncodedBytes != int64(len(enc)) || rec.SHA256 != hex.EncodeToString(sum[:]) || rec.Path != protocol.TransferPathDirect {
		t.Fatalf("receipt %+v (tar %d, zstd %d)", rec, len(tb), len(enc))
	}
	if rec.EncodedBytes >= rec.DecodedBytes {
		t.Fatalf("the worktree went uncompressed: %d encoded, %d decoded", rec.EncodedBytes, rec.DecodedBytes)
	}
}

// Every refusal answers before any data is read, and stages nothing.
func TestReceiveRefusesBadGrants(t *testing.T) {
	f := newReceiveFixture(t)
	_, otherHub, _ := ed25519.GenerateKey(nil)
	cases := []struct {
		name  string
		sg    func() protocol.SignedTransferGrant
		opts  func(ReceiveOptions) ReceiveOptions
		want  error
		wants string
	}{
		{name: "signed by another key", sg: func() protocol.SignedTransferGrant {
			g := f
			g.hubKey = otherHub
			return g.grant(t, nil)
		}, want: transferkey.ErrBadSignature},
		{name: "expired", sg: func() protocol.SignedTransferGrant {
			return f.grant(t, func(g *protocol.TransferGrant) {
				g.IssuedAt = time.Now().Add(-9 * time.Minute)
				g.NotAfter = time.Now().Add(-time.Second)
			})
		}, want: transferkey.ErrExpired},
		{name: "for another receiver", sg: func() protocol.SignedTransferGrant {
			return f.grant(t, func(g *protocol.TransferGrant) { g.To = "01890a5d-ac96-774b-bcce-b302099a8333" })
		}, want: transferkey.ErrWrongReceiver},
		{name: "for another sender", sg: func() protocol.SignedTransferGrant {
			return f.grant(t, func(g *protocol.TransferGrant) { g.From = "01890a5d-ac96-774b-bcce-b302099a8333" })
		}, want: transferkey.ErrWrongSender},
		{name: "for another sender key", sg: func() protocol.SignedTransferGrant {
			return f.grant(t, func(g *protocol.TransferGrant) { g.SenderKey = "SHA256:" + strings.Repeat("A", 43) })
		}, want: transferkey.ErrWrongKey},
		{name: "tampered payload", sg: func() protocol.SignedTransferGrant {
			sg := f.grant(t, nil)
			// The hub never signs this (Sign refuses it); a tampered payload fails the signature.
			raw, _ := json.Marshal(map[string]any{"kind": "bundle", "encoding": "zstd"})
			sg.Payload = string(raw)
			return sg
		}, want: transferkey.ErrMalformed},
		{name: "not a forced command", sg: func() protocol.SignedTransferGrant { return f.grant(t, nil) },
			opts: func(o ReceiveOptions) ReceiveOptions { o.Forced = false; return o }, wants: "forced command"},
		{name: "no peer line for the sender", sg: func() protocol.SignedTransferGrant { return f.grant(t, nil) },
			opts: func(o ReceiveOptions) ReceiveOptions {
				o.PeerKey = func(string, string) (string, error) { return "", nil }
				return o
			}, want: transferkey.ErrWrongKey},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := f.opts()
			if c.opts != nil {
				o = c.opts(o)
			}
			sg := c.sg()
			replies, err := session(t, o, receiveHello{Grant: &sg}, zstdOf(t, worktreeTar(t)))
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			if c.wants != "" && (err == nil || !strings.Contains(err.Error(), c.wants)) {
				t.Fatalf("err %v, want %q", err, c.wants)
			}
			if len(replies) != 1 || replies[0].Accepted || replies[0].Refused == "" {
				t.Fatalf("replies %+v", replies)
			}
			if ents, _ := os.ReadDir(stage.Dir(f.state)); len(ents) != 0 {
				t.Fatalf("staged %v", ents)
			}
		})
	}
}

func TestReceiveSpendsAGrantOnce(t *testing.T) {
	f := newReceiveFixture(t)
	enc := zstdOf(t, worktreeTar(t))
	sg := f.grant(t, nil)
	if _, err := session(t, f.opts(), receiveHello{Grant: &sg}, enc); err != nil {
		t.Fatal(err)
	}
	replies, err := session(t, f.opts(), receiveHello{Grant: &sg}, enc)
	if !errors.Is(err, transferkey.ErrUsed) || len(replies) != 1 || replies[0].Accepted {
		t.Fatalf("reuse: %v %+v", err, replies)
	}
}

// The cap and the encoding come from the grant only: a stream over the cap, or one
// encoded otherwise than the grant says, fails after acceptance and stages nothing.
func TestReceiveEnforcesTheGrantsCapAndEncoding(t *testing.T) {
	tb := worktreeTar(t)
	cases := []struct {
		name string
		mod  func(*protocol.TransferGrant)
		body []byte
		want error
	}{
		{"over the cap", func(g *protocol.TransferGrant) { g.MaxBytes = int64(len(tb)) - 1 }, zstdOf(t, tb), encoding.ErrTooLarge},
		{"zstd grant, plain tar", nil, tb, encoding.ErrCorrupt},
		{"none grant, zstd stream", func(g *protocol.TransferGrant) { g.Encoding = protocol.TransferEncodingNone }, zstdOf(t, tb), stage.ErrBadTar},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newReceiveFixture(t)
			sg := f.grant(t, c.mod)
			replies, err := session(t, f.opts(), receiveHello{Grant: &sg}, c.body)
			if !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			if len(replies) != 2 || !replies[0].Accepted || replies[1].Receipt == nil || replies[1].Receipt.OK {
				t.Fatalf("replies %+v", replies)
			}
			if ents, _ := os.ReadDir(stage.Dir(f.state)); len(ents) != 0 {
				t.Fatalf("staged %v", ents)
			}
		})
	}
}

func TestReceiveProbe(t *testing.T) {
	f := newReceiveFixture(t)
	replies, err := session(t, f.opts(), receiveHello{Probe: true, HubID: recvHub, To: recvTo}, nil)
	if err != nil || len(replies) != 1 || !replies[0].Probe {
		t.Fatalf("probe: %v %+v", err, replies)
	}
	replies, err = session(t, f.opts(), receiveHello{Probe: true, HubID: recvHub, To: recvFrom}, nil)
	if !errors.Is(err, transferkey.ErrWrongReceiver) || replies[0].Probe {
		t.Fatalf("probe for another receiver: %v %+v", err, replies)
	}
}

// A receiver whose clock is minutes off checks the grant on the hub's time, from the
// offset the daemon saved (SYR-Q73K8): a fresh grant is accepted, an expired one is
// still refused. Without a saved offset the local clock decides, and is wrong.
func TestReceiveChecksGrantsOnHubTime(t *testing.T) {
	for _, c := range []struct {
		name     string
		skew     time.Duration // local minus hub
		unskewed error         // the refusal on the local clock alone
	}{
		{"10 minutes fast", 10 * time.Minute, transferkey.ErrExpired},
		{"10 minutes slow", -10 * time.Minute, transferkey.ErrNotYetValid},
		{"2 minutes slow", -2*time.Minute - 5*time.Second, transferkey.ErrNotYetValid},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReceiveFixture(t)
			enc := zstdOf(t, worktreeTar(t))
			o := f.opts()
			o.Now = func() time.Time { return time.Now().Add(c.skew) }

			sg := f.grant(t, nil)
			if _, err := session(t, o, receiveHello{Grant: &sg}, enc); !errors.Is(err, c.unskewed) {
				t.Fatalf("on the local clock: err %v, want %v", err, c.unskewed)
			}

			if err := clockskew.Save(f.state, clockskew.Saved{HubID: recvHub, OffsetMS: (-c.skew).Milliseconds(), MeasuredAt: o.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			sg = f.grant(t, nil)
			replies, err := session(t, o, receiveHello{Grant: &sg}, enc)
			if err != nil || len(replies) != 2 || !replies[0].Accepted {
				t.Fatalf("on hub time: %v %+v", err, replies)
			}

			expired := f.grant(t, func(g *protocol.TransferGrant) {
				g.IssuedAt = time.Now().Add(-9 * time.Minute)
				g.NotAfter = time.Now().Add(-time.Second)
			})
			if _, err := session(t, o, receiveHello{Grant: &expired}, enc); !errors.Is(err, transferkey.ErrExpired) {
				t.Fatalf("expired grant on hub time: err %v", err)
			}
		})
	}
}
