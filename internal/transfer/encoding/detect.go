package encoding

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/BryanSant/syre/internal/protocol"
)

const (
	// SampleSize is the most leading bytes Choose probes when neither the name nor the
	// header identifies an already-compressed format.
	SampleSize = 64 << 10
	// MinCompressSize is the smallest payload worth wrapping in a zstd frame.
	MinCompressSize = 512
	// probeMinBytes is the smallest sample worth trial-compressing.
	probeMinBytes = 4 << 10
	// probeThresholdPct: if zstd level 1 keeps at least this percent of the sample's
	// bytes, treat the stream as incompressible and send it raw.
	probeThresholdPct = 92
)

var probePool = sync.Pool{
	New: func() any {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
		return enc
	},
}

// compressedExts are extensions whose formats are already entropy-coded. Intentionally
// excludes formats that compress well (.svg, .bmp, .tiff, .wav, .tar, .wasm, .pdf).
var compressedExts = map[string]struct{}{
	// Images
	".jpg": {}, ".jpeg": {}, ".jpe": {}, ".jfif": {},
	".png": {}, ".apng": {}, ".gif": {}, ".webp": {},
	".avif": {}, ".heic": {}, ".heif": {}, ".jxl": {},
	// Video
	".mp4": {}, ".m4v": {}, ".mov": {}, ".mkv": {}, ".webm": {},
	".mpeg": {}, ".mpg": {}, ".m2ts": {}, ".ogv": {},
	".flv": {}, ".wmv": {}, ".3gp": {},
	// Audio
	".mp3": {}, ".m4a": {}, ".aac": {}, ".ogg": {}, ".oga": {},
	".opus": {}, ".flac": {}, ".wma": {},
	// Archives & compressed containers
	".gz": {}, ".tgz": {}, ".zst": {}, ".tzst": {},
	".bz2": {}, ".tbz2": {}, ".xz": {}, ".txz": {},
	".lz4": {}, ".br": {}, ".lzma": {},
	".zip": {}, ".jar": {}, ".war": {}, ".apk": {}, ".ipa": {},
	".whl": {}, ".epub": {}, ".docx": {}, ".xlsx": {}, ".pptx": {},
	".7z": {}, ".rar": {}, ".dmg": {}, ".deb": {}, ".rpm": {},
	".cab": {}, ".squashfs": {},
	// Fonts & columnar formats
	".woff": {}, ".woff2": {}, ".parquet": {},
}

// IsCompressedName reports whether name has a file extension whose format is already
// compressed. Note: ".ts" is excluded because TypeScript source files are highly
// compressible text; MPEG-TS is detected via header/probe instead.
func IsCompressedName(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return false
	}
	_, ok := compressedExts[ext]
	return ok
}

// IsCompressedHeader reports whether head starts with the magic bytes of a known
// already-compressed format (JPEG, PNG, GIF, WebP, MP4/MOV/AVIF/HEIF, WebM/MKV, Ogg,
// FLAC, MP3, MPEG, FLV, gzip, zstd, zip, bzip2, xz, lz4, 7z, rar, woff/woff2, squashfs).
func IsCompressedHeader(head []byte) bool {
	n := len(head)
	if n < 2 {
		return false
	}
	switch {
	// JPEG (SOI + marker)
	case n >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF:
		return true
	// PNG
	case n >= 8 && bytes.Equal(head[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}):
		return true
	// GIF87a / GIF89a
	case n >= 6 && (bytes.Equal(head[:6], []byte("GIF87a")) || bytes.Equal(head[:6], []byte("GIF89a"))):
		return true
	// WebP: RIFF....WEBP
	case n >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return true
	// ISO BMFF (MP4, MOV, M4V, M4A, AVIF, HEIC, 3GP): ....ftyp
	case n >= 12 && bytes.Equal(head[4:8], []byte("ftyp")):
		return true
	// JPEG XL codestream or container
	case head[0] == 0xFF && head[1] == 0x0A:
		return true
	case n >= 12 && bytes.Equal(head[:12], []byte{0x00, 0x00, 0x00, 0x0C, 'J', 'X', 'L', ' ', 0x0D, 0x0A, 0x87, 0x0A}):
		return true
	// Matroska / WebM (EBML)
	case n >= 4 && bytes.Equal(head[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return true
	// Ogg (Vorbis, Opus, Theora)
	case n >= 4 && bytes.Equal(head[:4], []byte("OggS")):
		return true
	// FLAC
	case n >= 4 && bytes.Equal(head[:4], []byte("fLaC")):
		return true
	// MP3 (ID3 tag or MPEG-1/2 Layer III frame sync)
	case n >= 3 && bytes.Equal(head[:3], []byte("ID3")):
		return true
	case head[0] == 0xFF && (head[1] == 0xFB || head[1] == 0xF3 || head[1] == 0xF2):
		return true
	// MPEG-PS / MPEG video sequence header
	case n >= 4 && head[0] == 0x00 && head[1] == 0x00 && head[2] == 0x01 && (head[3] == 0xBA || head[3] == 0xB3):
		return true
	// FLV
	case n >= 4 && bytes.Equal(head[:4], []byte{'F', 'L', 'V', 0x01}):
		return true
	// gzip
	case head[0] == 0x1F && head[1] == 0x8B:
		return true
	// zstd
	case n >= 4 && bytes.Equal(head[:4], []byte{0x28, 0xB5, 0x2F, 0xFD}):
		return true
	// zip (local file header or empty archive)
	case n >= 4 && bytes.Equal(head[:2], []byte{'P', 'K'}) && ((head[2] == 0x03 && head[3] == 0x04) || (head[2] == 0x05 && head[3] == 0x06)):
		return true
	// bzip2
	case n >= 3 && bytes.Equal(head[:3], []byte("BZh")):
		return true
	// xz
	case n >= 6 && bytes.Equal(head[:6], []byte{0xFD, '7', 'z', 'X', 'Z', 0x00}):
		return true
	// lz4 frame
	case n >= 4 && bytes.Equal(head[:4], []byte{0x04, 0x22, 0x4D, 0x18}):
		return true
	// 7z
	case n >= 6 && bytes.Equal(head[:6], []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}):
		return true
	// RAR (v4 and v5)
	case n >= 7 && bytes.Equal(head[:7], []byte{'R', 'a', 'r', '!', 0x1A, 0x07, 0x00}):
		return true
	case n >= 8 && bytes.Equal(head[:8], []byte{'R', 'a', 'r', '!', 0x1A, 0x07, 0x01, 0x00}):
		return true
	// WOFF / WOFF2
	case n >= 4 && (bytes.Equal(head[:4], []byte("wOFF")) || bytes.Equal(head[:4], []byte("wOF2"))):
		return true
	// SquashFS
	case n >= 4 && bytes.Equal(head[:4], []byte("hsqs")):
		return true
	}
	return false
}

// Choose picks TransferEncodingNone or TransferEncodingZstd for a payload with optional
// name, leading bytes head, and known totalSize (< 0 if unknown). It returns none when
// the payload is tiny, matches a known compressed header or extension, or fails a fast
// zstd trial probe on the leading sample.
func Choose(name string, head []byte, totalSize int64) protocol.TransferEncoding {
	if totalSize >= 0 && totalSize < MinCompressSize {
		return protocol.TransferEncodingNone
	}
	if IsCompressedHeader(head) || IsCompressedName(name) {
		return protocol.TransferEncodingNone
	}
	if len(head) >= probeMinBytes {
		sample := head
		if len(sample) > SampleSize {
			sample = sample[:SampleSize]
		}
		if enc, ok := probePool.Get().(*zstd.Encoder); ok && enc != nil {
			out := enc.EncodeAll(sample, nil)
			probePool.Put(enc)
			if len(out)*100 >= len(sample)*probeThresholdPct {
				return protocol.TransferEncodingNone
			}
		}
	}
	return protocol.TransferEncodingZstd
}

// ChooseFile picks the transfer encoding for the file at path by reading at most
// SampleSize bytes. When path cannot be opened or read, it falls back to Choose on the
// filename alone.
func ChooseFile(path string) protocol.TransferEncoding {
	f, err := os.Open(path)
	if err != nil {
		return Choose(path, nil, -1)
	}
	defer f.Close()
	size := int64(-1)
	if fi, err := f.Stat(); err == nil {
		size = fi.Size()
		if size < MinCompressSize {
			return protocol.TransferEncodingNone
		}
	}
	if IsCompressedName(path) {
		return protocol.TransferEncodingNone
	}
	buf := make([]byte, SampleSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && n == 0 {
		return Choose(path, nil, size)
	}
	return Choose(path, buf[:n], size)
}
