package controller

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/digest"
)

// Session save (SYR-3HRV2). A whole chat or terminal session is saved to a fixed folder on
// the hub (~/.syre/sessions/, overridable via --sessions-dir / $SYRE_SESSIONS_DIR): chats
// as Markdown built and streamed from the hub's database, terminals as ANSI-stripped plain
// text paged from the worker's retained scrollback. Re-saving the same session rewrites the
// same file.

const (
	chatSavePageSize     = 500
	terminalSaveMaxPages = 10000
	savedSessionReadMax  = 4 << 20 // 4 MB cap for the file viewer
	maxSessionSlugLen    = 48
	maxToolDetailRunes   = 180
)

// SaveSessionResult is returned by POST /api/chats/{id}/save and POST /api/tasks/{id}/save.
type SaveSessionResult struct {
	Path     string `json:"path"`
	Filename string `json:"filename"`
	Updated  bool   `json:"updated"`
	Bytes    int64  `json:"bytes"`
}

func (s *Server) registerSessionSaveRoutes() {
	s.mux.Handle("POST /api/chats/{id}/save", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSaveChat)))
	s.mux.Handle("POST /api/tasks/{id}/save", s.requireBrowserAuth(s.byRef(ids.Task, s.handleSaveTask)))
	s.mux.Handle("GET /api/saved-sessions/{name}", s.requireBrowserAuth(s.handleGetSavedSession))
	s.mux.Handle("GET /api/saved-sessions/{name}/open-in-editor", s.requireBrowserAuth(s.handleSavedEditorAvailable))
	s.mux.Handle("POST /api/saved-sessions/{name}/open-in-editor", s.requireBrowserAuth(s.handleOpenSavedInEditor))
}

// sessionsDir returns the directory where saved sessions are written on the hub.
func (s *Server) sessionsDir() (string, error) {
	s.cfgMu.RLock()
	dir := strings.TrimSpace(s.cfg.SessionsDir)
	dbPath := s.cfg.DBPath
	s.cfgMu.RUnlock()
	if dir != "" {
		return dir, nil
	}
	if dbPath != "" {
		return filepath.Join(filepath.Dir(dbPath), "sessions"), nil
	}
	home, err := syrehome.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "sessions"), nil
}

// handleSaveChat serves POST /api/chats/{id}/save.
func (s *Server) handleSaveChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	cs, err := s.store.GetChatSession(ctx, id)
	if err != nil {
		writeChatError(w, err)
		return
	}
	dir, err := s.sessionsDir()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	meta := s.buildChatSaveMeta(ctx, cs)
	res, err := writeSavedFile(dir, meta.StartedAt, meta.Title, shortSessionID(cs.SID, cs.ID), "md", func(bw *bufio.Writer) error {
		if cs.Backend == store.ChatBackendAPI {
			msgs, err := s.store.ListChatMessages(ctx, cs.ID)
			if err != nil {
				return err
			}
			return writeAPIChatMarkdown(bw, meta, msgs)
		}
		return writeChatMarkdown(bw, meta, func(yield func(protocol.AgentChatEvent) error) error {
			var afterSeq int64
			for {
				evs, err := s.store.ListChatEvents(ctx, cs.ID, afterSeq, chatSavePageSize)
				if err != nil {
					return err
				}
				if len(evs) == 0 {
					return nil
				}
				for _, e := range evs {
					var ev protocol.AgentChatEvent
					if err := json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions); err != nil {
						continue
					}
					if ev.Seq == 0 {
						ev.Seq = e.Seq
					}
					if ev.Kind == "" {
						ev.Kind = e.Kind
					}
					if ev.TurnID == "" {
						ev.TurnID = e.TurnID
					}
					if ev.At.IsZero() {
						ev.At = e.CreatedAt
					}
					if err := yield(ev); err != nil {
						return err
					}
				}
				afterSeq = evs[len(evs)-1].Seq
				if len(evs) < chatSavePageSize {
					return nil
				}
			}
		})
	})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// handleSaveTask serves POST /api/tasks/{id}/save. Terminal tasks save their whole retained
// scrollback (ANSI stripped) as .txt; observed chat sessions save their transcript as .md.
func (s *Server) handleSaveTask(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	t, err := s.store.GetTask(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	dir, err := s.sessionsDir()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if t.Origin == protocol.TaskOriginExternal && t.ExternalID != "" {
		s.handleSaveObservedTask(w, r, t, dir)
		return
	}

	startedAt := t.CreatedAt
	if t.StartedAt != nil && !t.StartedAt.IsZero() {
		startedAt = *t.StartedAt
	}
	title := taskSaveTitle(t)

	// Verify scrollback is reachable before creating the file.
	firstPage, err := s.hub.TerminalScrollback(ctx, t.ID, protocol.PtyScrollbackRequest{
		Line:  0,
		Count: protocol.ScrollbackMaxLines,
	})
	var failure *fleetapi.InspectFailure
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
		return
	case errors.As(err, &failure):
		hubapi.WriteJSON(w, failure.Status, map[string]string{"error": failure.Msg})
		return
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	case firstPage.Error != "":
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": firstPage.Error})
		return
	}

	res, err := writeSavedFile(dir, startedAt, title, shortSessionID(t.SID, t.ID), "txt", func(bw *bufio.Writer) error {
		page := firstPage
		for i := 0; i < terminalSaveMaxPages; i++ {
			for _, line := range page.Lines {
				clean := stripTerminalLine(line)
				if _, err := bw.WriteString(clean); err != nil {
					return err
				}
				if err := bw.WriteByte('\n'); err != nil {
					return err
				}
			}
			nextLine := page.Line + int64(len(page.Lines))
			if len(page.Lines) == 0 || nextLine >= page.EndLine {
				return nil
			}
			page, err = s.hub.TerminalScrollback(ctx, t.ID, protocol.PtyScrollbackRequest{
				Line:  nextLine,
				Count: protocol.ScrollbackMaxLines,
			})
			if err != nil {
				return err
			}
			if page.Error != "" {
				return errors.New(page.Error)
			}
		}
		return nil
	})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleSaveObservedTask(w http.ResponseWriter, r *http.Request, t store.Task, dir string) {
	ctx := r.Context()
	tr, err := s.hub.observed.Transcript(ctx, t.ID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if !tr.Available {
		msg := tr.Reason
		if msg == "" {
			msg = "transcript unavailable"
		}
		hubapi.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msg})
		return
	}
	meta := s.buildTaskSaveMeta(ctx, t)
	if len(tr.Events) > 0 {
		if lastAt := tr.Events[len(tr.Events)-1].At; !lastAt.IsZero() {
			meta.EndedAt = lastAt
		}
	}
	res, err := writeSavedFile(dir, meta.StartedAt, meta.Title, shortSessionID(t.SID, t.ID), "md", func(bw *bufio.Writer) error {
		return writeChatMarkdown(bw, meta, func(yield func(protocol.AgentChatEvent) error) error {
			for _, ev := range tr.Events {
				if err := yield(ev); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// handleGetSavedSession serves GET /api/saved-sessions/{name} for the file viewer.
func (s *Server) handleGetSavedSession(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validSavedSessionName(name) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid saved session name"})
		return
	}
	dir, err := s.sessionsDir()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	fullPath := filepath.Join(dir, name)
	fi, err := os.Stat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "saved session not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if fi.IsDir() {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
		return
	}
	f, err := os.Open(fullPath)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, savedSessionReadMax+1))
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	truncated := len(data) > savedSessionReadMax
	if truncated {
		data = data[:savedSessionReadMax]
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
		"path":      fullPath,
		"content":   string(data),
		"size":      fi.Size(),
		"truncated": truncated,
		"binary":    false,
	})
}

func validSavedSessionName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".md" || ext == ".txt"
}

// --- metadata ---------------------------------------------------------------------

type sessionSaveMeta struct {
	Title     string
	Agent     string
	Model     string
	Project   string
	Issue     string
	Machine   string
	Repo      string
	Branch    string
	StartedAt time.Time
	EndedAt   time.Time
}

func (s *Server) buildChatSaveMeta(ctx context.Context, cs store.ChatSession) sessionSaveMeta {
	meta := sessionSaveMeta{
		Title:     strings.TrimSpace(cs.Title),
		Agent:     strings.TrimSpace(cs.Agent),
		Model:     strings.TrimSpace(cs.Model),
		StartedAt: cs.CreatedAt,
		EndedAt:   cs.UpdatedAt,
	}
	if meta.Title == "" {
		meta.Title = "Untitled chat"
	}
	if cs.Backend == store.ChatBackendAPI && meta.Agent == "" {
		meta.Agent = strings.TrimSpace(cs.Provider)
	}
	if cs.WorkerID != "" {
		if wk, err := s.store.GetWorker(ctx, cs.WorkerID); err == nil {
			meta.Machine = textutil.FirstNonBlank(wk.Name, wk.SID, wk.ID)
		}
	}
	var projectID, repoID, issueID string
	issueID = cs.IssueID
	if cs.TaskID != "" {
		if t, err := s.store.GetTask(ctx, cs.TaskID); err == nil {
			if projectID == "" {
				projectID = t.ProjectID
			}
			if repoID == "" {
				repoID = t.RepoID
			}
			if issueID == "" {
				issueID = t.IssueID
			}
			if meta.Branch == "" {
				meta.Branch = strings.TrimSpace(t.Branch)
			}
			if len(t.Checkouts) > 0 {
				if meta.Repo == "" {
					meta.Repo = strings.TrimSpace(t.Checkouts[0].RepoName)
				}
				if meta.Branch == "" {
					meta.Branch = strings.TrimSpace(t.Checkouts[0].Branch)
				}
			}
		}
	}
	if issueID != "" {
		if tk, err := s.store.GetIssue(ctx, issueID); err == nil {
			meta.Issue = store.IssueDisplayID(tk)
			if projectID == "" {
				projectID = tk.ProjectID
			}
		}
	}
	if projectID != "" {
		if p, err := s.store.GetProject(ctx, projectID); err == nil {
			meta.Project = strings.TrimSpace(p.Name)
		}
	}
	if meta.Repo == "" && repoID != "" {
		if rp, err := s.store.GetRepo(ctx, repoID); err == nil {
			meta.Repo = strings.TrimSpace(rp.Name)
		}
	}
	if cs.Backend != store.ChatBackendAPI {
		if last, err := s.store.ListChatEventsBefore(ctx, cs.ID, 0, 1); err == nil && len(last) > 0 && !last[0].CreatedAt.IsZero() {
			meta.EndedAt = last[0].CreatedAt
		}
	}
	return meta
}

func (s *Server) buildTaskSaveMeta(ctx context.Context, t store.Task) sessionSaveMeta {
	startedAt := t.CreatedAt
	if t.StartedAt != nil && !t.StartedAt.IsZero() {
		startedAt = *t.StartedAt
	}
	endedAt := startedAt
	if t.CompletedAt != nil && !t.CompletedAt.IsZero() {
		endedAt = *t.CompletedAt
	}
	meta := sessionSaveMeta{
		Title:     taskSaveTitle(t),
		Agent:     strings.TrimSpace(t.Agent),
		Model:     strings.TrimSpace(t.Model),
		Branch:    strings.TrimSpace(t.Branch),
		StartedAt: startedAt,
		EndedAt:   endedAt,
	}
	if t.WorkerID != "" {
		if wk, err := s.store.GetWorker(ctx, t.WorkerID); err == nil {
			meta.Machine = textutil.FirstNonBlank(wk.Name, wk.SID, wk.ID)
		}
	}
	projectID := t.ProjectID
	if t.IssueID != "" {
		if tk, err := s.store.GetIssue(ctx, t.IssueID); err == nil {
			meta.Issue = store.IssueDisplayID(tk)
			if projectID == "" {
				projectID = tk.ProjectID
			}
		}
	}
	if projectID != "" {
		if p, err := s.store.GetProject(ctx, projectID); err == nil {
			meta.Project = strings.TrimSpace(p.Name)
		}
	}
	if len(t.Checkouts) > 0 {
		meta.Repo = strings.TrimSpace(t.Checkouts[0].RepoName)
		if meta.Branch == "" {
			meta.Branch = strings.TrimSpace(t.Checkouts[0].Branch)
		}
	}
	if meta.Repo == "" && t.RepoID != "" {
		if rp, err := s.store.GetRepo(ctx, t.RepoID); err == nil {
			meta.Repo = strings.TrimSpace(rp.Name)
		}
	}
	return meta
}

func taskSaveTitle(t store.Task) string {
	if s := strings.TrimSpace(t.Title); s != "" {
		return s
	}
	if s := strings.TrimSpace(t.Prompt); s != "" {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[:i]
		}
		return strings.TrimSpace(s)
	}
	if s := strings.TrimSpace(t.Agent); s != "" {
		return s
	}
	return "terminal"
}

// --- file naming & atomic write ---------------------------------------------------

func shortSessionID(sid, id string) string {
	if s := sanitizeShortID(sid); s != "" {
		return s
	}
	clean := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(id)), "-", "")
	if len(clean) > 8 {
		clean = clean[:8]
	}
	if s := sanitizeShortID(clean); s != "" {
		return s
	}
	return "session"
}

func sanitizeShortID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-")
}

func sessionTitleSlug(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))
	var b strings.Builder
	lastDash := true
	for _, r := range title {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && (unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)) {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxSessionSlugLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "session"
	}
	return slug
}

// resolveSessionSavePath chooses the file path in dir for a session. If a file for
// shortID with ext already exists in dir, it is reused so re-saving rewrites the same file
// even if the session was renamed.
func resolveSessionSavePath(dir string, startedAt time.Time, title, shortID, ext string) (fullPath, filename string, updated bool) {
	suffix := "-" + shortID + "." + ext
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			if strings.HasSuffix(name, suffix) {
				return filepath.Join(dir, name), name, true
			}
		}
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	date := startedAt.UTC().Format("2006-01-02")
	slug := sessionTitleSlug(title)
	filename = fmt.Sprintf("%s-%s-%s.%s", date, slug, shortID, ext)
	fullPath = filepath.Join(dir, filename)
	if _, err := os.Stat(fullPath); err == nil {
		updated = true
	}
	return fullPath, filename, updated
}

func writeSavedFile(dir string, startedAt time.Time, title, shortID, ext string, writeFn func(bw *bufio.Writer) error) (SaveSessionResult, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return SaveSessionResult{}, fmt.Errorf("create sessions directory: %w", err)
	}
	fullPath, filename, updated := resolveSessionSavePath(dir, startedAt, title, shortID, ext)
	tmp, err := os.CreateTemp(dir, ".save-*.tmp")
	if err != nil {
		return SaveSessionResult{}, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return SaveSessionResult{}, fmt.Errorf("chmod temp file: %w", err)
	}
	bw := bufio.NewWriterSize(tmp, 32*1024)
	if err := writeFn(bw); err != nil {
		return SaveSessionResult{}, err
	}
	if err := bw.Flush(); err != nil {
		return SaveSessionResult{}, fmt.Errorf("flush saved session: %w", err)
	}
	fi, err := tmp.Stat()
	if err != nil {
		return SaveSessionResult{}, fmt.Errorf("stat saved session: %w", err)
	}
	size := fi.Size()
	if err := tmp.Close(); err != nil {
		return SaveSessionResult{}, fmt.Errorf("close saved session: %w", err)
	}
	if err := atomicfile.Replace(tmpPath, fullPath); err != nil {
		return SaveSessionResult{}, fmt.Errorf("move saved session into place: %w", err)
	}
	keep = true
	return SaveSessionResult{
		Path:     fullPath,
		Filename: filename,
		Updated:  updated,
		Bytes:    size,
	}, nil
}

// --- chat Markdown rendering ------------------------------------------------------

func writeHeaderBlock(w io.Writer, meta sessionSaveMeta) error {
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = "Untitled chat"
	}
	if _, err := fmt.Fprintf(w, "# %s\n\n", title); err != nil {
		return err
	}
	var lines []string
	if meta.Agent != "" && meta.Model != "" {
		lines = append(lines, fmt.Sprintf("- **Agent:** %s (%s)", meta.Agent, meta.Model))
	} else if meta.Agent != "" {
		lines = append(lines, fmt.Sprintf("- **Agent:** %s", meta.Agent))
	} else if meta.Model != "" {
		lines = append(lines, fmt.Sprintf("- **Model:** %s", meta.Model))
	}
	if meta.Project != "" {
		lines = append(lines, fmt.Sprintf("- **Project:** %s", meta.Project))
	}
	if meta.Issue != "" {
		lines = append(lines, fmt.Sprintf("- **Issue:** %s", meta.Issue))
	}
	if meta.Machine != "" {
		lines = append(lines, fmt.Sprintf("- **Machine:** %s", meta.Machine))
	}
	if meta.Repo != "" && meta.Branch != "" {
		lines = append(lines, fmt.Sprintf("- **Repo:** %s (`%s`)", meta.Repo, meta.Branch))
	} else if meta.Repo != "" {
		lines = append(lines, fmt.Sprintf("- **Repo:** %s", meta.Repo))
	} else if meta.Branch != "" {
		lines = append(lines, fmt.Sprintf("- **Branch:** `%s`", meta.Branch))
	}
	if !meta.StartedAt.IsZero() {
		lines = append(lines, fmt.Sprintf("- **Started:** %s", meta.StartedAt.UTC().Format("2006-01-02 15:04:05 UTC")))
	}
	if !meta.EndedAt.IsZero() {
		lines = append(lines, fmt.Sprintf("- **Ended:** %s", meta.EndedAt.UTC().Format("2006-01-02 15:04:05 UTC")))
	}
	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	if len(lines) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	return nil
}

type mdTurnBlock struct {
	kind   string // "text" | "tool"
	msgID  string
	text   string
	callID string
	call   protocol.AgentToolCall
}

type mdTurnBuf struct {
	userText string
	// syreText is the note that began a turn Syre started (such a turn has no userText).
	syreText string
	blocks   []mdTurnBlock
	msgIdx   map[string]int
	toolIdx  map[string]int
}

func (tb *mdTurnBuf) reset() {
	tb.userText = ""
	tb.syreText = ""
	tb.blocks = tb.blocks[:0]
	clear(tb.msgIdx)
	clear(tb.toolIdx)
}

func (tb *mdTurnBuf) empty() bool {
	return tb.userText == "" && tb.syreText == "" && len(tb.blocks) == 0
}

func (tb *mdTurnBuf) addDelta(msgID, text string) {
	if text == "" {
		return
	}
	if msgID != "" {
		if idx, ok := tb.msgIdx[msgID]; ok {
			tb.blocks[idx].text += text
			return
		}
	} else if len(tb.blocks) > 0 && tb.blocks[len(tb.blocks)-1].kind == "text" && tb.blocks[len(tb.blocks)-1].msgID == "" {
		tb.blocks[len(tb.blocks)-1].text += text
		return
	}
	idx := len(tb.blocks)
	tb.blocks = append(tb.blocks, mdTurnBlock{kind: "text", msgID: msgID, text: text})
	if msgID != "" {
		if tb.msgIdx == nil {
			tb.msgIdx = make(map[string]int)
		}
		tb.msgIdx[msgID] = idx
	}
}

func (tb *mdTurnBuf) setMessage(msgID, text string) {
	if msgID != "" {
		if idx, ok := tb.msgIdx[msgID]; ok {
			tb.blocks[idx].text = text
			return
		}
	} else if len(tb.blocks) > 0 && tb.blocks[len(tb.blocks)-1].kind == "text" && tb.blocks[len(tb.blocks)-1].msgID == "" {
		tb.blocks[len(tb.blocks)-1].text = text
		return
	}
	idx := len(tb.blocks)
	tb.blocks = append(tb.blocks, mdTurnBlock{kind: "text", msgID: msgID, text: text})
	if msgID != "" {
		if tb.msgIdx == nil {
			tb.msgIdx = make(map[string]int)
		}
		tb.msgIdx[msgID] = idx
	}
}

func (tb *mdTurnBuf) upsertTool(tc protocol.AgentToolCall) {
	if tc.ID != "" {
		if idx, ok := tb.toolIdx[tc.ID]; ok {
			cur := tb.blocks[idx].call
			if tc.Name != "" {
				cur.Name = tc.Name
			}
			if tc.Kind != "" {
				cur.Kind = tc.Kind
			}
			if tc.Title != "" {
				cur.Title = tc.Title
			}
			if tc.Status != "" {
				cur.Status = tc.Status
			}
			if tc.Input != "" {
				cur.Input = tc.Input
			}
			if len(tc.Paths) > 0 {
				cur.Paths = tc.Paths
			}
			if tc.ExitCode != nil {
				cur.ExitCode = tc.ExitCode
			}
			tb.blocks[idx].call = cur
			return
		}
	}
	idx := len(tb.blocks)
	tb.blocks = append(tb.blocks, mdTurnBlock{kind: "tool", callID: tc.ID, call: tc})
	if tc.ID != "" {
		if tb.toolIdx == nil {
			tb.toolIdx = make(map[string]int)
		}
		tb.toolIdx[tc.ID] = idx
	}
}

func writeChatMarkdown(w io.Writer, meta sessionSaveMeta, stream func(yield func(protocol.AgentChatEvent) error) error) error {
	if err := writeHeaderBlock(w, meta); err != nil {
		return err
	}
	mw := &chatMarkdown{w: w, seenFiles: make(map[string]struct{})}
	if err := stream(mw.onEvent); err != nil {
		return err
	}
	if err := mw.flush(); err != nil {
		return err
	}
	return mw.writeFilesChanged()
}

// chatMarkdown is an agent chat's Markdown transcript as writeChatMarkdown writes it:
// the turn being buffered, and the files its tool calls edited.
type chatMarkdown struct {
	w            io.Writer
	tb           mdTurnBuf
	filesChanged []string
	seenFiles    map[string]struct{}
}

// addFile records an edited path once, in the order first seen.
func (m *chatMarkdown) addFile(p string) {
	p = strings.TrimSpace(p)
	if p == "" {
		return
	}
	if _, ok := m.seenFiles[p]; ok {
		return
	}
	m.seenFiles[p] = struct{}{}
	m.filesChanged = append(m.filesChanged, p)
}

// onEvent buffers a top-level chat event into the current turn, writing the turn out
// when a new turn begins (a user message, or the note of a turn Syre started) or the
// turn ends.
func (m *chatMarkdown) onEvent(ev protocol.AgentChatEvent) error {
	if ev.ParentToolCallID != "" {
		return nil
	}
	switch ev.Kind {
	case protocol.EventUserMessage, protocol.EventSyreNote:
		if !ev.BeginsTurn() {
			return nil // a note with a prompt or steered into a turn is not saved
		}
		if err := m.flush(); err != nil {
			return err
		}
		if ev.Kind == protocol.EventSyreNote {
			m.tb.syreText = strings.TrimSpace(ev.Text)
		} else {
			m.tb.userText = strings.TrimSpace(ev.Text)
		}
	case protocol.EventMessageDelta:
		m.tb.addDelta(ev.MessageID, ev.Text)
	case protocol.EventMessage:
		m.tb.setMessage(ev.MessageID, ev.Text)
	case protocol.EventToolCall:
		if ev.ToolCall != nil {
			m.tb.upsertTool(*ev.ToolCall)
		}
	case protocol.EventTurnEnd:
		return m.flush()
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta, protocol.EventPlan,
		protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
		protocol.EventNotice, protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return nil
}

// flush writes the buffered turn (what started it: the user's message or Syre's note;
// then the agent's text and tool calls) and empties the buffer.
func (m *chatMarkdown) flush() error {
	if m.tb.empty() {
		return nil
	}
	if m.tb.userText != "" {
		if _, err := fmt.Fprintf(m.w, "## You\n\n%s\n\n", m.tb.userText); err != nil {
			return err
		}
	}
	if m.tb.syreText != "" {
		if _, err := fmt.Fprintf(m.w, "## Syre\n\n%s\n\n", m.tb.syreText); err != nil {
			return err
		}
	}
	hasAgent := false
	for _, b := range m.tb.blocks {
		if b.kind == "tool" || strings.TrimSpace(b.text) != "" {
			hasAgent = true
			break
		}
	}
	if hasAgent {
		if err := m.writeAgent(); err != nil {
			return err
		}
	}
	m.tb.reset()
	return nil
}

// writeAgent writes the turn's agent section: its text blocks, and its tool calls as
// list items (recording the files they edited).
func (m *chatMarkdown) writeAgent() error {
	w := m.w
	if _, err := fmt.Fprintln(w, "## Agent"); err != nil {
		return err
	}
	prevKind := ""
	for _, b := range m.tb.blocks {
		switch b.kind {
		case "text":
			body := strings.TrimRight(b.text, " \t\r\n")
			body = strings.TrimLeft(body, "\r\n")
			if body == "" {
				continue
			}
			if _, err := fmt.Fprintf(w, "\n%s\n", body); err != nil {
				return err
			}
			prevKind = "text"
		case "tool":
			if prevKind != "tool" {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(w, "- %s\n", formatToolCallLine(b.call)); err != nil {
				return err
			}
			for _, p := range editedPathsOf(b.call) {
				m.addFile(p)
			}
			prevKind = "tool"
		}
	}
	_, err := fmt.Fprintln(w)
	return err
}

// writeFilesChanged writes the "Files changed" section when tool calls edited files.
func (m *chatMarkdown) writeFilesChanged() error {
	if len(m.filesChanged) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(m.w, "## Files changed"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(m.w); err != nil {
		return err
	}
	for _, p := range m.filesChanged {
		if _, err := fmt.Fprintf(m.w, "- %s\n", p); err != nil {
			return err
		}
	}
	return nil
}

func writeAPIChatMarkdown(w io.Writer, meta sessionSaveMeta, msgs []store.ChatMessage) error {
	if err := writeHeaderBlock(w, meta); err != nil {
		return err
	}
	for _, m := range msgs {
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		heading := "## Agent"
		if strings.EqualFold(m.Role, "user") {
			heading = "## You"
		}
		if _, err := fmt.Fprintf(w, "%s\n\n%s\n\n", heading, content); err != nil {
			return err
		}
	}
	return nil
}

// --- tool call formatting & files changed -----------------------------------------

func formatToolCallLine(tc protocol.AgentToolCall) string {
	verb := toolCallVerb(tc)
	detail := toolCallDetailText(tc, verb)
	var line string
	if detail != "" {
		line = verb + ": " + detail
	} else {
		line = verb
	}
	if tc.ExitCode != nil && *tc.ExitCode != 0 {
		line += fmt.Sprintf(" (exit %d)", *tc.ExitCode)
	} else if tc.Status == protocol.ToolFailed {
		line += " (failed)"
	}
	return line
}

func toolCallVerb(tc protocol.AgentToolCall) string {
	switch tc.Kind {
	case protocol.ToolExecute:
		return "Ran"
	case protocol.ToolEdit:
		return "Edited"
	case protocol.ToolRead:
		return "Read"
	case protocol.ToolSearch:
		return "Searched"
	case protocol.ToolFetch:
		return "Fetched"
	case protocol.ToolThink, protocol.ToolOther, "":
		// Named by the tool, below.
	}
	name := strings.ToLower(strings.TrimSpace(tc.Name))
	switch {
	case name == "bash" || name == "shell" || name == "run_command" || name == "execute" || name == "exec_command":
		return "Ran"
	case isEditToolName(name):
		return "Edited"
	case name == "read" || name == "read_file" || name == "view_file" || name == "cat":
		return "Read"
	case name == "grep" || name == "glob" || name == "search" || name == "find" || name == "ripgrep" || name == "grep_search":
		return "Searched"
	case name == "webfetch" || name == "web_fetch" || name == "fetch" || name == "websearch" || name == "web_search":
		return "Fetched"
	case strings.TrimSpace(tc.Name) != "":
		return strings.TrimSpace(tc.Name)
	default:
		return "Tool"
	}
}

func isEditToolCall(tc protocol.AgentToolCall) bool {
	if tc.Kind == protocol.ToolEdit {
		return true
	}
	return isEditToolName(strings.ToLower(strings.TrimSpace(tc.Name)))
}

func isEditToolName(name string) bool {
	switch name {
	case "edit", "write", "create", "multiedit", "multi_edit", "notebookedit", "notebook_edit",
		"edit_file", "write_file", "write_to_file", "create_file", "apply_patch", "patch", "replace_file_content":
		return true
	default:
		return false
	}
}

func toolCallDetailText(tc protocol.AgentToolCall, verb string) string {
	switch verb {
	case "Ran":
		if cmd := jsonInputField(tc.Input, "command", "cmd", "CommandLine"); cmd != "" {
			return textutil.Clip(cmd, maxToolDetailRunes)
		}
		return textutil.Clip(stripToolPrefix(tc.Title, "run:", "ran:", "bash:", "shell:"), maxToolDetailRunes)
	case "Edited", "Read":
		if len(tc.Paths) > 0 {
			return textutil.Clip(strings.Join(tc.Paths, ", "), maxToolDetailRunes)
		}
		if p := jsonInputField(tc.Input, "file_path", "path", "target_file", "filePath", "Path"); p != "" {
			return textutil.Clip(p, maxToolDetailRunes)
		}
		return textutil.Clip(stripToolPrefix(tc.Title, "edit:", "edited:", "write:", "read:", "create:"), maxToolDetailRunes)
	case "Searched":
		if q := jsonInputField(tc.Input, "pattern", "query", "glob", "Query"); q != "" {
			return textutil.Clip(q, maxToolDetailRunes)
		}
		return textutil.Clip(stripToolPrefix(tc.Title, "search:", "searched:", "grep:", "glob:"), maxToolDetailRunes)
	case "Fetched":
		if u := jsonInputField(tc.Input, "url", "query", "URL"); u != "" {
			return textutil.Clip(u, maxToolDetailRunes)
		}
		return textutil.Clip(stripToolPrefix(tc.Title, "fetch:", "fetched:"), maxToolDetailRunes)
	default:
		if s := strings.TrimSpace(tc.Title); s != "" {
			return textutil.Clip(s, maxToolDetailRunes)
		}
		return ""
	}
}

func editedPathsOf(tc protocol.AgentToolCall) []string {
	if !isEditToolCall(tc) {
		return nil
	}
	if len(tc.Paths) > 0 {
		out := make([]string, 0, len(tc.Paths))
		for _, p := range tc.Paths {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if p := jsonInputField(tc.Input, "file_path", "path", "target_file", "filePath", "Path"); p != "" {
		return []string{p}
	}
	return nil
}

func jsonInputField(raw string, keys ...string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "{") {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj, protocol.JSONOptions); err != nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func stripToolPrefix(s string, prefixes ...string) string {
	s = strings.TrimSpace(s)
	low := strings.ToLower(s)
	for _, p := range prefixes {
		if strings.HasPrefix(low, p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	return s
}

func stripTerminalLine(line string) string {
	if strings.ContainsRune(line, '\x1b') {
		line = digest.StripANSI(line)
	}
	return strings.ReplaceAll(line, "\r", "")
}
