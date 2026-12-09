package gitops

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// Argo CD's view of an application, read through its API (GET
// /api/v1/applications/{name}) with a bearer token: whether it synced the commit a gitops
// deploy pushed, and whether what runs is healthy. Flux has no comparable API without a
// cluster client, so a Flux environment ends at the push.

// Sync is an application's sync status.
type Sync string

const (
	SyncSynced    Sync = "Synced"
	SyncOutOfSync Sync = "OutOfSync"
	SyncUnknown   Sync = "Unknown"
)

// Health is an application's health status.
type Health string

const (
	HealthHealthy     Health = "Healthy"
	HealthProgressing Health = "Progressing"
	HealthDegraded    Health = "Degraded"
	HealthSuspended   Health = "Suspended"
	HealthMissing     Health = "Missing"
	HealthUnknown     Health = "Unknown"
)

// AppStatus is an application's state: its sync status and the commit it synced to, and
// its health.
type AppStatus struct {
	Sync     Sync   `json:"sync"`
	Revision string `json:"revision,omitempty"`
	Health   Health `json:"health"`
	// Message is Argo CD's health or operation message, when it has one.
	Message string `json:"message,omitempty"`
}

// Verdict is what an application's status says of a deploy's commit.
type Verdict string

const (
	// VerdictWaiting: Argo CD has not synced the commit yet, or it is still progressing.
	VerdictWaiting Verdict = "waiting"
	// VerdictHealthy: synced to the commit and healthy.
	VerdictHealthy Verdict = "healthy"
	// VerdictDegraded: synced to the commit and degraded: the release failed.
	VerdictDegraded Verdict = "degraded"
)

// Judge says what status means for commit.
func (s AppStatus) Judge(commit string) Verdict {
	if s.Revision != commit {
		return VerdictWaiting
	}
	switch s.Health {
	case HealthDegraded:
		return VerdictDegraded
	case HealthHealthy:
		if s.Sync == SyncSynced {
			return VerdictHealthy
		}
	case HealthProgressing, HealthSuspended, HealthMissing, HealthUnknown:
	}
	return VerdictWaiting
}

// ArgoCD reads one Argo CD server's applications.
type ArgoCD struct {
	// URL is the server's base URL ("https://argocd.example.com").
	URL   string
	Token string
	HTTP  *http.Client
}

// Application reads an application's status. refresh asks Argo CD to compare with git
// now (it otherwise polls every few minutes).
func (a ArgoCD) Application(ctx context.Context, name string, refresh bool) (AppStatus, error) {
	u := strings.TrimSuffix(a.URL, "/") + "/api/v1/applications/" + url.PathEscape(name)
	if refresh {
		u += "?refresh=normal"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return AppStatus{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Accept", "application/json")
	hc := a.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return AppStatus{}, fmt.Errorf("argo cd: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return AppStatus{}, fmt.Errorf("argo cd: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		msg = textutil.TruncateBytes(msg, 200)

		return AppStatus{}, fmt.Errorf("argo cd answered %d for application %s: %s", resp.StatusCode, name, msg)
	}
	var app struct {
		Status struct {
			Sync struct {
				Status   Sync   `json:"status"`
				Revision string `json:"revision"`
			} `json:"sync"`
			Health struct {
				Status  Health `json:"status"`
				Message string `json:"message"`
			} `json:"health"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &app); err != nil {
		return AppStatus{}, fmt.Errorf("argo cd: the application does not read: %w", err)
	}
	return AppStatus{Sync: app.Status.Sync.Status, Revision: app.Status.Sync.Revision, Health: app.Status.Health.Status,
		Message: app.Status.Health.Message}, nil
}
