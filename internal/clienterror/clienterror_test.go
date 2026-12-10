package clienterror

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
)

func post(h *Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/client-errors", strings.NewReader(body)))
	return rec
}

func newHandler() (*Handler, *bytes.Buffer) {
	var log bytes.Buffer
	return New(slog.New(slog.NewTextHandler(&log, nil)), "v1.2.3"), &log
}

func TestRoutesAreAPersons(t *testing.T) {
	t.Parallel()
	h, _ := newHandler()
	if rs := h.Routes(); len(rs) != 1 || rs[0].Pattern != "POST /api/client-errors" || rs[0].Access != hubapi.Person {
		t.Fatalf("routes: %+v", rs)
	}
}

func TestReportIsLoggedWithBothVersions(t *testing.T) {
	t.Parallel()
	h, log := newHandler()
	rec := post(h, `{"part":"These meters","message":"Invalid array length","stack":"at meterCells","path":"/work","page_version":"v1.2.2"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	for _, want := range []string{`part="These meters"`, `error="Invalid array length"`, "path=/work", "hub_version=v1.2.3", "page_version=v1.2.2", `stack="at meterCells"`, "level=ERROR"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, log)
		}
	}
}

func TestReportWithoutPartOrMessageIsRefused(t *testing.T) {
	t.Parallel()
	h, log := newHandler()
	for _, body := range []string{`{"message":"x"}`, `{"part":"x"}`, `not json`} {
		if rec := post(h, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", body, rec.Code)
		}
	}
	if log.Len() != 0 {
		t.Fatalf("logged a refused report: %s", log)
	}
}

func TestReportIsBounded(t *testing.T) {
	t.Parallel()
	h, log := newHandler()
	if rec := post(h, `{"part":"p","message":"`+strings.Repeat("é", 4000)+`"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d", rec.Code)
	}
	if n := strings.Count(log.String(), "é"); n != maxMessage/2 {
		t.Fatalf("message logged with %d characters, want %d (cut on a whole character)", n, maxMessage/2)
	}
	if rec := post(h, `{"part":"p","message":"`+strings.Repeat("x", MaxBody)+`"}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status %d", rec.Code)
	}
}

// A page in a render loop cannot fill the log: Burst reports a Window, then 429 until
// the window moves on.
func TestReportsAreLimitedPerWindow(t *testing.T) {
	t.Parallel()
	h, log := newHandler()
	now := time.Now()
	h.now = func() time.Time { return now }
	for i := range Burst + 5 {
		want := http.StatusNoContent
		if i >= Burst {
			want = http.StatusTooManyRequests
		}
		if rec := post(h, `{"part":"p","message":"m"}`); rec.Code != want {
			t.Fatalf("report %d: status %d, want %d", i, rec.Code, want)
		}
	}
	if n := strings.Count(log.String(), "level=ERROR"); n != Burst {
		t.Fatalf("logged %d reports, want %d", n, Burst)
	}
	now = now.Add(Window + time.Second)
	if rec := post(h, `{"part":"p","message":"m"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("after the window: status %d", rec.Code)
	}
}
