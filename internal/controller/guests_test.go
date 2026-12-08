package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/store"
)

func TestTransportForWorkerGuest(t *testing.T) {
	t.Parallel()
	localGuest := store.Worker{ID: "w1", Launch: store.LaunchGuest, GuestKind: "wsl", GuestTarget: "Ubuntu"}
	if got := transportForWorker(localGuest); got != TransportLocal {
		t.Fatalf("local guest transport = %q, want %q", got, TransportLocal)
	}
	sshGuest := store.Worker{ID: "w2", Launch: store.LaunchGuest, SSHTarget: "winbox", ParentWorkerID: "host1", GuestKind: "wsl", GuestTarget: "Ubuntu"}
	if got := transportForWorker(sshGuest); got != TransportSSH {
		t.Fatalf("ssh guest transport = %q, want %q", got, TransportSSH)
	}
}

func TestGuestWorkerStoreRoundTrip(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	s := lt.srv
	ctx := context.Background()

	wk, err := s.store.EnsureWorker(ctx, store.Worker{
		ID:             "0195c8a2-0000-7000-8000-000000000101",
		Name:           "winbox-ubuntu",
		HostGroup:      "winbox",
		OS:             "linux",
		Arch:           "amd64",
		Isolation:      "vm",
		Launch:         store.LaunchGuest,
		SSHTarget:      "winbox",
		ParentWorkerID: "0195c8a2-0000-7000-8000-000000000100",
		GuestKind:      string(guest.KindWSL),
		GuestTarget:    "Ubuntu-24.04",
	})
	if err != nil {
		t.Fatalf("EnsureWorker: %v", err)
	}
	got, err := s.store.GetWorker(ctx, wk.ID)
	if err != nil {
		t.Fatalf("GetWorker: %v", err)
	}
	if got.Launch != store.LaunchGuest || got.ParentWorkerID != "0195c8a2-0000-7000-8000-000000000100" ||
		got.GuestKind != "wsl" || got.GuestTarget != "Ubuntu-24.04" || got.SSHTarget != "winbox" {
		t.Fatalf("unexpected guest worker: %+v", got)
	}
}

func TestDiscoverGuestsAndBootstrapValidation(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	s := lt.srv

	// GET /api/guests/discover returns 200 with hosts slice.
	req := httptest.NewRequest(http.MethodGet, "/api/guests/discover", nil)
	rec := httptest.NewRecorder()
	s.handleDiscoverGuests(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Hosts []HostGuestDiscovery `json:"hosts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal discover: %v", err)
	}

	// POST /api/guests/bootstrap rejects invalid kind.
	badBody := bytes.NewBufferString(`{"kind":"invalid","target":"foo"}`)
	req2 := httptest.NewRequest(http.MethodPost, "/api/guests/bootstrap", badBody)
	rec2 := httptest.NewRecorder()
	s.handleGuestBootstrap(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("invalid kind status = %d, want 400", rec2.Code)
	}

	// POST /api/guests/bootstrap rejects missing target.
	badBody2 := bytes.NewBufferString(`{"kind":"wsl","target":""}`)
	req3 := httptest.NewRequest(http.MethodPost, "/api/guests/bootstrap", badBody2)
	rec3 := httptest.NewRecorder()
	s.handleGuestBootstrap(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("missing target status = %d, want 400", rec3.Code)
	}

	// POST /api/guests/bootstrap rejects unknown host_worker_id.
	badBody3 := bytes.NewBufferString(`{"host_worker_id":"0195c8a2-0000-7000-8000-000000009999","kind":"wsl","target":"Ubuntu"}`)
	req4 := httptest.NewRequest(http.MethodPost, "/api/guests/bootstrap", badBody3)
	rec4 := httptest.NewRecorder()
	s.handleGuestBootstrap(rec4, req4)
	if rec4.Code != http.StatusNotFound {
		t.Fatalf("unknown host status = %d, want 404", rec4.Code)
	}
}
