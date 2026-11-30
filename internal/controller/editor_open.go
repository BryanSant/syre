package controller

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/protocol"
)

// Open in editor (SYR-KQNW8): the file viewer's button opens a file in the user's own
// editor, on the machine the hub runs on. That is the screen the user is looking at only
// when the browser is on this machine too, so the routes answer only a direct loopback
// request (auth.IsLocalRequest: not a LAN, Tailscale or proxied browser) and only for a
// file on the hub's machine: a saved session, or a file on a machine connected over
// loopback. A file is named as the viewer names it (a session and a path inside its
// folders, or a saved-session name); the worker checks the path as it does for the
// viewer, and the program runs directly, with nothing from the request but that path.

// editorRequest is the body of POST .../open-in-editor.
type editorRequest struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

func (s *Server) editorCommand() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return strings.TrimSpace(s.cfg.Editor.Command)
}

func (s *Server) openInEditor(path string, line int) error {
	if s.openFile != nil {
		return s.openFile(path, line)
	}
	return openeditor.Launcher{Command: s.editorCommand()}.Open(path, line)
}

// editorLocal answers 403 itself unless the request is from this machine.
func editorLocal(w http.ResponseWriter, r *http.Request) bool {
	if auth.IsLocalRequest(r) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "files open in an editor only from a browser on the machine that holds them"})
	return false
}

// handleEditorAvailable serves GET /api/{chats,tasks}/{id}/open-in-editor: whether the
// viewer may show the button for this session's files.
func (s *Server) handleEditorAvailable(w http.ResponseWriter, r *http.Request, sc fileScope) {
	writeJSON(w, http.StatusOK, map[string]bool{"available": auth.IsLocalRequest(r) && s.hub.IsWorkerLocal(sc.workerID)})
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
	if sc.workerID != "" && s.hub.IsWorkerConnected(sc.workerID) && !s.hub.IsWorkerLocal(sc.workerID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "the file is on another machine"})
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
	s.launchEditor(w, res.Path, body.Line)
}

// handleSavedEditorAvailable serves GET /api/saved-sessions/{name}/open-in-editor.
func (s *Server) handleSavedEditorAvailable(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"available": auth.IsLocalRequest(r)})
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
	s.launchEditor(w, full, 0)
}

func (s *Server) launchEditor(w http.ResponseWriter, path string, line int) {
	if err := s.openInEditor(path, line); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
