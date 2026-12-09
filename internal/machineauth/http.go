package machineauth

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The REST handlers. The controller mounts them (registerMachineAuthRoutes): the
// join itself unauthenticated (the code is the credential), the rest behind a
// person's authentication, and the {id} of a machine route resolved from a ref first.

// JoinCodeResponse is POST /api/machines/join-codes.
type JoinCodeResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	HubURL    string    `json:"hub_url"`
	Command   string    `json:"command"`
}

// HandleCreateJoinCode is POST /api/machines/join-codes.
func (s *Service) HandleCreateJoinCode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.clock()
	if n, err := s.store.CountActiveMachineJoinCodes(ctx, now); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	} else if n >= MaxActiveJoinCodes {
		hubapi.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many unused join codes; wait for them to expire"})
		return
	}
	code, err := auth.NewJoinCode()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	norm, _ := auth.NormalizeJoinCode(code)
	jc, err := s.store.CreateMachineJoinCode(ctx, store.MachineJoinCode{
		CreatedBy: audit.ActorFrom(ctx).User, CreatedAt: now, ExpiresAt: now.Add(JoinCodeTTL),
	}, auth.JoinCodeHash(norm))
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubURL := s.joinHubURL(r)
	s.audit.Record(ctx, store.AuditEvent{
		Action:   AuditJoinCode,
		Message:  "Created a machine join code (expires in 15 min)",
		MetaJSON: audit.Meta(map[string]any{"join_code_id": jc.ID, "expires_at": jc.ExpiresAt}),
	})
	hubapi.WriteJSON(w, http.StatusCreated, JoinCodeResponse{
		ID: jc.ID, Code: code, ExpiresAt: jc.ExpiresAt, HubURL: hubURL,
		Command: "syred join " + hubURL + " " + code,
	})
}

// JoinCodeStatus is GET /api/machines/join-codes/{id}.
type JoinCodeStatus struct {
	ID         string        `json:"id"`
	Status     JoinCodeState `json:"status"`
	ExpiresAt  time.Time     `json:"expires_at"`
	UsedAt     *time.Time    `json:"used_at,omitzero"`
	WorkerID   string        `json:"worker_id,omitempty"`
	WorkerSID  string        `json:"worker_sid,omitempty"`
	WorkerName string        `json:"worker_name,omitempty"`
}

// JoinCodeState is where a join code stands.
type JoinCodeState string

const (
	JoinCodePending JoinCodeState = "pending"
	JoinCodeUsed    JoinCodeState = "used"
	JoinCodeExpired JoinCodeState = "expired"
)

// HandleGetJoinCode is GET /api/machines/join-codes/{id}.
func (s *Service) HandleGetJoinCode(w http.ResponseWriter, r *http.Request) {
	jc, err := s.store.GetMachineJoinCode(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "join code not found"})
		return
	} else if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	st := JoinCodeStatus{ID: jc.ID, ExpiresAt: jc.ExpiresAt, UsedAt: jc.UsedAt, WorkerID: jc.WorkerID}
	switch {
	case jc.UsedAt != nil:
		st.Status = JoinCodeUsed
		if wk, err := s.store.GetWorker(r.Context(), jc.WorkerID); err == nil {
			st.WorkerSID, st.WorkerName = wk.SID, wk.Name
		}
	case !s.clock().Before(jc.ExpiresAt):
		st.Status = JoinCodeExpired
	default:
		st.Status = JoinCodePending
	}
	hubapi.WriteJSON(w, http.StatusOK, st)
}

// cleanLabel trims a self-reported label to 64 printable characters, or def if empty.
func cleanLabel(v, def string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(v))
	v = textutil.TruncateRunes(v, 64)
	if v == "" {

		return def
	}
	return v
}

// joinHubURL is the hub URL a manual machine should join: the configured public URL,
// else the URL the browser used unless that is loopback, else this host's name and
// port.
func (s *Service) joinHubURL(r *http.Request) string {
	public := strings.TrimSpace(s.hub.PublicURL())
	if public != "" {
		if u, err := url.Parse(public); err == nil && u.Host != "" {
			return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
		}
	}
	scheme := auth.RequestScheme(r)
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, ""
	}
	if host == "" || auth.IsLoopbackHost(host) {
		if h, _ := os.Hostname(); h != "" {
			host = h
		}
		if _, p, err := net.SplitHostPort(s.hub.ListenAddr()); err == nil && p != "" && p != "0" {
			port = p
		}
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return scheme + "://" + host
}

// MachineCredentialInfo is GET /api/workers/{id}/credential.
type MachineCredentialInfo struct {
	WorkerID string                    `json:"worker_id"`
	Launch   string                    `json:"launch,omitempty"`
	Active   []store.MachineCredential `json:"active"`
	// Revoked counts the machine's revoked credentials.
	Revoked int `json:"revoked"`
}

// HandleGetCredential is GET /api/workers/{id}/credential.
func (s *Service) HandleGetCredential(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row, ok := s.workerOr404(w, r)
	if !ok {
		return
	}
	creds, err := s.store.ListMachineCredentials(ctx, row.ID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	info := MachineCredentialInfo{WorkerID: row.ID, Launch: row.Launch, Active: []store.MachineCredential{}}
	for _, c := range creds {
		if c.RevokedAt == nil {
			info.Active = append(info.Active, c)
		} else {
			info.Revoked++
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, info)
}

// workerOr404 loads the machine r's {id} names, or answers 404 (or 500).
func (s *Service) workerOr404(w http.ResponseWriter, r *http.Request) (store.Worker, bool) {
	row, err := s.store.GetWorker(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
		return row, false
	} else if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return row, false
	}
	return row, true
}

// HandleRevokeCredential is POST /api/workers/{id}/credential/revoke.
func (s *Service) HandleRevokeCredential(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row, ok := s.workerOr404(w, r)
	if !ok {
		return
	}
	n, err := s.RevokeAndDisconnect(ctx, row.ID, "revoked by "+audit.ActorFrom(ctx).User)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditCredRevoke, WorkerID: row.ID, WorkerSID: row.SID,
		Message:  "Revoked the credential of " + row.Name + " and disconnected it",
		MetaJSON: audit.Meta(map[string]any{"revoked": n}),
	})
	s.hub.BroadcastMachine(ctx, row.ID)
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}

// HandleRotate is POST /api/machines/credentials/rotate.
func (s *Service) HandleRotate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		// Machine limits the rotation to one machine (its id or m- sid).
		Machine string `json:"machine"`
	}
	if !hubapi.DecodeOptionalJSON(w, r, &body) {
		return
	}
	workerID := ""
	if ref := strings.TrimSpace(body.Machine); ref != "" {
		id, err := s.store.ResolveID(r.Context(), ids.Machine, ref)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "machine " + ref + " not found"})
			return
		}
		workerID = id
	}
	res, err := s.rotateMachines(r.Context(), workerID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}
