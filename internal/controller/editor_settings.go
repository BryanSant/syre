package controller

import (
	"context"
	"errors"
	"net/http"

	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
)

// Settings → Editor (SYR-1KFC1, SYR-X4DDA). Which editor "Open in editor" starts on the
// hub's machine (Automatic, a detected editor, the system default app or a custom
// command), and the SSH host each fleet machine is reached at for remote opens.
//
// The choice is saved in the settings table over the config file's [editor] defaults.
// A custom command and an SSH host are passed to programs the hub runs, so they can be
// changed only from a browser on the hub's machine (auth.IsLocalRequest); picking a
// detected editor or the system default is harmless and allowed from any signed-in
// browser.

const (
	editorAppSetting     = "editor_app"
	editorCommandSetting = "editor_command"
	// editorSSHHostPrefix + worker ID is a machine's SSH host override.
	editorSSHHostPrefix = "editor_ssh_host."
)

// editorChoice is the effective editor.app and editor.command.
func (s *Server) editorChoice(ctx context.Context) (app, command string) {
	s.cfgMu.RLock()
	app, command = strings.TrimSpace(s.cfg.Editor.App), strings.TrimSpace(s.cfg.Editor.Command)
	s.cfgMu.RUnlock()
	if saved, err := s.store.GetAllSettings(ctx); err == nil {
		if v, ok := saved[editorAppSetting]; ok && v != "" {
			app = v
			if v == openeditor.AppCustom {
				command = strings.TrimSpace(saved[editorCommandSetting])
			}
		}
	}
	if app == "" {
		if command != "" {
			app = openeditor.AppCustom
		} else {
			app = openeditor.AppAuto
		}
	}
	return app, command
}

func (s *Server) editorLauncher(ctx context.Context) openeditor.Launcher {
	app, command := s.editorChoice(ctx)
	return openeditor.Launcher{App: app, Command: command, Detect: s.detectEditors}
}

func (s *Server) detectEditors() []openeditor.Installed {
	if s.editorDetect != nil {
		return s.editorDetect()
	}
	return openeditor.DetectCached()
}

type editorView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Remote bool   `json:"remote,omitempty"`
}

type editorMachineView struct {
	WorkerID string `json:"worker_id"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	// Local machines are the hub's own: their files open directly.
	Local bool `json:"local"`
	// SSHHost is what remote opens use: the override, else DefaultSSHHost.
	SSHHost        string `json:"ssh_host"`
	DefaultSSHHost string `json:"default_ssh_host"`
	Override       bool   `json:"override"`
}

type editorSettingsView struct {
	App     string `json:"app"`
	Command string `json:"command"`
	// Local is set for a browser on the hub's machine: only it may set a custom command
	// or an SSH host.
	Local    bool         `json:"local"`
	Detected []editorView `json:"detected"`
	// Editors is every editor Syre knows (for a device's own choice, SYR-6AWRA).
	Editors []editorView `json:"editors"`
	// Resolved is what Open starts now.
	Resolved struct {
		Kind string `json:"kind"`
		ID   string `json:"id,omitempty"`
		Name string `json:"name"`
	} `json:"resolved"`
	Machines []editorMachineView `json:"machines"`
}

func (s *Server) editorSettings(ctx context.Context, local bool) editorSettingsView {
	app, command := s.editorChoice(ctx)
	v := editorSettingsView{App: app, Command: command, Local: local, Detected: []editorView{}, Editors: []editorView{}, Machines: []editorMachineView{}}
	for _, e := range s.detectEditors() {
		v.Detected = append(v.Detected, editorView{ID: e.ID, Name: e.Name, Remote: e.CanRemote(homeDir())})
	}
	for _, e := range openeditor.Editors {
		v.Editors = append(v.Editors, editorView{ID: e.ID, Name: e.Name})
	}
	if r, err := s.editorLauncher(ctx).Resolve(); err == nil {
		v.Resolved.Kind, v.Resolved.ID, v.Resolved.Name = r.Kind, r.Editor.ID, r.Name()
	} else {
		v.Resolved.Kind, v.Resolved.Name = "error", err.Error()
	}
	saved, _ := s.store.GetAllSettings(ctx)
	if workers, err := s.store.ListWorkers(ctx); err == nil {
		for _, wk := range workers {
			m := editorMachineView{WorkerID: wk.ID, Name: wk.Name, OS: wk.OS, Local: s.hub.IsWorkerLocal(wk.ID) || wk.Launch == store.LaunchLocal}
			m.DefaultSSHHost = s.defaultSSHHost(wk)
			m.SSHHost = m.DefaultSSHHost
			if o := strings.TrimSpace(saved[editorSSHHostPrefix+wk.ID]); o != "" {
				m.SSHHost, m.Override = o, true
			}
			v.Machines = append(v.Machines, m)
		}
	}
	slices.SortFunc(v.Machines, func(a, b editorMachineView) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return v
}

// defaultSSHHost is how the hub reaches a machine over SSH unless the user says
// otherwise: the target it was added with, else its hostname, else its name.
func (s *Server) defaultSSHHost(wk store.Worker) string {
	if wk.Launch == store.LaunchSSH && wk.SSHTarget != "" {
		if t, err := sshutil.ParseTarget(wk.SSHTarget); err == nil {
			return t.Destination()
		}
	}
	if h := s.hub.workerHostname(wk.ID); h != "" {
		return h
	}
	return wk.Name
}

// sshHost is the SSH host remote opens use for workerID.
func (s *Server) sshHost(ctx context.Context, workerID string) (string, error) {
	if o, _, _ := s.store.GetSetting(ctx, editorSSHHostPrefix+workerID); strings.TrimSpace(o) != "" {
		return strings.TrimSpace(o), nil
	}
	wk, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		return "", err
	}
	return s.defaultSSHHost(wk), nil
}

func (s *Server) handleGetEditorSettings(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.editorSettings(r.Context(), auth.IsLocalRequest(r)))
}

func (s *Server) handlePutEditorSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		App     string  `json:"app"`
		Command *string `json:"command"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	app := strings.TrimSpace(body.App)
	switch app {
	case openeditor.AppAuto, openeditor.AppSystem, openeditor.AppCustom:
	default:
		if _, ok := openeditor.EditorByID(app); !ok {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown editor: " + app})
			return
		}
	}
	_, current := s.editorChoice(r.Context())
	updates := map[string]string{editorAppSetting: app}
	if app == openeditor.AppCustom || (body.Command != nil && strings.TrimSpace(*body.Command) != current) {
		if !auth.IsLocalRequest(r) {
			hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "a custom editor command can be set only from a browser on the hub's machine"})
			return
		}
	}
	if body.Command != nil {
		cmd := strings.TrimSpace(*body.Command)
		if cmd != "" {
			if _, err := openeditor.Command("linux", cmd, "/x", 1); err != nil {
				hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		updates[editorCommandSetting] = cmd
	}
	if app == openeditor.AppCustom {
		cmd := current
		if v, ok := updates[editorCommandSetting]; ok {
			cmd = v
		}
		if cmd == "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "enter the custom editor command"})
			return
		}
		updates[editorCommandSetting] = cmd
	}
	if err := s.store.SetSettings(r.Context(), updates); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.editorSettings(r.Context(), auth.IsLocalRequest(r)))
}

// handlePutWorkerSSHHost serves PUT /api/workers/{id}/ssh-host: the machine's SSH host
// override ("" = the default). Local browsers only: the value is passed to ssh and editors.
func (s *Server) handlePutWorkerSSHHost(w http.ResponseWriter, r *http.Request) {
	if !auth.IsLocalRequest(r) {
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "SSH hosts can be set only from a browser on the hub's machine"})
		return
	}
	id := r.PathValue("id")
	if _, err := s.store.GetWorker(r.Context(), id); err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine not found"})
		return
	}
	var body struct {
		SSHHost string `json:"ssh_host"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	host := strings.TrimSpace(body.SSHHost)
	if host != "" {
		t, err := sshutil.ParseTarget(host)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if t.Port != "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "set the port in ~/.ssh/config and use that host name here"})
			return
		}
		host = t.Destination()
	}
	if err := s.store.SetSettings(r.Context(), map[string]string{editorSSHHostPrefix + id: host}); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.sshProbes.forget()
	hubapi.WriteJSON(w, http.StatusOK, s.editorSettings(r.Context(), true))
}

// handleTestWorkerSSH serves POST /api/workers/{id}/ssh-test: whether the hub reaches the
// machine's SSH host with the user's own ssh setup, uncached.
func (s *Server) handleTestWorkerSSH(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	host, err := s.sshHost(r.Context(), id)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine not found"})
		return
	}
	err = s.sshProbes.check(r.Context(), host, s.sshProbe, true)
	out := map[string]any{"ok": err == nil, "host": host}
	if err != nil {
		out["error"] = err.Error()
	}
	hubapi.WriteJSON(w, http.StatusOK, out)
}

// probeSSH runs `ssh <host> true` without prompting: the user's own keys, agent and
// ~/.ssh/config, as their editor's Remote-SSH would use.
func probeSSH(ctx context.Context, host string) error {
	if _, err := sshutil.ParseTarget(host); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := executil.ProbeCombined(ctx, 10*time.Second, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "LogLevel=ERROR", "-T", "--", host, "true")
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			msg = "timed out"
		}
		return errors.New(msg)
	}
	return nil
}

// sshProbeCache remembers reachability per host: a minute for a failure, five for success.
type sshProbeCache struct {
	mu sync.Mutex
	m  map[string]sshProbeResult
}

type sshProbeResult struct {
	err error
	at  time.Time
}

func (c *sshProbeCache) check(ctx context.Context, host string, probe func(context.Context, string) error, fresh bool) error {
	c.mu.Lock()
	if r, ok := c.m[host]; ok && !fresh {
		ttl := 5 * time.Minute
		if r.err != nil {
			ttl = time.Minute
		}
		if time.Since(r.at) < ttl {
			c.mu.Unlock()
			return r.err
		}
	}
	c.mu.Unlock()
	err := probe(ctx, host)
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]sshProbeResult{}
	}
	c.m[host] = sshProbeResult{err: err, at: time.Now()}
	c.mu.Unlock()
	return err
}

func (c *sshProbeCache) forget() {
	c.mu.Lock()
	c.m = nil
	c.mu.Unlock()
}

func (s *Server) sshProbe(ctx context.Context, host string) error {
	if s.sshProbeFn != nil {
		return s.sshProbeFn(ctx, host)
	}
	return probeSSH(ctx, host)
}

// workerHostname is the OS hostname a connected worker reported ("" when offline).
func (h *Hub) workerHostname(workerID string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if wc, ok := h.workers[workerID]; ok {
		return wc.hostname
	}
	return ""
}

// registerEditorRoutes registers the editor settings and machine SSH routes.
func (s *Server) registerEditorRoutes() {
	s.mux.Handle("GET /api/settings/editor", s.requireBrowserAuth(http.HandlerFunc(s.handleGetEditorSettings)))
	s.mux.Handle("PUT /api/settings/editor", s.requireBrowserAuth(http.HandlerFunc(s.handlePutEditorSettings)))
	s.mux.Handle("PUT /api/workers/{id}/ssh-host", s.requireBrowserAuth(s.byRef(ids.Machine, s.handlePutWorkerSSHHost)))
	s.mux.Handle("POST /api/workers/{id}/ssh-test", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleTestWorkerSSH)))
}
