package observe

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"time"
)

// agyHistory follows one agy data dir's history.jsonl, the prompt history agy appends a
// line to for every prompt and slash command typed (agy 1.5.19):
//
//	{"display":"…","timestamp":1795913464476,"workspace":"/var/tmp/w"}
//	{"display":"…","timestamp":…,"workspace":"/var/tmp/w","conversationId":"ef114824-…"}
//	{"display":"/exit","timestamp":…,"workspace":"…","conversationId":"…","type":"slash_command"}
//
// workspace is the dir agy runs in. A conversation's first prompt is written before the
// conversation exists, so it has no conversationId: it is matched to the conversation
// whose first step was created at the same time. Prompts given on the command line
// (agy -i "…") are not written at all.
//
// The file is read incrementally: each update reads only what was appended since.
type agyHistory struct {
	path   string
	offset int64 // bytes consumed: up to the end of the last complete line
	byID   map[string]string
	anon   []agyAnonLine // lines without a conversation id, oldest first
}

type agyAnonLine struct {
	at        time.Time
	workspace string
	// claimedBy is the conversation matched to the line; claimD is how long after the
	// line that conversation's first step was created.
	claimedBy string
	claimD    time.Duration
}

// agyHistoryAnonMax bounds the id-less lines kept: only recent ones can still match a
// conversation that discovery hasn't mapped yet.
const agyHistoryAnonMax = 1000

// agyHistoryMatch is how long after an id-less line the conversation's first step may
// be created: agy writes the line as the prompt is sent and creates the step right
// after (5-15 ms later on agy 1.5.19). agyHistorySkew lets the step's time come a
// little before the line's.
const (
	agyHistoryMatch = 2 * time.Second
	agyHistorySkew  = 500 * time.Millisecond
)

// agyHistoryChunk caps one read; the rest is read on the next update.
const agyHistoryChunk = 4 << 20

// update reads what was appended since the last call. A file that shrank was rewritten
// and is read again from the start.
func (h *agyHistory) update() {
	info, err := os.Stat(h.path)
	if err != nil {
		return
	}
	size := info.Size()
	if size < h.offset {
		h.offset, h.byID, h.anon = 0, nil, nil
	}
	if size == h.offset {
		return
	}
	f, err := os.Open(h.path)
	if err != nil {
		return
	}
	defer f.Close()
	n := size - h.offset
	if n > agyHistoryChunk {
		n = agyHistoryChunk
	}
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, h.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	buf = buf[:got]
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		if int64(got) == agyHistoryChunk {
			h.offset += int64(got) // one line longer than a chunk: skip it
		}
		return // a line still being written
	}
	h.parse(buf[:end+1])
	h.offset += int64(end + 1)
}

// parse records complete lines.
func (h *agyHistory) parse(b []byte) {
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var r struct {
			Timestamp      int64  `json:"timestamp"`
			Workspace      string `json:"workspace"`
			ConversationID string `json:"conversationId"`
		}
		if json.Unmarshal(line, &r) != nil || r.Workspace == "" {
			continue
		}
		if r.ConversationID != "" {
			if h.byID == nil {
				h.byID = map[string]string{}
			}
			h.byID[r.ConversationID] = r.Workspace
			continue
		}
		if r.Timestamp <= 0 {
			continue
		}
		h.anon = append(h.anon, agyAnonLine{at: time.UnixMilli(r.Timestamp), workspace: r.Workspace})
		if len(h.anon) > agyHistoryAnonMax {
			h.anon = append(h.anon[:0:0], h.anon[len(h.anon)-agyHistoryAnonMax:]...)
		}
	}
}

// cwd is the conversation's workspace as history records it: from a line naming it,
// else from the id-less line just before its first step (created; zero when unknown).
// An id-less line goes to one conversation only, the one created nearest to it.
func (h *agyHistory) cwd(id string, created time.Time) string {
	if ws, ok := h.byID[id]; ok {
		return ws
	}
	if created.IsZero() {
		return ""
	}
	for i := len(h.anon) - 1; i >= 0; i-- {
		l := &h.anon[i]
		d := created.Sub(l.at)
		if d < -agyHistorySkew || d > agyHistoryMatch {
			continue
		}
		if l.claimedBy != "" && l.claimedBy != id && agyAbs(l.claimD) <= agyAbs(d) {
			continue // a conversation created nearer to it has it
		}
		l.claimedBy, l.claimD = id, d
		return l.workspace
	}
	return ""
}

func agyAbs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
