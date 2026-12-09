package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// Every work handler that takes an autonomy policy or a delivery mode refuses an invalid
// one and names the field.
func TestWorkHandlersRefuseInvalidAutonomyAndDelivery(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	tk, err := cs.st.CreateIssue(context.Background(), store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Valid", Status: store.IssueStatusBacklog})
	if err != nil {
		t.Fatal(err)
	}
	badApproval := map[string]any{"approval_mode": "whenever"}
	badQuestions := map[string]any{"question_autonomy": "telepathy"}
	for _, c := range []struct {
		method, path string
		body         map[string]any
		want         string
	}{
		{http.MethodPost, "/api/projects", map[string]any{"name": "P1", "autonomy": badApproval}, "autonomy.approval_mode"},
		{http.MethodPost, "/api/projects", map[string]any{"name": "P2", "autonomy": badQuestions}, "autonomy.question_autonomy"},
		{http.MethodPost, "/api/projects", map[string]any{"name": "P3", "delivery_mode": "carrier-pigeon"}, "delivery_mode"},
		{http.MethodPatch, "/api/projects/" + store.DefaultProjectID, map[string]any{"autonomy": badApproval}, "autonomy.approval_mode"},
		{http.MethodPatch, "/api/projects/" + store.DefaultProjectID, map[string]any{"delivery_mode": "carrier-pigeon"}, "delivery_mode"},
		{http.MethodPost, "/api/issues", map[string]any{"title": "Bad", "project_id": store.DefaultProjectID, "autonomy": badQuestions}, "autonomy.question_autonomy"},
		{http.MethodPatch, "/api/issues/" + tk.ID, map[string]any{"autonomy": badApproval}, "autonomy.approval_mode"},
	} {
		code, raw := cs.api(t, c.method, c.path, c.body)
		if code != http.StatusBadRequest || !strings.Contains(string(raw), c.want) {
			t.Errorf("%s %s %v: %d %s; want 400 naming %s", c.method, c.path, c.body, code, raw, c.want)
		}
	}
}
