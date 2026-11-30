package login

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/charmbracelet/x/vt"
)

// Default VT dimensions: wide enough that long OAuth URLs (e.g. Google's ~654-char
// agy OAuth URL) never wrap across lines.
const (
	DefaultCols = 1000
	DefaultRows = 40
)

// Screen feeds raw PTY output through a VT emulator and an OSC 8 hyperlink collector
// without retaining scrollback.
type Screen struct {
	mu    sync.Mutex
	emu   *vt.Emulator
	osc8  osc8Collector
	cols  int
	rows  int
	seq   uint64
	dirty bool
}

// NewScreen constructs a VT screen with cols x rows (defaulting to 1000x40).
func NewScreen(cols, rows int) *Screen {
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	emu := vt.NewEmulator(cols, rows)
	emu.SetScrollbackSize(0)
	return &Screen{
		emu:  emu,
		cols: cols,
		rows: rows,
	}
}

// Write processes raw PTY bytes through the OSC 8 collector and VT emulator.
func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.osc8.Write(p)
	n, err := s.emu.Write(p)
	s.seq++
	s.dirty = true
	return n, err
}

// Version returns a monotonically increasing counter bumped on every Write.
func (s *Screen) Version() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// Read reads any terminal query responses (e.g. DSR cursor position reports) generated
// by the VT emulator so they can be written back to the PTY.
func (s *Screen) Read(p []byte) (int, error) {
	return s.emu.Read(p)
}

// Close closes the underlying VT emulator's input pipe to unblock any pending Read
// without racing on Emulator's unguarded closed flag.
func (s *Screen) Close() error {
	if c, ok := s.emu.InputPipe().(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Resize updates the VT emulator dimensions.
func (s *Screen) Resize(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emu.Resize(cols, rows)
	s.cols, s.rows = cols, rows
}

// Text returns the current rendered plain-text screen, with trailing spaces trimmed per row.
func (s *Screen) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := s.emu.String()
	lines := strings.Split(raw, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \r")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// Render returns an ANSI-styled snapshot of the current VT screen (used only when
// handing a live PTY over to the requesting session; never persisted to scrollback).
func (s *Screen) Render() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emu.Render()
}

// Links returns all non-empty OSC 8 hyperlink URIs observed on the raw stream, in order.
func (s *Screen) Links() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.osc8.links))
	copy(out, s.osc8.links)
	return out
}

var genericURLRe = regexp.MustCompile(`https?://[^\s"'<>]+`)

// ExtractURL returns the best sign-in URL from (in priority order):
//  1. shimURL (captured by the BROWSER shim, matching re when set),
//  2. OSC 8 hyperlinks collected from the raw stream (matching re when set),
//  3. re applied to the VT-rendered screen text,
//  4. fallback generic http(s) URL on the rendered screen.
func (s *Screen) ExtractURL(re *regexp.Regexp, shimURL string) string {
	if u := strings.TrimSpace(shimURL); u != "" {
		if re == nil {
			return u
		}
		if m := extractMatch(re, u); m != "" {
			return cleanURL(m)
		}
	}
	links := s.Links()
	if re != nil {
		for i := len(links) - 1; i >= 0; i-- {
			if m := extractMatch(re, links[i]); m != "" {
				return m
			}
		}
		if m := extractMatch(re, s.Text()); m != "" {
			return cleanURL(m)
		}
		return ""
	}
	for i := len(links) - 1; i >= 0; i-- {
		if strings.HasPrefix(links[i], "http://") || strings.HasPrefix(links[i], "https://") {
			return links[i]
		}
	}
	if m := genericURLRe.FindString(s.Text()); m != "" {
		return cleanURL(m)
	}
	return ""
}

// ExtractUserCode runs re against the VT-rendered screen text.
func (s *Screen) ExtractUserCode(re *regexp.Regexp) string {
	if re == nil {
		return ""
	}
	return strings.TrimSpace(extractMatch(re, s.Text()))
}

func extractMatch(re *regexp.Regexp, text string) string {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	if len(m) > 1 && m[1] != "" {
		return m[1]
	}
	return m[0]
}

func cleanURL(u string) string {
	return strings.TrimRight(strings.TrimSpace(u), ".,);]>")
}

// osc8Collector incrementally parses OSC 8 hyperlink sequences from a raw byte stream:
//
//	ESC ] 8 ; <params> ; <URI> (BEL | ESC \)
//
// An empty URI closes the hyperlink and is ignored.
type osc8Collector struct {
	state  int // 0=ground, 1=saw ESC, 2=in OSC, 3=in OSC saw ESC
	buf    bytes.Buffer
	links  []string
	seen   map[string]bool
	maxLen int
}

const maxOSCLen = 8192

func (c *osc8Collector) Write(p []byte) {
	for _, b := range p {
		switch c.state {
		case 0:
			if b == 0x1b {
				c.state = 1
			}
		case 1:
			if b == ']' {
				c.buf.Reset()
				c.state = 2
			} else if b == 0x1b {
				c.state = 1
			} else {
				c.state = 0
			}
		case 2:
			if b == 0x07 { // BEL terminates OSC
				c.finish()
				c.state = 0
			} else if b == 0x1b {
				c.state = 3
			} else if c.buf.Len() < maxOSCLen {
				c.buf.WriteByte(b)
			}
		case 3:
			if b == '\\' { // ST (ESC \) terminates OSC
				c.finish()
				c.state = 0
			} else {
				// Not ST; abort this OSC sequence.
				c.buf.Reset()
				if b == 0x1b {
					c.state = 1
				} else {
					c.state = 0
				}
			}
		}
	}
}

func (c *osc8Collector) finish() {
	raw := c.buf.String()
	c.buf.Reset()
	if !strings.HasPrefix(raw, "8;") {
		return
	}
	rest := raw[2:]
	_, uri, ok := strings.Cut(rest, ";")
	if !ok {
		return
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	if !c.seen[uri] {
		c.seen[uri] = true
		c.links = append(c.links, uri)
	}
}
