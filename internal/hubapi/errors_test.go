package hubapi_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/registry"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/snapshot"
)

func status(err error) int {
	rec := httptest.NewRecorder()
	hubapi.WriteDomainError(rec, err)
	return rec.Code
}

// TestEveryDomainMapsItsErrorsAlike: each domain's sentinel answers with its kind's
// status however the domain wraps it, so no handler can map invalid input to 500 (as
// the registry's own copy of the mapping once did) or forget a kind.
func TestEveryDomainMapsItsErrorsAlike(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want int
	}{
		{alert.ErrNotFound, http.StatusNotFound}, {alert.ErrInvalid, http.StatusBadRequest},
		{pipeline.ErrNotFound, http.StatusNotFound}, {pipeline.ErrInvalid, http.StatusBadRequest},
		{registry.ErrNotFound, http.StatusNotFound}, {registry.ErrInvalid, http.StatusBadRequest},
		{githost.ErrNotFound, http.StatusNotFound}, {githost.ErrInvalid, http.StatusBadRequest}, {githost.ErrConflict, http.StatusConflict},
		{deploy.ErrNotFound, http.StatusNotFound}, {deploy.ErrInvalid, http.StatusBadRequest}, {deploy.ErrConflict, http.StatusConflict},
		{snapshot.ErrNotFound, http.StatusNotFound}, {snapshot.ErrInvalid, http.StatusBadRequest}, {snapshot.ErrConflict, http.StatusConflict},
		{runbook.ErrNotFound, http.StatusNotFound}, {runbook.ErrInvalid, http.StatusBadRequest}, {runbook.ErrConflict, http.StatusConflict},
		{provenance.ErrNotFound, http.StatusNotFound}, {provenance.ErrInvalid, http.StatusBadRequest}, {provenance.ErrConflict, http.StatusConflict},
		{epic.ErrNotFound, http.StatusNotFound}, {epic.ErrInvalid, http.StatusBadRequest}, {epic.ErrConflict, http.StatusConflict},
		{maintenance.ErrNotFound, http.StatusNotFound}, {maintenance.ErrInvalid, http.StatusBadRequest}, {maintenance.ErrConflict, http.StatusConflict},
		{incident.ErrNotFound, http.StatusNotFound}, {incident.ErrInvalid, http.StatusBadRequest}, {incident.ErrConflict, http.StatusConflict},
		{review.ErrNotFound, http.StatusNotFound}, {review.ErrInvalid, http.StatusBadRequest}, {review.ErrConflict, http.StatusConflict},
		{review.ErrUnavailable, http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		wrapped := fmt.Errorf("%w: repo %s", c.err, "x")
		if got := status(wrapped); got != c.want {
			t.Errorf("%v: status %d, want %d", wrapped, got, c.want)
		}
		if !errors.Is(wrapped, c.err) {
			t.Errorf("%v does not match its sentinel", wrapped)
		}
	}
}

func TestWriteDomainErrorWithoutAKindIs500(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	hubapi.WriteDomainError(rec, errors.New("disk full"))
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"error":"disk full"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}
