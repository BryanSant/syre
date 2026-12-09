package audit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestActorDefaults(t *testing.T) {
	t.Parallel()
	if a := ActorFrom(context.Background()); a.User != "system" {
		t.Fatalf("default actor = %+v", a)
	}
	ctx := WithActor(context.Background(), "alice", "rest")
	if a := ActorFrom(WithDefaultActor(ctx, "orchestrator", "orchestrator")); a.User != "alice" {
		t.Fatalf("WithDefaultActor overrode an existing actor: %+v", a)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(ClientKindHeader, "evil")
	if got := RESTSource(r); got != "rest" {
		t.Fatalf("unknown client kind mapped to %q", got)
	}
}

func TestMeta(t *testing.T) {
	t.Parallel()
	if got := Meta(nil); got != "" {
		t.Fatalf("Meta(nil) = %q", got)
	}
	if got, want := Meta(map[string]any{"b": 1, "a": "x"}), `{"a":"x","b":1}`; got != want {
		t.Fatalf("Meta = %q, want %q (keys sorted)", got, want)
	}
}
