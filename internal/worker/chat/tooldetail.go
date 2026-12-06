package chat

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Tool call detail (SYR-3K9GB, SYR-4BX4X): an edit-kind call's whole input when its card
// input is cut, and the files it changed as they were before and after it. The worker
// sends them once with the call's events; the hub stores them apart from the transcript.

// binarySniff is how much of a file is looked at for a NUL byte (binary content).
const binarySniff = 8 << 10

// SetFullInput keeps an edit-kind call's whole input (redacted) in tc.FullInput when it
// is longer than cardMax, what the card's input keeps; past protocol.ToolFullInputMax
// only its head is kept.
func SetFullInput(tc *protocol.AgentToolCall, raw string, cardMax int, redact func(string) string) {
	if tc == nil || tc.Kind != protocol.ToolEdit || len(raw) <= cardMax {
		return
	}
	full := redact(raw)
	if len(full) <= cardMax {
		return
	}
	if len(full) > protocol.ToolFullInputMax {
		full, tc.FullInputTruncated = headCut(full, protocol.ToolFullInputMax), true
	}
	tc.FullInput = full
}

// headCut is s's first max bytes, cut on a rune boundary (no marker: it is content).
func headCut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// fileState is a file as read at one moment. known false: it could not be read (not
// "missing"); big: over protocol.ToolSnapshotMax (no content); binary: NUL bytes.
type fileState struct {
	known, exists, big, binary bool
	content                    string
}

// text reports whether the state has usable text content.
func (f fileState) text() bool { return f.known && f.exists && !f.big && !f.binary }

// readFileState reads path for a snapshot.
func readFileState(path string) fileState {
	fh, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileState{known: true}
		}
		return fileState{}
	}
	defer fh.Close()
	if st, err := fh.Stat(); err != nil || st.IsDir() {
		return fileState{}
	}
	b, err := io.ReadAll(io.LimitReader(fh, protocol.ToolSnapshotMax+1))
	if err != nil {
		return fileState{}
	}
	f := fileState{known: true, exists: true}
	if bytes.IndexByte(b[:min(len(b), binarySniff)], 0) >= 0 {
		f.binary = true
		return f
	}
	if len(b) > protocol.ToolSnapshotMax {
		f.big = true
		return f
	}
	f.content = string(b)
	return f
}

// beforeRule works out a file's content before a call from the file after it: the
// content, whether the call created the file, and whether it is known at all.
type beforeRule func(after string) (before string, created, ok bool)

// snapshotFile is the AgentToolFile for path, read now (after the call), from its state
// at the call's start and the call's before rule. ok false: nothing worth keeping.
func snapshotFile(path string, start fileState, rule beforeRule, redact func(string) string) (protocol.AgentToolFile, bool) {
	after := readFileState(path)
	f := protocol.AgentToolFile{Path: path}
	switch {
	case !after.known:
		return f, false
	case after.binary || start.binary:
		f.Binary = true
		return f, true
	case after.big:
		f.Truncated = true
		return f, true
	case !after.exists:
		// Deleted (or never written): only the start read can tell what it was.
		if !start.text() {
			return f, false
		}
	default:
		f.HasAfter, f.After = true, redact(after.content)
	}
	switch {
	case !after.exists:
		f.HasBefore, f.Before = true, redact(start.content)
	case start.big:
		f.Truncated = true
	default:
		before, created, ok := rule(after.content)
		switch {
		case !ok:
		case created:
			f.HasBefore, f.Created = true, true
		case len(before) > protocol.ToolSnapshotMax:
			f.Truncated = true
		default:
			f.HasBefore, f.Before = true, redact(before)
		}
	}
	return f, true
}

// editOp is one string replacement of a Claude Edit or MultiEdit.
type editOp struct {
	old, new string
	all      bool
}

// applyEdits forward-applies ops the way Claude's Edit does: each old string must occur
// (exactly once unless all); an empty old string writes a new (empty) file.
func applyEdits(s string, ops []editOp) (string, bool) {
	for _, op := range ops {
		if op.old == "" {
			if s != "" {
				return "", false
			}
			s = op.new
			continue
		}
		n := strings.Count(s, op.old)
		if n == 0 || (n > 1 && !op.all) {
			return "", false
		}
		if op.all {
			s = strings.ReplaceAll(s, op.old, op.new)
		} else {
			s = strings.Replace(s, op.old, op.new, 1)
		}
	}
	return s, true
}

// reverseEdits undoes ops on after when that is unambiguous (each new string occurs
// exactly once, no replace_all), checked by applying ops again.
func reverseEdits(after string, ops []editOp) (string, bool) {
	s := after
	for i := len(ops) - 1; i >= 0; i-- {
		op := ops[i]
		switch {
		case op.all:
			return "", false
		case op.old == "":
			if i != 0 || s != op.new {
				return "", false
			}
			s = ""
		case op.new == "" || strings.Count(s, op.new) != 1:
			return "", false
		default:
			s = strings.Replace(s, op.new, op.old, 1)
		}
	}
	if got, ok := applyEdits(s, ops); !ok || got != after {
		return "", false
	}
	return s, true
}

// editBefore is the before rule of an Edit/MultiEdit: the start read when applying the
// edits to it gives the file after (it did not race the tool), else the file after
// with the edits undone when that is unambiguous.
func editBefore(ops []editOp, start fileState) beforeRule {
	return func(after string) (string, bool, bool) {
		if start.known && !start.exists {
			if got, ok := applyEdits("", ops); ok && got == after {
				return "", true, true
			}
		}
		if start.text() {
			if got, ok := applyEdits(start.content, ops); ok && got == after {
				return start.content, false, true
			}
		}
		if b, ok := reverseEdits(after, ops); ok {
			return b, len(ops) > 0 && ops[0].old == "" && start.known && !start.exists, true
		}
		return "", false, false
	}
}

// replaceBefore is the before rule of a whole-file write (Claude's Write, a Codex file
// change): missing at the start means created; a start read that differs from the
// file after is the before; the same content tells nothing (the read may have raced).
func replaceBefore(start fileState) beforeRule {
	return func(after string) (string, bool, bool) {
		switch {
		case start.known && !start.exists:
			return "", true, true
		case start.text() && start.content != after:
			return start.content, false, true
		}
		return "", false, false
	}
}

// absPath resolves an agent's path against the session cwd.
func absPath(p, cwd string) string {
	if p == "" || filepath.IsAbs(p) || cwd == "" {
		return p
	}
	return filepath.Join(cwd, p)
}

// claudeEdit is an edit-kind Claude call waiting for its result: what is needed to
// snapshot its file then.
type claudeEdit struct {
	path  string
	rule  beforeRule
	start fileState
}

// claudeEditStart reads the file of a Claude Edit/MultiEdit/Write call as it starts.
// nil: the tool is not one that is snapshotted.
func claudeEditStart(name string, input jsontext.Value, cwd string) *claudeEdit {
	var in struct {
		FilePath   string `json:"file_path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
		Edits      []struct {
			OldString  string `json:"old_string"`
			NewString  string `json:"new_string"`
			ReplaceAll bool   `json:"replace_all"`
		} `json:"edits"`
	}
	switch name {
	case "Write", "Edit", "MultiEdit":
	default:
		return nil
	}
	if unmarshal(input, &in) != nil || in.FilePath == "" {
		return nil
	}
	e := &claudeEdit{path: absPath(in.FilePath, cwd)}
	if !filepath.IsAbs(e.path) {
		return nil
	}
	e.start = readFileState(e.path)
	switch name {
	case "Write":
		e.rule = replaceBefore(e.start)
	case "Edit":
		e.rule = editBefore([]editOp{{old: in.OldString, new: in.NewString, all: in.ReplaceAll}}, e.start)
	case "MultiEdit":
		ops := make([]editOp, len(in.Edits))
		for i, x := range in.Edits {
			ops[i] = editOp{old: x.OldString, new: x.NewString, all: x.ReplaceAll}
		}
		e.rule = editBefore(ops, e.start)
	}
	return e
}

// files snapshots the edit's file now that the call has completed.
func (e *claudeEdit) files(redact func(string) string) []protocol.AgentToolFile {
	if f, ok := snapshotFile(e.path, e.start, e.rule, redact); ok {
		return []protocol.AgentToolFile{f}
	}
	return nil
}
