package worker

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
)

// Terminal scrollback on disk (SYR-VZR9F). Raw PTY bytes are not spooled (they are
// large and only the screen matters), so each PTY task's output is also kept in a bounded
// file: a re-attached terminal redraws from it even when the task has ended or syred
// restarted (the in-memory ring buffer covers a running task). Each task keeps two
// halves, <task>.log and <task>.log.1, of at most half the configured size each.
//
// It is also the history a browser pages through (SYR-HXACJ): the browser holds only a
// window of the terminal and reads older lines by number (scrollbackRange). Lines are
// numbered from the task's first output (line n starts after its n-th newline), so a
// number stays put when the oldest half is dropped; <task>.log.meta keeps the offset and
// line where the retained output starts.

const (
	// DefaultScrollbackBytes is a task's on-disk scrollback when the config names none:
	// 8 MB, about 100k lines of typical output. The browser keeps only a window of it, so
	// it can be larger than what a tab should hold.
	DefaultScrollbackBytes = 8 << 20
	// scrollbackHalf is one half of the default scrollback.
	scrollbackHalf = DefaultScrollbackBytes / 2
	// minScrollbackHalf keeps a half at least as large as the ring buffer, so a redraw
	// from disk is never shorter than one from memory.
	minScrollbackHalf = DefaultRingBufferSize
	// scrollbackKeep is how long a finished task's scrollback is kept.
	scrollbackKeep = 14 * 24 * time.Hour
)

// scrollbackDir is <state dir>/scrollback/<worker id> ("" without a state directory).
func scrollbackDir(stateDir, workerID string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "scrollback", safeFileName(workerID))
}

// scrollbackHalfFor is the half size for a configured total (0: the default).
func scrollbackHalfFor(total int64) int64 {
	if total <= 0 {
		return scrollbackHalf
	}
	return max(total/2, minScrollbackHalf)
}

// scrollback is one task's on-disk terminal output.
type scrollback struct {
	// mu guards the fields and the writes. rotMu is held for reading while retained reads
	// the files and for writing while Write rotates the halves: a read (up to the whole
	// scrollback) holds back only a rotation, never the PTY pump's appends. Lock order:
	// mu, then rotMu.
	mu    sync.Mutex
	rotMu sync.RWMutex
	path  string
	f     *os.File
	half  int64
	// size and lines are the bytes and newlines in <task>.log; prevSize and prevLines
	// those in <task>.log.1.
	size, lines         int64
	prevSize, prevLines int64
	// baseLine is the line the retained output starts on.
	baseLine int64
	baseOff  int64
}

func scrollbackPath(dir, taskID string) string {
	return filepath.Join(dir, safeFileName(taskID)+".log")
}

// openScrollbackSize starts (truncating) taskID's scrollback in dir, keeping about total
// bytes (0: the default); nil when dir is empty or the file cannot be created (best effort).
func openScrollbackSize(dir, taskID string, total int64) *scrollback {
	if dir == "" || taskID == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	path := scrollbackPath(dir, taskID)
	_ = os.Remove(path + ".1")
	_ = os.Remove(path + ".meta")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil
	}
	return &scrollback{path: path, f: f, half: scrollbackHalfFor(total)}
}

// Write appends terminal output, rotating halves when one is full.
func (s *scrollback) Write(p []byte) {
	if s == nil || len(p) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(p) > 0 && s.f != nil {
		n := min(int64(len(p)), s.half)
		s.writeLocked(p[:n])
		p = p[n:]
	}
}

func (s *scrollback) writeLocked(p []byte) {
	if s.size+int64(len(p)) > s.half {
		s.rotMu.Lock()
		defer s.rotMu.Unlock()
		s.f.Close()
		_ = os.Rename(s.path, s.path+".1")
		f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			s.f = nil
			return
		}
		// The old .1 half is gone: the retained output now starts where it ended.
		s.baseOff += s.prevSize
		s.baseLine += s.prevLines
		s.prevSize, s.prevLines = s.size, s.lines
		s.f, s.size, s.lines = f, 0, 0
		writeScrollbackMeta(s.path, s.baseOff, s.baseLine)
	}
	if n, err := s.f.Write(p); err == nil {
		s.size += int64(n)
		s.lines += int64(bytes.Count(p[:n], newline))
	}
}

// Close closes the file (the scrollback stays on disk).
func (s *scrollback) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
}

// firstLine is the line the retained output starts on.
func (s *scrollback) firstLine() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseLine
}

// retained reads what is on disk: the halves as they were when it was called, read while
// no rotation can run (rotMu) but without holding up the writer's appends (mu).
func (s *scrollback) retained() scrollbackData {
	s.mu.Lock()
	s.rotMu.RLock()
	defer s.rotMu.RUnlock()
	prevSize, size, first := s.prevSize, s.size, s.baseLine
	s.mu.Unlock()
	out := scrollbackData{data: make([]byte, 0, prevSize+size), firstLine: first}
	for _, h := range []struct {
		path string
		n    int64
	}{{s.path + ".1", prevSize}, {s.path, size}} {
		if h.n == 0 {
			continue
		}
		f, err := os.Open(h.path)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(f, h.n))
		f.Close()
		out.data = append(out.data, b...)
	}
	return out
}

func writeScrollbackMeta(path string, off, line int64) {
	_ = os.WriteFile(path+".meta", fmt.Appendf(nil, "%d %d\n", off, line), 0o600)
}

// scrollbackData is a task's retained terminal output and the line its first byte is
// on (a partial line once the oldest half has been dropped).
type scrollbackData struct {
	data      []byte
	firstLine int64
}

// endLine is one past the last line: the line being written counts.
func (d scrollbackData) endLine() int64 {
	return d.firstLine + int64(bytes.Count(d.data, newline)) + 1
}

// tail is the last maxBytes of the output from a line start, and that line's number.
func (d scrollbackData) tail(maxBytes int) ([]byte, int64) {
	b := d.data
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, d.endLine() - 1 - int64(bytes.Count(b, newline))
}

// readScrollbackFiles reads both halves at path and where they start.
func readScrollbackFiles(path string) scrollbackData {
	var out scrollbackData
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(f)
		f.Close()
		out.data = append(out.data, b...)
	}
	if meta, err := os.ReadFile(path + ".meta"); err == nil {
		var off int64
		_, _ = fmt.Sscan(string(meta), &off, &out.firstLine)
	}
	return out
}

// readScrollbackData reads taskID's scrollback in dir (empty when there is none).
func readScrollbackData(dir, taskID string) scrollbackData {
	if dir == "" || taskID == "" {
		return scrollbackData{}
	}
	return readScrollbackFiles(scrollbackPath(dir, taskID))
}

// readScrollback returns the last max bytes of taskID's scrollback in dir (nil when
// there is none).
func readScrollback(dir, taskID string, maxBytes int) []byte {
	b := readScrollbackData(dir, taskID).data
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return b
}

// scrollbackRange answers a range or search request from a task's retained output.
func scrollbackRange(d scrollbackData, req protocol.PtyScrollbackRequest) protocol.PtyScrollbackResult {
	res := protocol.PtyScrollbackResult{
		TaskID:    req.TaskID,
		FirstLine: d.firstLine,
		EndLine:   d.endLine(),
		Bytes:     int64(len(d.data)),
	}
	end := res.EndLine
	if req.EndLine > 0 && req.EndLine < end {
		end = req.EndLine
	}
	if q := strings.ToLower(strings.TrimSpace(req.Query)); q != "" {
		eachScrollbackLine(d, d.firstLine, end, func(n int64, line []byte) bool {
			text := string(line)
			if bytes.IndexByte(line, 0x1b) >= 0 {
				text = digest.StripANSI(text)
			}
			if strings.Contains(strings.ToLower(text), q) {
				res.Matches = append(res.Matches, n)
			}
			return true
		})
		if len(res.Matches) > protocol.ScrollbackMaxMatches {
			res.Matches = res.Matches[len(res.Matches)-protocol.ScrollbackMaxMatches:]
			res.More = true
		}
		return res
	}
	count := req.Count
	if count <= 0 {
		count = 200
	}
	count = min(count, protocol.ScrollbackMaxLines)
	start := max(req.Line, d.firstLine)
	res.Line = start
	stop := min(end, start+int64(count))
	size := 0
	eachScrollbackLine(d, start, stop, func(_ int64, line []byte) bool {
		if size+len(line) > protocol.ScrollbackMaxBytes && len(res.Lines) > 0 {
			res.More = true
			return false
		}
		size += len(line) + 1
		res.Lines = append(res.Lines, string(line))
		return true
	})
	return res
}

// eachScrollbackLine calls fn for lines [from, to) of d (without their newline) until it
// returns false.
func eachScrollbackLine(d scrollbackData, from, to int64, fn func(n int64, line []byte) bool) {
	b := d.data
	n := d.firstLine
	for n < to {
		i := bytes.IndexByte(b, '\n')
		line := b
		if i >= 0 {
			line = b[:i]
		}
		if n >= from && !fn(n, bytes.TrimSuffix(line, []byte{'\r'})) {
			return
		}
		if i < 0 {
			return
		}
		b = b[i+1:]
		n++
	}
}

// pruneScrollback removes scrollback files not written for keep.
func pruneScrollback(dir string, keep time.Duration) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-keep)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".log.1")) {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
			if strings.HasSuffix(name, ".log") {
				_ = os.Remove(filepath.Join(dir, name+".meta"))
			}
		}
	}
}
