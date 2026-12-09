package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
)

// The remote client escapes what it puts in a query string: a scope holding "&" used to
// split into a second parameter.
func TestRemoteFleetClientEscapesQueryValues(t *testing.T) {
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query().Get("scope")+"|"+r.URL.Query().Get("limit")+"|"+r.URL.Query().Get("status"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	cli := fleetapi.NewRemoteFleetClient(ts.URL, "tok")
	ctx := context.Background()
	if _, err := cli.RecallMemory(ctx, "project:a&b=c", 7); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ListTasks(ctx, "running&x=1", "", 5); err != nil {
		t.Fatal(err)
	}
	want := []string{"project:a&b=c|7|", "|5|running&x=1"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("server saw %q, want %q", got, want)
	}
}
