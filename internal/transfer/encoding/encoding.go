// Package encoding encodes and decodes the bytes of one fleet transfer
// (docs/design/transfer-channel.md, "Encoding"). The grant names the encoding:
// files tarballs go through zstd ("none" sends bytes as they are). The sender wraps its stream with NewWriter; the receiver
// wraps what arrives (the ssh stdin after the grant, or the relayed chunks in order)
// with NewReader, which refuses more than the grant's decoded byte cap, an encoded
// stream much larger than that, and zstd frames that ask for a big window.
package encoding

import (
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	"github.com/BryanSant/syre/internal/protocol"
)

// DefaultLevel is the zstd level transfers use. Levels 1 and 2 are klauspost's
// "fastest" encoder and 3 its "default" one. On a tar of this repo
// (BenchmarkCheckoutTarball, Apple M4, one core) level 3 is 4.2x at ~400 MB/s against
// 3.8x at ~435 MB/s; either is far faster than any link a transfer crosses, so the
// smaller stream wins.
const DefaultLevel = 3

// MaxWindow is the zstd window the encoder uses and the largest one the decoder
// accepts, so a frame can't make the receiver hold more history than this.
const MaxWindow = 8 << 20

var (
	// ErrTooLarge means the stream decodes to more than the grant's byte cap, or its
	// encoded form is larger than any honest encoding of that cap.
	ErrTooLarge = errors.New("the transfer is larger than its grant allows")
	// ErrCorrupt means the stream does not decode (or a zstd frame wants a window over
	// MaxWindow).
	ErrCorrupt = errors.New("the transfer stream is corrupt")
	// ErrUnknown means the encoding is not one this syred knows.
	ErrUnknown = errors.New("unknown transfer encoding")
)

// Valid reports whether enc is a known encoding.
func Valid(enc protocol.TransferEncoding) bool {
	switch enc {
	case protocol.TransferEncodingNone, protocol.TransferEncodingZstd:
		return true
	}
	return false
}

// ForKind is the encoding a transfer of kind uses: zstd for file archives ("" for an
// unknown kind).
func ForKind(kind protocol.TransferKind) protocol.TransferEncoding {
	if kind == protocol.TransferKindFiles {
		return protocol.TransferEncodingZstd
	}
	return ""
}

// MaxEncoded is the most encoded bytes a receiver reads for a transfer that decodes to
// at most maxDecoded bytes: maxDecoded itself for none, and zstd's worst-case
// expansion of incompressible data (1/256, plus room for frame and block headers) for
// zstd.
func MaxEncoded(enc protocol.TransferEncoding, maxDecoded int64) int64 {
	if enc == protocol.TransferEncodingZstd {
		return maxDecoded + maxDecoded>>8 + 64<<10
	}
	return maxDecoded
}

// NewWriter returns a writer that encodes into w. Close flushes the encoding; it does
// not close w. level is a zstd level (0 means DefaultLevel) and is ignored for none.
func NewWriter(w io.Writer, enc protocol.TransferEncoding, level int) (io.WriteCloser, error) {
	switch enc {
	case protocol.TransferEncodingNone:
		return nopCloser{w}, nil
	case protocol.TransferEncodingZstd:
		if level <= 0 {
			level = DefaultLevel
		}
		zw, err := zstd.NewWriter(w,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
			zstd.WithWindowSize(MaxWindow))
		if err != nil {
			return nil, err
		}
		return zw, nil
	}
	return nil, fmt.Errorf("%w %q", ErrUnknown, enc)
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// NewReader returns a reader of r's decoded bytes. It fails with ErrTooLarge once the
// decoded bytes pass maxDecoded (exactly maxDecoded is fine) or the encoded bytes pass
// MaxEncoded, and with ErrCorrupt on a stream that doesn't decode. Errors from r itself
// come back unchanged. Close releases the decoder; it does not close r.
func NewReader(r io.Reader, enc protocol.TransferEncoding, maxDecoded int64) (io.ReadCloser, error) {
	if maxDecoded <= 0 {
		return nil, errors.New("a transfer needs a positive byte cap")
	}
	src := &capReader{r: r, left: MaxEncoded(enc, maxDecoded)}
	switch enc {
	case protocol.TransferEncodingNone:
		return &decodedReader{r: src, left: maxDecoded, src: src}, nil
	case protocol.TransferEncodingZstd:
		zr, err := zstd.NewReader(src,
			zstd.WithDecoderMaxWindow(MaxWindow),
			// A per-frame backstop; decodedReader caps the whole stream.
			zstd.WithDecoderMaxMemory(uint64(max(maxDecoded, MaxWindow))),
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true))
		if err != nil {
			return nil, err
		}
		return &decodedReader{r: zr, left: maxDecoded, zr: zr, src: src}, nil
	}
	return nil, fmt.Errorf("%w %q", ErrUnknown, enc)
}

// capReader passes through at most left bytes of r, fails with ErrTooLarge when r has
// more, and remembers r's own error so it isn't mistaken for corruption.
type capReader struct {
	r    io.Reader
	left int64
	over bool
	err  error // r's last non-EOF error
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.over {
		return 0, ErrTooLarge
	}
	if c.left <= 0 {
		// Probe for one more byte: a stream of exactly the cap is fine.
		var b [1]byte
		n, err := c.r.Read(b[:])
		if n > 0 {
			c.over = true
			return 0, ErrTooLarge
		}
		return 0, c.note(err)
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, c.note(err)
}

func (c *capReader) note(err error) error {
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return err
}

// decodedReader caps decoded bytes and sorts errors into ErrTooLarge, the transport's
// own error, and ErrCorrupt.
type decodedReader struct {
	r    io.Reader
	left int64
	zr   *zstd.Decoder
	src  *capReader
	err  error
}

func (d *decodedReader) Read(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	if d.left <= 0 {
		var b [1]byte
		n, err := d.r.Read(b[:])
		switch {
		case n > 0:
			d.err = ErrTooLarge
		case errors.Is(err, io.EOF):
			return 0, io.EOF
		default:
			d.err = d.classify(err)
		}
		return 0, d.err
	}
	if int64(len(p)) > d.left {
		p = p[:d.left]
	}
	n, err := d.r.Read(p)
	d.left -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		d.err = d.classify(err)
		return n, d.err
	}
	return n, err
}

func (d *decodedReader) classify(err error) error {
	switch {
	case d.src.over || errors.Is(err, ErrTooLarge) || errors.Is(err, zstd.ErrDecoderSizeExceeded):
		return ErrTooLarge
	case d.zr == nil:
		return err
	case d.src.err != nil && errors.Is(err, d.src.err):
		return err // the transport failed, not the stream
	}
	return fmt.Errorf("%w: %w", ErrCorrupt, err)
}

func (d *decodedReader) Close() error {
	if d.zr != nil {
		d.zr.Close()
	}
	return nil
}
