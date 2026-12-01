package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Open in editor (SYR-KQNW8, SYR-86XC0): the file viewer's button opens a file in the
// user's own editor on the hub's machine. That is the screen the user is looking at
// only when the browser is on this machine too, so the hub launches only for a direct
// loopback request (auth.IsLocalRequest: not a LAN, Tailscale or proxied browser); other
// browsers open their own editor through its URL scheme (the web app, SYR-6AWRA).
//
// A file is named as the viewer names it (a session and a path inside its folders, or a
// saved-session name); the worker checks the path as it does for the viewer. Then, from
// the hub's point of view:
//
//  1. a file on the hub's machine opens directly;
//  2. a file on another machine opens over SSH when the chosen editor can (VS Code's
//     Remote-SSH, Zed, Kate, Neovim) and the machine's SSH host answers (SYR-M49TC);
//  3. otherwise the hub copies the file into its cache, read-only, and opens the copy
//     (SYR-SVPVP).
//
// The program runs directly, with nothing from the request but that path and line.

// editorRequest is the body of POST .../open-in-editor.
type editorRequest struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// editorResult is the answer to an open: how the file was opened and in what.
type editorResult struct {
	OK bool `json:"ok"`
	// Mode is "local", "remote" (over SSH) or "copy" (a read-only copy).
	Mode    string `json:"mode"`
	Editor  string `json:"editor"`
	Machine string `json:"machine,omitempty"`
	// Reason says why a remote file opened as a copy.
	Reason string `json:"reason,omitempty"`
}

// remoteCopyMax bounds a read-only copy.
const remoteCopyMax = 64 << 20

// remoteCopyMaxAge is how long copies are kept before the hub deletes them at startup.
const remoteCopyMaxAge = 7 * 24 * time.Hour

func (s *Server) editorFor(ctx context.Context) openeditor.Launcher {
	l := s.editorLauncher(ctx)
	l.Start = s.editorStart
	return l
}

// editorLocal answers 403 itself unless the request is from this machine.
func editorLocal(w http.ResponseWriter, r *http.Request) bool {
	if auth.IsLocalRequest(r) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "the hub opens editors only for a browser on its own machine"})
	return false
}

// editorAvailability is GET .../open-in-editor: whether the hub opens files for this
// browser (Hub), and the file's machine, so another browser can open its own editor.
type editorAvailability struct {
	Available bool `json:"available"`
	// Hub is set when the hub launches the editor (a browser on the hub's machine).
	Hub     bool                `json:"hub"`
	Machine *editorMachineBrief `json:"machine,omitempty"`
}

type editorMachineBrief struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	Hostname string `json:"hostname,omitempty"`
	// HubLocal is set for the hub's own machine.
	HubLocal bool   `json:"hub_local"`
	SSHHost  string `json:"ssh_host,omitempty"`
}

// handleEditorAvailable serves GET /api/{chats,tasks}/{id}/open-in-editor.
func (s *Server) handleEditorAvailable(w http.ResponseWriter, r *http.Request, sc fileScope) {
	local := auth.IsLocalRequest(r)
	out := editorAvailability{Hub: local, Available: local && sc.workerID != "" && len(sc.dirs) > 0}
	if sc.workerID != "" {
		if wk, err := s.store.GetWorker(r.Context(), sc.workerID); err == nil {
			host, _ := s.sshHost(r.Context(), wk.ID)
			out.Machine = &editorMachineBrief{ID: wk.ID, Name: wk.Name, OS: wk.OS, Hostname: s.hub.workerHostname(wk.ID), HubLocal: s.hub.IsWorkerLocal(wk.ID), SSHHost: host}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleOpenInEditor serves POST /api/{chats,tasks}/{id}/open-in-editor.
func (s *Server) handleOpenInEditor(w http.ResponseWriter, r *http.Request, sc fileScope) {
	if !editorLocal(w, r) {
		return
	}
	var body editorRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	path := strings.TrimSpace(body.Path)
	if path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	if len(sc.dirs) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "outside the session's folder"})
		return
	}
	// The same check the viewer's read makes: the file is there, inside the session's folders.
	env, ok := s.workerRPC(w, r, sc, protocol.MsgFSRead, protocol.FSReadRequest{Path: path, Roots: sc.dirs})
	if !ok {
		return
	}
	res, err := protocol.DecodePayload[protocol.FSReadResult](env)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	switch res.Code {
	case "":
	case protocol.FSReadOutside:
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "outside the session's folder"})
		return
	case protocol.FSReadNotFound:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": res.Error})
		return
	}
	ed := s.editorFor(r.Context())
	if s.hub.IsWorkerLocal(sc.workerID) {
		s.launchEditor(w, ed, res.Path, body.Line)
		return
	}

	wk, err := s.store.GetWorker(r.Context(), sc.workerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	reason := ""
	if rv, err := ed.Resolve(); err == nil && rv.Kind == "editor" && rv.Editor.CanRemote(homeDir()) {
		host, err := s.sshHost(r.Context(), wk.ID)
		if err == nil {
			err = s.sshProbes.check(r.Context(), host, s.sshProbe, false)
		}
		if err == nil {
			rv, err := ed.OpenRemote(host, wk.OS, res.Path, body.Line)
			if err == nil {
				writeJSON(w, http.StatusOK, editorResult{OK: true, Mode: "remote", Editor: rv.Name(), Machine: wk.Name})
				return
			}
			if !errors.Is(err, openeditor.ErrNoRemote) {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		} else {
			reason = fmt.Sprintf("%s isn't reachable over SSH (%s)", wk.Name, firstLine(err.Error()))
		}
	} else if err == nil {
		reason = rv.Name() + " can't open files over SSH"
	}

	copyPath, err := s.copyRemoteFile(r.Context(), sc, wk, res)
	if err != nil {
		var he httpError
		if errors.As(err, &he) {
			writeJSON(w, he.code, map[string]string{"error": he.msg})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	rv, err := ed.Open(copyPath, body.Line)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, editorResult{OK: true, Mode: "copy", Editor: rv.Name(), Machine: wk.Name, Reason: reason})
}

type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

// handleSavedEditorAvailable serves GET /api/saved-sessions/{name}/open-in-editor.
func (s *Server) handleSavedEditorAvailable(w http.ResponseWriter, r *http.Request) {
	local := auth.IsLocalRequest(r)
	writeJSON(w, http.StatusOK, editorAvailability{Available: local, Hub: local})
}

// handleOpenSavedInEditor serves POST /api/saved-sessions/{name}/open-in-editor.
func (s *Server) handleOpenSavedInEditor(w http.ResponseWriter, r *http.Request) {
	if !editorLocal(w, r) {
		return
	}
	name := r.PathValue("name")
	if !validSavedSessionName(name) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid saved session name"})
		return
	}
	dir, err := s.sessionsDir()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	full := filepath.Join(dir, name)
	fi, err := os.Stat(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "saved session not found"})
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	case !fi.Mode().IsRegular():
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a file"})
		return
	}
	s.launchEditor(w, s.editorFor(r.Context()), full, 0)
}

func (s *Server) launchEditor(w http.ResponseWriter, ed openeditor.Launcher, path string, line int) {
	rv, err := ed.Open(path, line)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, editorResult{OK: true, Mode: "local", Editor: rv.Name()})
}

// --- read-only copies (SYR-SVPVP) ---------------------------------------------------

// remoteCopiesDir is where read-only copies of other machines' files go: the user's
// cache folder (not a RAM-backed /tmp), syre/remote.
func (s *Server) remoteCopiesDir() (string, error) {
	if s.remoteCopyDir != "" {
		return s.remoteCopyDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "syre", "remote"), nil
}

// remoteCopyPath is where the copy of path (on machine, which runs remoteOS) goes under
// root: root/<machine>/<path segments>, so the editor shows the real file name. A Windows
// drive becomes a segment ("C"); "..", empty and dot segments are dropped, and characters
// a file name can't hold on this OS become "_".
func remoteCopyPath(root, machine, remoteOS, path string) (string, error) {
	p := path
	if remoteOS == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	var segs []string
	for _, seg := range strings.Split(p, "/") {
		seg = strings.TrimSuffix(seg, ":") // a drive letter
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		segs = append(segs, safeSegment(seg))
	}
	if len(segs) == 0 {
		return "", errors.New("the file path is empty")
	}
	m := safeSegment(machine)
	if m == "" {
		m = "machine"
	}
	return filepath.Join(append([]string{root, m}, segs...)...), nil
}

func safeSegment(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, s)
	if s == "." || s == ".." {
		return "_"
	}
	if runtime.GOOS == "windows" {
		s = strings.TrimRight(s, ". ") // Windows drops trailing dots and spaces
		if s == "" {
			return "_"
		}
	}
	return s
}

// copyRemoteFile copies the original bytes of meta (already checked by the worker) into
// the cache, read-only, replacing an earlier copy, and returns its path.
func (s *Server) copyRemoteFile(ctx context.Context, sc fileScope, wk store.Worker, meta protocol.FSReadResult) (string, error) {
	if meta.Version == "" {
		return "", httpError{http.StatusNotImplemented, "that machine's syred is too old to copy files; update it"}
	}
	if meta.Size > remoteCopyMax {
		return "", httpError{http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is too large to copy (%d MB at most)", remoteCopyMax>>20)}
	}
	root, err := s.remoteCopiesDir()
	if err != nil {
		return "", err
	}
	dst, err := remoteCopyPath(root, wk.Name, wk.OS, meta.Path)
	if err != nil {
		return "", httpError{http.StatusBadRequest, err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".syre-copy-*")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	for offset := int64(0); offset < meta.Size; {
		want := min(protocol.FileReadChunkMax, meta.Size-offset)
		rpcCtx, cancel := context.WithTimeout(ctx, fileViewerTimeout)
		env, err := s.hub.RequestWorker(rpcCtx, sc.workerID, protocol.MsgFSRead, protocol.FSReadRequest{
			Path: meta.Path, Roots: sc.dirs, Bytes: want, Offset: offset, Version: meta.Version,
		})
		cancel()
		if err != nil {
			return "", err
		}
		res, err := protocol.DecodePayload[protocol.FSReadResult](env)
		if err != nil {
			return "", err
		}
		if res.Code != "" || res.Version != meta.Version || int64(len(res.Data)) != want {
			return "", httpError{http.StatusConflict, "the file changed while it was being copied; try again"}
		}
		if _, err := tmp.Write(res.Data); err != nil {
			return "", err
		}
		offset += want
	}
	if err := tmp.Chmod(0o444); err != nil && runtime.GOOS != "windows" {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		_ = os.Chmod(tmp.Name(), 0o444) // sets the read-only attribute
	}
	// An earlier copy is read-only: Windows can neither replace nor delete it until it
	// is writable again.
	_ = os.Chmod(dst, 0o644)
	_ = os.Remove(dst)
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", err
	}
	// The copy's modification time is when it was made, which pruning reads.
	return dst, nil
}

// pruneRemoteCopies deletes copies older than remoteCopyMaxAge (by when they were made)
// and the folders left empty. The hub runs it at startup.
func pruneRemoteCopies(root string, now time.Time) {
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root {
				dirs = append(dirs, p)
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if now.Sub(fi.ModTime()) > remoteCopyMaxAge {
			_ = os.Chmod(p, 0o644)
			_ = os.Remove(p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- { // deepest first
		_ = os.Remove(dirs[i]) // fails while not empty
	}
}

// PruneRemoteCopies runs pruneRemoteCopies on the hub's copies folder.
func (s *Server) PruneRemoteCopies() {
	if root, err := s.remoteCopiesDir(); err == nil {
		pruneRemoteCopies(root, time.Now())
	}
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}
