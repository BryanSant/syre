package hubapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/ids"
)

type fakeResolver map[string]string

func (f fakeResolver) ResolveID(_ context.Context, _ ids.Kind, ref string) (string, error) {
	switch id := f[ref]; id {
	case "":
		return "", fmt.Errorf("%q: not found", ref)
	case "ambiguous":
		return "", fmt.Errorf("%q: %w", ref, ids.ErrAmbiguousRef)
	default:
		return id, nil
	}
}

// ByRef hands next the id a ref resolves to, leaves an unknown ref for next to report,
// and answers an ambiguous one with a 409 without calling next.
func TestByRef(t *testing.T) {
	t.Parallel()
	refs := fakeResolver{"i7": "0193-id", "PLAT-1": "ambiguous"}
	for _, tc := range []struct {
		ref, wantID string
		wantStatus  int
	}{
		{"i7", "0193-id", http.StatusOK},
		{"nope", "nope", http.StatusOK},
		{"PLAT-1", "", http.StatusConflict},
	} {
		var got string
		mux := http.NewServeMux()
		mux.HandleFunc("GET /x/{id}", ByRef(refs, ids.Issue, func(w http.ResponseWriter, r *http.Request) {
			got = r.PathValue("id")
		}))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x/"+tc.ref, nil))
		if rec.Code != tc.wantStatus || got != tc.wantID {
			t.Errorf("ref %q: status %d, next saw %q; want %d, %q", tc.ref, rec.Code, got, tc.wantStatus, tc.wantID)
		}
	}
}
