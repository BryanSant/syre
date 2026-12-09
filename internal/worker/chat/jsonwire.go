package chat

// JSON helpers shared by the stdio protocol engines (claude stream-json, ACP and
// codex JSON-RPC) and the CLI probes. encoding/json/v2 rejects invalid UTF-8 and
// duplicate object names, but agent output (tool results, terminal output, file
// contents) is not guaranteed to be clean. A single bad byte or a repeated key
// must not drop a protocol line or fail a reply, so incoming lines are repaired
// before decoding, decoding tolerates both (last duplicate wins, as in v1), and
// outgoing messages are encoded with invalid bytes replaced by U+FFFD.
//
// Member names ARE matched case-sensitively (the v2 default): every wire struct
// carries the exact tag its protocol uses.

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"unicode/utf8"
)

var replacementChar = []byte("�")

// validUTF8 returns line unchanged when it is valid UTF-8, else a copy with
// each invalid sequence replaced by U+FFFD.
func validUTF8(line []byte) []byte {
	if utf8.Valid(line) {
		return line
	}
	return bytes.ToValidUTF8(line, replacementChar)
}

// maxProtocolLine caps one line of an agent's stdio protocol.
const maxProtocolLine = 64 << 20

// lineReader reads an agent's line-delimited stdio protocol. Lines split on LF (never
// U+2028/U+2029), lose a trailing CR, and are repaired to valid UTF-8. A line longer
// than its cap is drained and skipped, not fatal: the reader keeps reading, so the agent
// never blocks writing to a pipe nobody reads, and a buffered line costs at most the cap.
// Its API is bufio.Scanner's.
type lineReader struct {
	br      *bufio.Reader
	max     int
	buf     []byte
	line    []byte
	err     error
	skipped int // lines over the cap
}

func newLineReader(r io.Reader, max int) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64<<10), max: max}
}

// Scan advances to the next non-empty line; false at the end of the input.
func (l *lineReader) Scan() bool {
	for l.err == nil {
		l.buf = l.buf[:0]
		over := false
		for {
			chunk, err := l.br.ReadSlice('\n')
			if !over && len(l.buf)+len(chunk) > l.max+2 { // +2: the CRLF is not the line's
				over, l.buf = true, l.buf[:0]
			}
			if !over {
				l.buf = append(l.buf, chunk...)
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			l.err = err
			break
		}
		if over {
			l.skipped++
			continue
		}
		line := bytes.TrimSuffix(bytes.TrimSuffix(l.buf, []byte{'\n'}), []byte{'\r'})
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		l.line = validUTF8(line)
		return true
	}
	l.line = nil
	return false
}

// Bytes is the current line, valid until the next Scan.
func (l *lineReader) Bytes() []byte { return l.line }

// Err is the read error that ended the input; nil at a clean EOF.
func (l *lineReader) Err() error {
	if errors.Is(l.err, io.EOF) {
		return nil
	}
	return l.err
}

// agentDecodeOpts decode JSON produced by agent CLIs and their protocols.
var agentDecodeOpts = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// unmarshal decodes agent-produced JSON leniently (see agentDecodeOpts).
func unmarshal(b []byte, v any) error {
	return json.Unmarshal(b, v, agentDecodeOpts)
}

// lineOpts encode messages for the stdio protocols: invalid UTF-8 in strings is
// replaced instead of failing, and map keys are sorted (as v1 did) so traces and
// logs are stable.
var lineOpts = json.JoinOptions(jsontext.AllowInvalidUTF8(true), json.Deterministic(true))

// marshalLine encodes v for a line-delimited stdio protocol.
func marshalLine(v any) ([]byte, error) {
	return json.Marshal(v, lineOpts)
}
