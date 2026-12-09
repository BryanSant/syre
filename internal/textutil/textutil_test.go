package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateBytes(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello", 3, "hel"},
		{"hello", 0, ""},
		{"hello", -1, ""},
		{"héllo", 2, "h"}, // é is two bytes; byte 2 is its second half
		{"héllo", 3, "hé"},
		{"a日本", 3, "a"}, // 日 is three bytes
		{"a日本", 4, "a日"},
		{"🙂🙂", 5, "🙂"},
	} {
		got := TruncateBytes(tc.s, tc.n)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("TruncateBytes(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"héllo", 2, "hé"},
		{"héllo", 5, "héllo"},
		{"héllo", 9, "héllo"},
		{"日本語", 1, "日"},
		{"abc", 0, ""},
	} {
		if got := TruncateRunes(tc.s, tc.n); got != tc.want {
			t.Errorf("TruncateRunes(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}

func TestEllipsize(t *testing.T) {
	if got := EllipsizeBytes("hello world", 8); got != "hello…" || len(got) > 8 {
		t.Errorf("EllipsizeBytes = %q", got)
	}
	if got := EllipsizeBytes("hello", 5); got != "hello" {
		t.Errorf("EllipsizeBytes fitting = %q", got)
	}
	if got := EllipsizeBytes("日本語日本語", 7); got != "日…" {
		t.Errorf("EllipsizeBytes multibyte = %q", got)
	}
	if got := EllipsizeBytes("hello", 2); got != "he" {
		t.Errorf("EllipsizeBytes tiny = %q", got)
	}
	if got := EllipsizeRunes("日本語日本語", 4); got != "日本語…" {
		t.Errorf("EllipsizeRunes = %q", got)
	}
	if got := EllipsizeRunes("日本語", 3); got != "日本語" {
		t.Errorf("EllipsizeRunes fitting = %q", got)
	}
	if got := EllipsizeRunes("日本語", 1); got != "…" {
		t.Errorf("EllipsizeRunes one = %q", got)
	}
}

func TestTail(t *testing.T) {
	if got := TailBytes("héllo", 4); got != "llo" {
		t.Errorf("TailBytes mid-rune = %q", got)
	}
	if got := TailBytes("héllo", 5); got != "éllo" {
		t.Errorf("TailBytes = %q", got)
	}
	if got := TailBytes("abc", 0); got != "" {
		t.Errorf("TailBytes zero = %q", got)
	}
	if got := LogTail("one\ntwo\nthree", 9); got != "three" {
		t.Errorf("LogTail line = %q", got)
	}
	if got := LogTail("xxxxé-end", 5); got != "-end" {
		t.Errorf("LogTail rune = %q", got)
	}
	if got := LogTail("xxé-end", 6); got != "é-end" {
		t.Errorf("LogTail rune start = %q", got)
	}
	if got := LogTail("short", 9); got != "short" {
		t.Errorf("LogTail fitting = %q", got)
	}
}

func TestLines(t *testing.T) {
	if got := FirstLine("  first  \n second"); got != "first" {
		t.Errorf("FirstLine = %q", got)
	}
	if got := FirstLine("\n\n only\r\n"); got != "only" {
		t.Errorf("FirstLine leading blank = %q", got)
	}
	if got := OneLine(" a\n\tb   c \r\n"); got != "a b c" {
		t.Errorf("OneLine = %q", got)
	}
}

func TestClip(t *testing.T) {
	if got := Clip(" fix\n\tthe   bug ", 20); got != "fix the bug" {
		t.Errorf("Clip fitting = %q", got)
	}
	if got := Clip("héllo wörld again", 8); got != "héllo w…" {
		t.Errorf("Clip cut = %q", got)
	}
}

func TestLogTailOfOutput(t *testing.T) {
	if got := LogTail("short\n", 100); got != "short\n" {
		t.Fatalf("short output: %q", got)
	}
	out := strings.Repeat("ünïcode line\n", 600)
	got := LogTail(out, 4096)
	if len(got) > 4096 || !strings.HasPrefix(got, "ünïcode line\n") || !strings.HasSuffix(got, "ünïcode line\n") || !utf8.ValidString(got) {
		t.Fatalf("tail of %d bytes starts %q", len(got), got[:20])
	}
	// No line starts in the tail: it still starts on a whole rune.
	if got := LogTail(strings.Repeat("ü", 100), 51); !utf8.ValidString(got) || len(got) != 50 {
		t.Fatalf("tail without a line = %q", got)
	}
}

func TestFirstNonBlank(t *testing.T) {
	if got := FirstNonBlank("", " \n", " x ", "y"); got != " x " {
		t.Errorf("FirstNonBlank = %q", got)
	}
	if got := FirstNonBlank(" ", ""); got != "" {
		t.Errorf("FirstNonBlank all blank = %q", got)
	}
}

func TestCapitalize(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "Abc", "éa": "Éa", "Abc": "Abc", "1x": "1x"} {
		if got := Capitalize(in); got != want {
			t.Errorf("Capitalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for in, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB", 2048 << 30: "2048.0 GiB"} {
		if got := HumanBytes(in); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}
