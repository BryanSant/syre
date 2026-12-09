package worker

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// writeLines writes "line <n>\r\n" for n in [from, to) in uneven chunks, as a PTY would.
func writeLines(w func([]byte), from, to int) {
	var buf bytes.Buffer
	for n := from; n < to; n++ {
		fmt.Fprintf(&buf, "line %d\r\n", n)
		if buf.Len() > 3000+n%977 {
			w(buf.Bytes())
			buf.Reset()
		}
	}
	w(buf.Bytes())
}

// While a page of the scrollback is being read, terminal output is still appended (only
// a rotation waits for the read).
func TestScrollbackReadDoesNotHoldUpWrites(t *testing.T) {
	sb := openScrollbackSize(t.TempDir(), "t1", 1<<20)
	defer sb.Close()
	sb.Write([]byte("before\n"))
	sb.rotMu.RLock() // a retained() read in progress
	done := make(chan struct{})
	go func() {
		sb.Write([]byte("during\n"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a write waited for a scrollback read")
	}
	sb.rotMu.RUnlock()
	if d := sb.retained(); string(d.data) != "before\nduring\n" {
		t.Fatalf("retained %q", d.data)
	}
}

// Lines keep their numbers when the oldest half is dropped: a range by number reads
// the same text before and after a rotation (SYR-HXACJ).
func TestScrollbackRangeNumbersLinesAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	sb := openScrollbackSize(dir, "t1", 1<<20) // two 512 KB halves
	writeLines(sb.Write, 0, 200_000)           // ~2.6 MB: several rotations
	sb.Write([]byte("$ "))

	d := sb.retained()
	if d.firstLine == 0 || int64(len(d.data)) > 1<<20 {
		t.Fatalf("retained %d bytes from line %d", len(d.data), d.firstLine)
	}
	res := scrollbackRange(d, protocol.PtyScrollbackRequest{Line: d.firstLine + 1, Count: 3})
	want := []string{fmt.Sprintf("line %d", d.firstLine+1), fmt.Sprintf("line %d", d.firstLine+2), fmt.Sprintf("line %d", d.firstLine+3)}
	if res.Line != d.firstLine+1 || strings.Join(res.Lines, ",") != strings.Join(want, ",") {
		t.Fatalf("range %d %q, want %q", res.Line, res.Lines, want)
	}
	if res.EndLine != 200_001 || res.FirstLine != d.firstLine {
		t.Fatalf("first %d end %d", res.FirstLine, res.EndLine)
	}
	// The newest lines and the line being written.
	res = scrollbackRange(d, protocol.PtyScrollbackRequest{Line: 199_998, Count: 10})
	if strings.Join(res.Lines, ",") != "line 199998,line 199999,$ " {
		t.Fatalf("tail %q", res.Lines)
	}
	// Before the start: clamped to the oldest retained line.
	if res := scrollbackRange(d, protocol.PtyScrollbackRequest{Line: 0, Count: 1}); res.Line != d.firstLine {
		t.Fatalf("clamped to %d", res.Line)
	}
	// EndLine stops the range before the lines the browser holds itself.
	res = scrollbackRange(d, protocol.PtyScrollbackRequest{Line: 150_000, Count: 100, EndLine: 150_002})
	if strings.Join(res.Lines, ",") != "line 150000,line 150001" {
		t.Fatalf("bounded %q", res.Lines)
	}

	// Rewritten from disk alone (syred restarted): same numbers.
	sb.Close()
	again := readScrollbackData(dir, "t1")
	if again.firstLine != d.firstLine || !bytes.Equal(again.data, d.data) {
		t.Fatalf("from disk: line %d, %d bytes", again.firstLine, len(again.data))
	}
}

func TestScrollbackRangeCapsBytesAndSearches(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	d := scrollbackData{data: []byte(long + "\n" + long + "\n" + long + "\n\x1b[31mNeedle\x1b[0m here\nno\nneedle again\n"), firstLine: 10}
	res := scrollbackRange(d, protocol.PtyScrollbackRequest{Line: 10, Count: 10})
	if len(res.Lines) != 2 || !res.More {
		t.Fatalf("byte cap: %d lines, more %v", len(res.Lines), res.More)
	}
	res = scrollbackRange(d, protocol.PtyScrollbackRequest{Query: "NEEDLE"})
	if fmt.Sprint(res.Matches) != "[13 15]" || len(res.Lines) != 0 {
		t.Fatalf("matches %v", res.Matches)
	}
	// A search stops at EndLine too.
	if res := scrollbackRange(d, protocol.PtyScrollbackRequest{Query: "needle", EndLine: 14}); fmt.Sprint(res.Matches) != "[13]" {
		t.Fatalf("bounded matches %v", res.Matches)
	}
	// A search keeps the newest matches over the cap.
	var many bytes.Buffer
	for i := range protocol.ScrollbackMaxMatches + 5 {
		fmt.Fprintf(&many, "hit %d\n", i)
	}
	res = scrollbackRange(scrollbackData{data: many.Bytes()}, protocol.PtyScrollbackRequest{Query: "hit"})
	if len(res.Matches) != protocol.ScrollbackMaxMatches || !res.More || res.Matches[0] != 5 {
		t.Fatalf("capped matches: %d, more %v, first %d", len(res.Matches), res.More, res.Matches[0])
	}
}

// A ring that wrapped starts its snapshot at a line, and knows that line's number.
func TestRingSnapshotLinesStartsAtALine(t *testing.T) {
	r := NewRingBuffer(4096)
	writeLines(func(b []byte) { _, _ = r.Write(b) }, 0, 2000)
	snap, start := r.SnapshotLines()
	if !bytes.HasPrefix(snap, fmt.Appendf(nil, "line %d\r\n", start)) || !bytes.HasSuffix(snap, []byte("line 1999\r\n")) {
		t.Fatalf("snapshot from line %d: %q…", start, snap[:min(len(snap), 20)])
	}
	small := NewRingBuffer(4096)
	_, _ = small.Write([]byte("a\nb\nc"))
	if snap, start := small.SnapshotLines(); string(snap) != "a\nb\nc" || start != 0 {
		t.Fatalf("unwrapped: %q from %d", snap, start)
	}
}

// An ended task redraws from disk with line numbers, and its scrollback is read by range.
func TestRunnerScrollbackFromDiskWithLines(t *testing.T) {
	dir := t.TempDir()
	sb := openScrollbackSize(dir, "t-ended", 1<<20)
	writeLines(sb.Write, 0, 100_000)
	sb.Close()

	var gotType byte
	var payload []byte
	r := NewRunner(nil, false, nil, RunnerCallbacks{OnPtyFrame: func(ft byte, id string, data []byte) {
		gotType, payload = ft, data
	}}, discardLogger())
	r.SetScrollbackDir(dir)
	if !r.SubscribePty("t-ended") || gotType != protocol.FramePtySnapshotLines {
		t.Fatalf("snapshot type %x", gotType)
	}
	start, first, data, err := protocol.SplitSnapshotLines(payload)
	if err != nil || len(data) > DefaultRingBufferSize || !bytes.HasPrefix(data, fmt.Appendf(nil, "line %d\r\n", start)) || first > start {
		t.Fatalf("snapshot from %d (first %d): %q… %v", start, first, data[:min(len(data), 20)], err)
	}
	res := r.ScrollbackRange(protocol.PtyScrollbackRequest{TaskID: "t-ended", Line: start - 2, Count: 2})
	if res.Error != "" || strings.Join(res.Lines, ",") != fmt.Sprintf("line %d,line %d", start-2, start-1) {
		t.Fatalf("range before the snapshot: %+v", res)
	}
	if res := r.ScrollbackRange(protocol.PtyScrollbackRequest{TaskID: "nope"}); res.Error == "" {
		t.Fatal("range of an unknown task")
	}
}
