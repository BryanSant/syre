package encoding

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestIsCompressedHeader(t *testing.T) {
	compressed := []struct {
		name string
		head []byte
	}{
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}},
		{"png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00}},
		{"gif89a", []byte("GIF89a\x01\x00")},
		{"webp", []byte("RIFF\x12\x34\x56\x78WEBP")},
		{"mp4", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}},
		{"webm", []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F}},
		{"ogg", []byte("OggS\x00\x02")},
		{"flac", []byte("fLaC\x00\x00")},
		{"mp3-id3", []byte("ID3\x03\x00")},
		{"mp3-sync", []byte{0xFF, 0xFB, 0x90, 0x00}},
		{"mpeg-ps", []byte{0x00, 0x00, 0x01, 0xBA, 0x44}},
		{"gzip", []byte{0x1F, 0x8B, 0x08, 0x00}},
		{"zstd", []byte{0x28, 0xB5, 0x2F, 0xFD, 0x24}},
		{"zip", []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}},
		{"bzip2", []byte("BZh91AY")},
		{"xz", []byte{0xFD, '7', 'z', 'X', 'Z', 0x00}},
		{"lz4", []byte{0x04, 0x22, 0x4D, 0x18}},
		{"7z", []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}},
		{"rar5", []byte{'R', 'a', 'r', '!', 0x1A, 0x07, 0x01, 0x00}},
		{"woff2", []byte("wOF2\x00\x01")},
	}
	for _, tc := range compressed {
		if !IsCompressedHeader(tc.head) {
			t.Errorf("IsCompressedHeader(%s) = false, want true", tc.name)
		}
	}

	uncompressed := []struct {
		name string
		head []byte
	}{
		{"text", []byte("package main\nfunc main() {}\n")},
		{"svg", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`)},
		{"bmp", []byte{'B', 'M', 0x36, 0x00, 0x00, 0x00}},
		{"wav", []byte("RIFF\x24\x00\x00\x00WAVE")},
		{"elf", []byte{0x7F, 'E', 'L', 'F', 0x02, 0x01}},
		{"pdf", []byte("%PDF-1.7\n")},
	}
	for _, tc := range uncompressed {
		if IsCompressedHeader(tc.head) {
			t.Errorf("IsCompressedHeader(%s) = true, want false", tc.name)
		}
	}
}

func TestIsCompressedName(t *testing.T) {
	for _, name := range []string{
		"photo.jpg", "PHOTO.JPEG", "shot.png", "demo.mp4", "rec.webm", "clip.mpeg",
		"archive.tar.gz", "bundle.zst", "release.zip", "font.woff2", "data.parquet",
	} {
		if !IsCompressedName(name) {
			t.Errorf("IsCompressedName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"app.ts", "index.tsx", "icon.svg", "raw.bmp", "audio.wav", "bundle.tar",
		"module.wasm", "doc.pdf", "server.log", "main.go", "noext",
	} {
		if IsCompressedName(name) {
			t.Errorf("IsCompressedName(%q) = true, want false", name)
		}
	}
}

func TestChoose(t *testing.T) {
	// Tiny payloads skip compression overhead.
	if got := Choose("notes.txt", bytes.Repeat([]byte("a"), 100), 100); got != protocol.TransferEncodingNone {
		t.Fatalf("tiny payload = %q, want none", got)
	}
	// Compressible text picks zstd.
	text := bytes.Repeat([]byte("2026-12-10 INFO request completed successfully in 12ms\n"), 200)
	if got := Choose("app.log", text, int64(len(text))); got != protocol.TransferEncodingZstd {
		t.Fatalf("log text = %q, want zstd", got)
	}
	// Known compressed header bypasses zstd even with misleading name.
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte("a"), 8192)...)
	if got := Choose("mystery.bin", jpeg, int64(len(jpeg))); got != protocol.TransferEncodingNone {
		t.Fatalf("jpeg header = %q, want none", got)
	}
	// Unknown high-entropy payload fails the sample probe and bypasses zstd.
	random := make([]byte, SampleSize)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	if got := Choose("encrypted.dat", random, int64(len(random))); got != protocol.TransferEncodingNone {
		t.Fatalf("high-entropy unknown payload = %q, want none", got)
	}
}

func TestChooseFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "build.log")
	if err := os.WriteFile(logPath, bytes.Repeat([]byte("compiling package foo...\n"), 300), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ChooseFile(logPath); got != protocol.TransferEncodingZstd {
		t.Fatalf("ChooseFile(log) = %q, want zstd", got)
	}

	mp4Path := filepath.Join(dir, "recording.mp4")
	mp4 := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, make([]byte, 4096)...)
	if err := os.WriteFile(mp4Path, mp4, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ChooseFile(mp4Path); got != protocol.TransferEncodingNone {
		t.Fatalf("ChooseFile(mp4) = %q, want none", got)
	}
}
