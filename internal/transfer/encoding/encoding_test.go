package encoding

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/BryanSant/syre/internal/protocol"
)

func encode(t testing.TB, enc protocol.TransferEncoding, level int, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, enc, level)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decode(enc protocol.TransferEncoding, encoded []byte, maxDecoded int64) ([]byte, error) {
	r, err := NewReader(bytes.NewReader(encoded), enc, maxDecoded)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rng := rand.NewChaCha8([32]byte{1})
	_, _ = rng.Read(b)
	return b
}

func TestRoundTrip(t *testing.T) {
	text := bytes.Repeat([]byte("package main\n\nfunc main() { println(\"hello\") }\n"), 50_000)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"one byte", []byte{7}},
		{"text", text},
		{"random", randomBytes(3 << 20)},
	} {
		for _, enc := range []protocol.TransferEncoding{protocol.TransferEncodingNone, protocol.TransferEncodingZstd} {
			for _, level := range []int{0, 1, 2, 3} {
				encoded := encode(t, enc, level, tc.data)
				// The cap is exactly the size: allowed.
				got, err := decode(enc, encoded, max(int64(len(tc.data)), 1))
				if err != nil || !bytes.Equal(got, tc.data) {
					t.Fatalf("%s/%s/%d: %d bytes back, %v", tc.name, enc, level, len(got), err)
				}
				if enc == protocol.TransferEncodingZstd && tc.name == "text" && len(encoded) > len(tc.data)/20 {
					t.Errorf("text compressed to %d of %d bytes", len(encoded), len(tc.data))
				}
				if int64(len(encoded)) > MaxEncoded(enc, max(int64(len(tc.data)), 1)) {
					t.Errorf("%s/%s: %d encoded bytes over MaxEncoded", tc.name, enc, len(encoded))
				}
			}
		}
	}
}

func TestForKindAndUnknown(t *testing.T) {
	if ForKind(protocol.TransferKindFiles) != protocol.TransferEncodingZstd || ForKind("bundle") != "" || ForKind("x") != "" {
		t.Fatal("ForKind")
	}
	if _, err := NewWriter(io.Discard, "gzip", 0); !errors.Is(err, ErrUnknown) {
		t.Fatalf("writer: %v", err)
	}
	if _, err := NewReader(strings.NewReader(""), "", 10); !errors.Is(err, ErrUnknown) {
		t.Fatalf("reader: %v", err)
	}
	if _, err := NewReader(strings.NewReader(""), protocol.TransferEncodingNone, 0); err == nil {
		t.Fatal("a zero cap was accepted")
	}
}

func TestCorruptStream(t *testing.T) {
	data := bytes.Repeat([]byte("worktree file contents\n"), 100_000)
	good := encode(t, protocol.TransferEncodingZstd, 1, data)
	cases := map[string][]byte{
		"not zstd":  []byte("this is plainly not a zstd frame, just some text"),
		"truncated": good[:len(good)/2],
		"flipped": func() []byte {
			b := bytes.Clone(good)
			for i := 20; i < len(b)-8; i += 97 {
				b[i] ^= 0x5a
			}
			return b
		}(),
		"bad checksum": func() []byte {
			b := bytes.Clone(good)
			b[len(b)-1] ^= 0xff
			return b
		}(),
	}
	for name, enc := range cases {
		if _, err := decode(protocol.TransferEncodingZstd, enc, 1<<30); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTransportErrorPassesThrough(t *testing.T) {
	boom := errors.New("connection reset")
	good := encode(t, protocol.TransferEncodingZstd, 1, randomBytes(1<<20))
	r, _ := NewReader(io.MultiReader(bytes.NewReader(good[:1000]), iotestErr{boom}), protocol.TransferEncodingZstd, 1<<30)
	defer r.Close()
	if _, err := io.ReadAll(r); !errors.Is(err, boom) || errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v, want the transport's error", err)
	}
}

type iotestErr struct{ err error }

func (e iotestErr) Read([]byte) (int, error) { return 0, e.err }

// A small stream that decodes to far more than the cap stops at the cap, without the
// receiver decoding (or holding) the rest.
func TestDecompressionBombCapped(t *testing.T) {
	var bomb bytes.Buffer
	w, _ := NewWriter(&bomb, protocol.TransferEncodingZstd, 3)
	zero := make([]byte, 1<<20)
	for range 1 << 10 { // 1 GiB of zeros
		_, _ = w.Write(zero)
	}
	_ = w.Close()
	if bomb.Len() > 1<<20 {
		t.Fatalf("bomb is %d bytes", bomb.Len())
	}
	const capBytes = 4 << 20
	r, _ := NewReader(bytes.NewReader(bomb.Bytes()), protocol.TransferEncodingZstd, capBytes)
	defer r.Close()
	n, err := io.Copy(io.Discard, r)
	if !errors.Is(err, ErrTooLarge) || n != capBytes {
		t.Fatalf("read %d bytes, err %v; want %d and ErrTooLarge", n, err, capBytes)
	}

	// One byte over the cap is refused for none too.
	if _, err := decode(protocol.TransferEncodingNone, []byte("12345"), 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("none over cap: %v", err)
	}
}

// An encoded stream far bigger than any encoding of the cap is refused even if it
// decodes to little (zstd skippable frames decode to nothing).
func TestEncodedSizeCapped(t *testing.T) {
	var s bytes.Buffer
	for range 64 {
		s.Write([]byte{0x50, 0x2a, 0x4d, 0x18}) // skippable frame magic
		s.Write([]byte{0x00, 0x00, 0x01, 0x00}) // 64 KiB of payload
		s.Write(make([]byte, 64<<10))
	}
	if _, err := decode(protocol.TransferEncodingZstd, s.Bytes(), 1024); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

// A frame that asks for a window larger than MaxWindow is refused before the decoder
// allocates it.
func TestLargeWindowRefused(t *testing.T) {
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithWindowSize(64<<20), zstd.WithSingleSegment(false))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(randomBytes(1 << 20))
	_ = zw.Close()
	if _, err := decode(protocol.TransferEncodingZstd, buf.Bytes(), 1<<30); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
}

// --- benchmark ----------------------------------------------------------------

// worktreeTarball tars this repository's working tree the way a worktree transfer
// would see it: no .git, and no build output or dependencies (node_modules, dist).
func worktreeTarball(b *testing.B) []byte {
	b.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		b.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		b.Skip("repo root not found")
	}
	skip := map[string]bool{".git": true, "node_modules": true, "dist": true, ".angular": true, ".claude": true}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && skip[d.Name()] {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		h, _ := tar.FileInfoHeader(fi, "")
		h.Name, _ = filepath.Rel(root, p)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		b.Fatal(err)
	}
	_ = tw.Close()
	return buf.Bytes()
}

// BenchmarkWorktreeTarball reports the ratio (decoded/encoded) and MB/s of encoding
// and decoding a tar of this repo at zstd levels 1-3.
func BenchmarkWorktreeTarball(b *testing.B) {
	data := worktreeTarball(b)
	for _, level := range []int{1, 2, 3} {
		name := "level" + string(rune('0'+level))
		encoded := encode(b, protocol.TransferEncodingZstd, level, data)
		ratio := float64(len(data)) / float64(len(encoded))
		b.Run(name+"/encode", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				w, _ := NewWriter(io.Discard, protocol.TransferEncodingZstd, level)
				_, _ = w.Write(data)
				_ = w.Close()
			}
			b.ReportMetric(ratio, "ratio")
			b.ReportMetric(float64(len(data))/(1<<20), "tarMiB")
		})
		b.Run(name+"/decode", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				r, _ := NewReader(bytes.NewReader(encoded), protocol.TransferEncodingZstd, int64(len(data)))
				if _, err := io.Copy(io.Discard, r); err != nil {
					b.Fatal(err)
				}
				_ = r.Close()
			}
			b.ReportMetric(ratio, "ratio")
		})
	}
}
