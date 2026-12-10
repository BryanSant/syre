// Package clienterror takes the web app's reports of parts that failed to render and
// writes them to the hub's log, so a failure on someone's screen is found from the log.
//
//	POST /api/client-errors  {part, message, stack, path, page_version}
//
// The hub mounts the route behind a person's authentication. A report is bounded: the
// body by MaxBody, each field by its own length, and the reports by Burst a minute for
// the whole hub (a page in a render loop cannot fill the log).
package clienterror

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
)

const (
	// MaxBody bounds a report's body.
	MaxBody = 16 << 10
	// Burst is how many reports the hub logs in any Window; the rest answer 429.
	Burst  = 30
	Window = time.Minute

	maxPart, maxMessage, maxStack, maxPath, maxVersion = 120, 1000, 6000, 300, 80
)

// Report is one failure of a part of the web app, as the page saw it.
type Report struct {
	// Part names what failed, as its notice does ("The Work view", "These meters").
	Part    string `json:"part"`
	Message string `json:"message"`
	Stack   string `json:"stack,omitempty"`
	// Path is the page's route when it failed.
	Path string `json:"path,omitempty"`
	// PageVersion is the hub version the page loaded from, when the page knows it: a
	// page left open across an upgrade runs an older build than the hub logging it.
	PageVersion string `json:"page_version,omitempty"`
}

// Handler serves the report route.
type Handler struct {
	logger  *slog.Logger
	version string
	now     func() time.Time

	mu     sync.Mutex
	recent []time.Time
}

var routes = []hubapi.Route{{Pattern: "POST /api/client-errors", Access: hubapi.Person}}

// New returns the handler of a hub at version, logging to logger.
func New(logger *slog.Logger, version string) *Handler {
	return &Handler{logger: logger, version: version, now: time.Now}
}

// Routes lists the handler's routes and who may call them.
func (h *Handler) Routes() []hubapi.Route { return routes }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/api/client-errors" {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
	var rep Report
	if !hubapi.DecodeJSON(w, r, &rep) {
		return
	}
	rep = bounded(rep)
	if rep.Part == "" || rep.Message == "" {
		hubapi.WriteError(w, http.StatusBadRequest, "part and message are required")
		return
	}
	if !h.admit() {
		hubapi.WriteError(w, http.StatusTooManyRequests, "too many error reports")
		return
	}
	h.logger.Error("web app part failed to render",
		"part", rep.Part, "error", rep.Message, "path", rep.Path,
		"person", hubapi.PersonName(r.Context()),
		"hub_version", h.version, "page_version", rep.PageVersion, "stack", rep.Stack)
	w.WriteHeader(http.StatusNoContent)
}

// admit reports whether one more report fits in the window, and counts it.
func (h *Handler) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	keep := h.recent[:0]
	for _, t := range h.recent {
		if now.Sub(t) < Window {
			keep = append(keep, t)
		}
	}
	h.recent = keep
	if len(h.recent) >= Burst {
		return false
	}
	h.recent = append(h.recent, now)
	return true
}

// bounded is rep with each field cut to its length.
func bounded(rep Report) Report {
	rep.Part = cut(rep.Part, maxPart)
	rep.Message = cut(rep.Message, maxMessage)
	rep.Stack = cut(rep.Stack, maxStack)
	rep.Path = cut(rep.Path, maxPath)
	rep.PageVersion = cut(rep.PageVersion, maxVersion)
	return rep
}

// cut is s within n bytes, ending on a whole character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
