package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The file viewer's hub side (SYR-AGZBX, SYR-3K9GB, SYR-4BX4X). An edit call's full
// input and file snapshots come from the worker with the call's events; the hub keeps
// them out of chat_events and browsers, stores them as the call's detail and marks the
// call HasDetail. Browsers fetch the detail, a session's repo roots and a file's
// current content through the routes below, for agent chats (scope chats) and tasks,
// observed sessions included (scope tasks).

const fileViewerTimeout = 15 * time.Second

func (s *Server) registerFileViewerRoutes() {
	for _, sc := range []struct {
		prefix string
		kind   ids.Kind
		scope  func(*Server, context.Context, string) (fileScope, error)
	}{
		{"/api/chats/{id}", ids.Chat, (*Server).chatFileScope},
		{"/api/tasks/{id}", ids.Task, (*Server).taskFileScope},
	} {
		scope := sc.scope
		s.mux.Handle("GET "+sc.prefix+"/path-roots", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handlePathRoots))))
		s.mux.Handle("GET "+sc.prefix+"/tool-calls/{callId}/detail", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handleToolCallDetail))))
		s.mux.Handle("GET "+sc.prefix+"/file", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handleSessionFile))))
		s.mux.Handle("GET "+sc.prefix+"/image", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handleSessionImage))))
		s.mux.Handle("GET "+sc.prefix+"/open-in-editor", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handleEditorAvailable))))
		s.mux.Handle("POST "+sc.prefix+"/open-in-editor", s.requireBrowserAuth(s.byRef(sc.kind, s.fileViewerHandler(scope, s.handleOpenInEditor))))
	}
}

// fileScope is what the file viewer needs of a session: its machine, its folders (listed
// by path-roots; they do not confine file reads, which the worker governs by OS
// permissions and its allowed_roots) and where a tool call's detail is (the hub's store
// for a chat, the machine for an observed session).
type fileScope struct {
	workerID string
	cwd      string
	dirs     []string
	chatID   string
	observed string // the observed session's external id
}

func (sc *fileScope) addDir(d string) {
	d = strings.TrimSpace(d)
	if d == "" {
		return
	}
	for _, x := range sc.dirs {
		if x == d {
			return
		}
	}
	sc.dirs = append(sc.dirs, d)
}

func (sc *fileScope) addTask(t store.Task) {
	sc.addDir(t.EffectiveDir)
	sc.addDir(t.Workdir)
	for _, wt := range t.Checkouts {
		sc.addDir(wt.Path)
	}
}

func (s *Server) chatFileScope(ctx context.Context, id string) (fileScope, error) {
	cs, err := s.store.GetChatSession(ctx, id)
	if err != nil {
		return fileScope{}, err
	}
	sc := fileScope{workerID: cs.WorkerID, cwd: cs.Cwd, chatID: cs.ID}
	sc.addDir(cs.Cwd)
	if cs.TaskID != "" {
		if t, err := s.store.GetTask(ctx, cs.TaskID); err == nil {
			sc.addTask(t)
		}
	}
	return sc, nil
}

func (s *Server) taskFileScope(ctx context.Context, id string) (fileScope, error) {
	t, err := s.store.GetTask(ctx, id)
	if err != nil {
		return fileScope{}, err
	}
	sc := fileScope{workerID: t.WorkerID, cwd: t.EffectiveDir}
	if sc.cwd == "" {
		sc.cwd = t.Workdir
	}
	sc.addTask(t)
	if t.Origin == protocol.TaskOriginExternal && t.ExternalID != "" {
		sc.observed = t.ExternalID
	} else if cs, err := s.store.GetChatSessionByTaskID(ctx, t.ID); err == nil {
		sc.chatID = cs.ID
		sc.addDir(cs.Cwd)
	}
	return sc, nil
}

func (s *Server) fileViewerHandler(scope func(*Server, context.Context, string) (fileScope, error), next func(http.ResponseWriter, *http.Request, fileScope)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc, err := scope(s, r.Context(), r.PathValue("id"))
		switch {
		case errors.Is(err, store.ErrNotFound):
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		case err != nil:
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		next(w, r, sc)
	}
}

// workerRPC asks the session's machine, answering 503 itself when it is offline.
func (s *Server) workerRPC(w http.ResponseWriter, r *http.Request, sc fileScope, msgType string, payload any) (protocol.Envelope, bool) {
	if sc.workerID == "" || !s.hub.IsWorkerConnected(sc.workerID) {
		hubapi.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "machine offline"})
		return protocol.Envelope{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), fileViewerTimeout)
	defer cancel()
	env, err := s.hub.RequestWorker(ctx, sc.workerID, msgType, payload)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return protocol.Envelope{}, false
	}
	return env, true
}

// handlePathRoots serves GET /api/{chats,tasks}/{id}/path-roots.
func (s *Server) handlePathRoots(w http.ResponseWriter, r *http.Request, sc fileScope) {
	env, ok := s.workerRPC(w, r, sc, protocol.MsgFSRoots, protocol.FSRootsRequest{Dirs: sc.dirs})
	if !ok {
		return
	}
	res, err := protocol.DecodePayload[protocol.FSRootsResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if res.Error != "" {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": res.Error})
		return
	}
	if res.Roots == nil {
		res.Roots = []protocol.FSRoot{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"home": res.Home, "cwd": sc.cwd, "roots": res.Roots})
}

// toolCallDetail is a tool call's detail as the browser gets it.
type toolCallDetail struct {
	Input          string                   `json:"input,omitempty"`
	InputTruncated bool                     `json:"input_truncated"`
	Files          []protocol.AgentToolFile `json:"files,omitempty"`
}

// handleToolCallDetail serves GET /api/{chats,tasks}/{id}/tool-calls/{callId}/detail.
func (s *Server) handleToolCallDetail(w http.ResponseWriter, r *http.Request, sc fileScope) {
	callID := r.PathValue("callId")
	notFound := func() {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no detail for that tool call"})
	}
	switch {
	case sc.observed != "":
		env, ok := s.workerRPC(w, r, sc, protocol.MsgObservedToolDetail, protocol.ObservedToolDetailRequest{ExternalID: sc.observed, CallID: callID})
		if !ok {
			return
		}
		res, err := protocol.DecodePayload[protocol.ObservedToolDetail](env)
		if err != nil || !res.Found {
			notFound()
			return
		}
		hubapi.WriteJSON(w, http.StatusOK, toolCallDetail{Input: res.Input, InputTruncated: res.InputTruncated})
	case sc.chatID != "":
		d, err := s.store.GetChatToolDetail(r.Context(), sc.chatID, callID)
		if errors.Is(err, store.ErrNotFound) {
			notFound()
			return
		}
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		out := toolCallDetail{Input: d.Input, InputTruncated: d.InputTruncated}
		if d.FilesJSON != "" {
			_ = json.Unmarshal([]byte(d.FilesJSON), &out.Files, protocol.JSONOptions)
		}
		hubapi.WriteJSON(w, http.StatusOK, out)
	default:
		notFound()
	}
}

// handleSessionFile serves GET /api/{chats,tasks}/{id}/file?path=: the file as it is now
// on the session's machine.
func (s *Server) handleSessionFile(w http.ResponseWriter, r *http.Request, sc fileScope) {
	path := r.URL.Query().Get("path")
	if strings.TrimSpace(path) == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	env, ok := s.workerRPC(w, r, sc, protocol.MsgFSRead, protocol.FSReadRequest{Path: path})
	if !ok {
		return
	}
	res, err := protocol.DecodePayload[protocol.FSReadResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if writeFSError(w, res.Code, res.Error, "file") {
		return
	}
	switch r.URL.Query().Get("view") {
	case "image":
		if !isSafeImageMIME(res.MediaType) && res.MediaType != "image/svg+xml" {
			hubapi.WriteJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported image type"})
			return
		}
		s.serveFileBytes(w, r, sc, path, res, false)
	case "download":
		// Any file: the original bytes, not the viewer's redacted text (Open in editor's
		// download for a browser with no editor URL, SYR-6AWRA).
		s.serveFileBytes(w, r, sc, path, res, true)
	default:
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{
			"path": res.Path, "content": res.Content, "size": res.Size, "truncated": res.Truncated, "binary": res.Binary,
			"media_type": res.MediaType, "modified": res.Modified, "can_download": res.Binary && res.Version != "",
		})
	}
}

// serveFileBytes streams original file bytes over the worker's uncompressed bulk channel
// without base64 encoding or buffering the whole file on either machine. Supports single
// byte-range requests (HTTP 206) for media seeking.
func (s *Server) serveFileBytes(w http.ResponseWriter, r *http.Request, sc fileScope, filename string, meta protocol.FSReadResult, attachment bool) {
	if meta.Version == "" {
		hubapi.WriteJSON(w, http.StatusNotImplemented, map[string]string{"error": "this worker does not support original file bytes"})
		return
	}
	offset, length, partial, ok := parseSingleByteRange(r.Header.Get("Range"), meta.Size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", meta.Size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	ready, body, err := s.hub.PullStream(r.Context(), sc.workerID, protocol.StreamOpen{
		Kind:    protocol.StreamKindFSRead,
		Path:    filename,
		Version: meta.Version,
		Offset:  offset,
		Length:  length,
	}, length)
	if err != nil {
		if errors.Is(err, errWorkerNotConnected) {
			hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "worker disconnected"})
			return
		}
		if ready.Code != "" {
			if ready.Code == protocol.FSReadInvalid {
				hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "file changed or became unavailable"})
				return
			}
			writeFSError(w, ready.Code, ready.Error, "file")
			return
		}
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer body.Close()
	if ready.Version != meta.Version || ready.Size != length {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "file changed or became unavailable"})
		return
	}

	mediaType := meta.MediaType
	if attachment {
		mediaType = "application/octet-stream"
		name := path.Base(strings.ReplaceAll(meta.Path, "\\", "/"))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	policy := "default-src 'none'; sandbox"
	if !attachment && mediaType == "image/svg+xml" {
		policy += "; style-src 'unsafe-inline'"
	}
	w.Header().Set("Content-Security-Policy", policy)
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, meta.Size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(w, body)
}

// parseSingleByteRange parses a single RFC 9110 "bytes=start-end" Range header. Absent
// or multi-range headers return the full [0, size) range (partial=false, ok=true); an
// unsatisfiable single range returns ok=false.
func parseSingleByteRange(hdr string, size int64) (offset, length int64, partial, ok bool) {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" || !strings.HasPrefix(hdr, "bytes=") {
		return 0, size, false, true
	}
	spec := strings.TrimSpace(strings.TrimPrefix(hdr, "bytes="))
	if strings.Contains(spec, ",") {
		return 0, size, false, true
	}
	startStr, endStr, found := strings.Cut(spec, "-")
	if !found || size <= 0 {
		return 0, 0, false, false
	}
	startStr, endStr = strings.TrimSpace(startStr), strings.TrimSpace(endStr)
	var start, end int64
	if startStr == "" {
		// Suffix range: bytes=-N
		n, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, false
		}
		if n > size {
			n = size
		}
		start, end = size-n, size-1
	} else {
		var err error
		start, err = strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 || start >= size {
			return 0, 0, false, false
		}
		if endStr == "" {
			end = size - 1
		} else {
			end, err = strconv.ParseInt(endStr, 10, 64)
			if err != nil || end < start {
				return 0, 0, false, false
			}
			if end >= size {
				end = size - 1
			}
		}
	}
	return start, end - start + 1, true, true
}

// handleSessionImage serves GET /api/{chats,tasks}/{id}/image?id=|path=: either an
// inline image stored by the hub for this chat (?id=) or a bounded image file on the
// session's machine (?path=), read as the worker reads any viewer file (OS permissions
// and, when configured, its allowed_roots) (SYR-5FQ0H).
func (s *Server) handleSessionImage(w http.ResponseWriter, r *http.Request, sc fileScope) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	switch {
	case id != "":
		if sc.chatID == "" {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "image not found"})
			return
		}
		img, err := s.store.GetChatImage(r.Context(), sc.chatID, id)
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "image not found"})
			return
		}
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeImageResponse(w, img.MediaType, img.Data)
	case path != "":
		env, ok := s.workerRPC(w, r, sc, protocol.MsgFSImage, protocol.FSImageRequest{
			Path: path, MaxBytes: protocol.ChatImageMax,
		})
		if !ok {
			return
		}
		res, err := protocol.DecodePayload[protocol.FSImageResult](env)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if writeFSError(w, res.Code, res.Error, "image") {
			return
		}
		writeImageResponse(w, res.MediaType, res.Data)
	default:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "id or path is required"})
	}
}

// writeFSError writes the HTTP error for a worker file read's result code (what names the
// thing read: "file", "image") and reports whether it wrote one ("" is success).
func writeFSError(w http.ResponseWriter, code, errText, what string) bool {
	switch code {
	case "":
		return false
	case protocol.FSReadOutside:
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": textutil.FirstNonBlank(errText, "access denied")})
	case protocol.FSReadNotFound:
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": what + " not found"})
	case protocol.FSReadTooLarge:
		hubapi.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": what + " exceeds size limit"})
	default:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": errText})
	}
	return true
}

func writeImageResponse(w http.ResponseWriter, mediaType string, data []byte) {
	if !isSafeImageMIME(mediaType) {
		mediaType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func isSafeImageMIME(mt string) bool {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/avif", "image/x-icon", "image/vnd.microsoft.icon":
		return true
	}
	return false
}

// keepChatImages strips inline image bytes from an incoming event before it is stored in
// chat_events or broadcast to browsers, saving them in chat_images (SYR-5FQ0H).
func (h *Hub) keepChatImages(ctx context.Context, chatID string, ev protocol.AgentChatEvent) protocol.AgentChatEvent {
	storeList := func(imgs []protocol.AgentImage) []protocol.AgentImage {
		stripped, inline := protocol.StripImageData(imgs)
		if len(inline) == 0 {
			return stripped
		}
		dropped := map[string]bool{}
		tooLarge := map[string]bool{}
		for _, img := range inline {
			if img.ID == "" || !isSafeImageMIME(img.MediaType) {
				dropped[img.ID] = true
				continue
			}
			if int64(len(img.Data)) > protocol.ChatImageMax {
				tooLarge[img.ID] = true
				continue
			}
			ok, err := h.store.PutChatImage(ctx, store.ChatImage{
				ChatID:    chatID,
				ImageID:   img.ID,
				Seq:       ev.Seq,
				MediaType: img.MediaType,
				Data:      img.Data,
			}, store.ChatImageBudget)
			if err != nil {
				h.logger.Warn("store chat image failed", "chat_id", chatID, "image_id", img.ID, "err", err)
			}
			if !ok {
				dropped[img.ID] = true
			}
		}
		for i := range stripped {
			if tooLarge[stripped[i].ID] {
				stripped[i].ID = ""
				stripped[i].TooLarge = true
			} else if dropped[stripped[i].ID] {
				stripped[i].ID = ""
			}
		}
		return stripped
	}
	if len(ev.Images) > 0 {
		ev.Images = storeList(ev.Images)
	}
	if ev.ToolCall != nil && len(ev.ToolCall.Images) > 0 {
		cp := *ev.ToolCall
		cp.Images = storeList(cp.Images)
		ev.ToolCall = &cp
	}
	if ev.Elicitation != nil && ev.Elicitation.ToolCall != nil && len(ev.Elicitation.ToolCall.Images) > 0 {
		el := *ev.Elicitation
		cp := *el.ToolCall
		cp.Images = storeList(cp.Images)
		el.ToolCall = &cp
		ev.Elicitation = &el
	}
	return ev
}

// stagedImageCache holds recently uploaded image attachment bytes until chat.send
// emits protocol.EventUserMessage and keepChatImages persists them in chat_images (SYR-XA8SV).
const (
	stagedImageTTL        = 30 * time.Minute
	stagedImageMaxEntries = 32
	stagedImageMaxBytes   = 32 << 20
)

type stagedImage struct {
	id        string
	mediaType string
	name      string
	size      int64
	tooLarge  bool
	data      []byte
	at        time.Time
}

type stagedImageCache struct {
	mu      sync.Mutex
	entries map[string]stagedImage
	bytes   int64
}

func sniffSafeImageMIME(filename string, data []byte) string {
	if len(data) > 0 {
		mt := strings.Split(http.DetectContentType(data), ";")[0]
		if isSafeImageMIME(mt) {
			return mt
		}
	}
	if ext := strings.ToLower(path.Ext(strings.ReplaceAll(filename, "\\", "/"))); ext != "" {
		mt := strings.Split(mime.TypeByExtension(ext), ";")[0]
		if isSafeImageMIME(mt) {
			return mt
		}
	}
	return ""
}

// Stage caches an uploaded image by its worker remote_path so a subsequent chat.send
// can attach it as an inline AgentImage on protocol.EventUserMessage. Returns mediaType and true
// when data is a safe image format.
func (c *stagedImageCache) Stage(remotePath, filename string, data []byte) (string, bool) {
	if remotePath == "" || len(data) == 0 {
		return "", false
	}
	mt := sniffSafeImageMIME(filename, data)
	if mt == "" {
		return "", false
	}
	now := time.Now()
	entry := stagedImage{
		id:        ids.UUID(),
		mediaType: mt,
		name:      filename,
		size:      int64(len(data)),
		at:        now,
	}
	if int64(len(data)) > protocol.ChatImageMax {
		entry.tooLarge = true
	} else {
		cp := make([]byte, len(data))
		copy(cp, data)
		entry.data = cp
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]stagedImage{}
	}
	c.pruneLocked(now)
	if prev, ok := c.entries[remotePath]; ok {
		c.bytes -= int64(len(prev.data))
	}
	for len(c.entries) >= stagedImageMaxEntries || (len(entry.data) > 0 && c.bytes+int64(len(entry.data)) > stagedImageMaxBytes && len(c.entries) > 0) {
		c.evictOldestLocked()
	}
	c.entries[remotePath] = entry
	c.bytes += int64(len(entry.data))
	return mt, true
}

// Lookup returns inline AgentImage records for any attachment paths that were staged as images.
func (c *stagedImageCache) Lookup(paths []string) []protocol.AgentImage {
	if len(paths) == 0 {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return nil
	}
	c.pruneLocked(now)
	var out []protocol.AgentImage
	for _, p := range paths {
		e, ok := c.entries[p]
		if !ok {
			continue
		}
		img := protocol.AgentImage{
			ID:        e.id,
			Path:      p,
			MediaType: e.mediaType,
			Name:      e.name,
			Size:      e.size,
			TooLarge:  e.tooLarge,
		}
		if len(e.data) > 0 {
			cp := make([]byte, len(e.data))
			copy(cp, e.data)
			img.Data = cp
		}
		out = append(out, img)
	}
	return out
}

func (c *stagedImageCache) pruneLocked(now time.Time) {
	for k, v := range c.entries {
		if now.Sub(v.at) > stagedImageTTL {
			c.bytes -= int64(len(v.data))
			delete(c.entries, k)
		}
	}
}

func (c *stagedImageCache) evictOldestLocked() {
	var oldestKey string
	var oldestAt time.Time
	for k, v := range c.entries {
		if oldestKey == "" || v.at.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.at
		}
	}
	if oldestKey != "" {
		c.bytes -= int64(len(c.entries[oldestKey].data))
		delete(c.entries, oldestKey)
	}
}

// keepToolDetail stores the detail a worker sent with a tool call event and leaves it
// out of the event (which is stored and broadcast), marking the call HasDetail when its
// detail is stored. An edit call's later events are marked from the store.
func (h *Hub) keepToolDetail(ctx context.Context, chatID string, ev protocol.AgentChatEvent) protocol.AgentChatEvent {
	if ev.Elicitation != nil && ev.Elicitation.ToolCall != nil {
		if tc, had := ev.Elicitation.ToolCall.StripDetail(); had {
			el := *ev.Elicitation
			el.ToolCall = tc
			ev.Elicitation = &el
		}
	}
	tc := ev.ToolCall
	if tc == nil || tc.ID == "" {
		if tc != nil {
			ev.ToolCall, _ = tc.StripDetail()
		}
		return ev
	}
	out, had := tc.StripDetail()
	if !had {
		if tc.Kind != protocol.ToolEdit {
			return ev
		}
		cp := *tc
		out = &cp
	}
	switch {
	case had:
		d := store.ChatToolDetail{ChatID: chatID, ToolCallID: tc.ID, Seq: ev.Seq, Input: tc.FullInput, InputTruncated: tc.FullInputTruncated}
		if len(tc.Files) > 0 {
			if b, err := json.Marshal(tc.Files, protocol.JSONOptions); err == nil {
				d.FilesJSON = string(b)
			}
		}
		ok, err := h.store.UpsertChatToolDetail(ctx, d, store.ChatToolDetailBudget)
		if err != nil {
			h.logger.Warn("store tool call detail failed", "chat_id", chatID, "tool_call_id", tc.ID, "err", err)
		}
		out.HasDetail = ok
	default:
		ok, _ := h.store.HasChatToolDetail(ctx, chatID, tc.ID)
		out.HasDetail = ok
	}
	ev.ToolCall = out
	return ev
}
