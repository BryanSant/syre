package machineauth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// The join codes, a machine's credentials and their rotation as a person manages them
// (machineauthhttp serves them).

var (
	// ErrTooManyJoinCodes: MaxActiveJoinCodes unused codes are outstanding.
	ErrTooManyJoinCodes = errors.New("too many unused join codes; wait for them to expire")
	// ErrJoinCodeNotFound: no join code has that id.
	ErrJoinCodeNotFound = hubapi.NewError(hubapi.NotFound, "join code not found")
	// ErrMachineNotFound: no machine has that id.
	ErrMachineNotFound = hubapi.NewError(hubapi.NotFound, "worker not found")
)

// JoinCodeResponse is a new join code, the only time its code is shown.
type JoinCodeResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	HubURL    string    `json:"hub_url"`
	Command   string    `json:"command"`
}

// CreateJoinCode mints a join code a manual machine joins hubURL with
// (ErrTooManyJoinCodes when too many are outstanding).
func (s *Service) CreateJoinCode(ctx context.Context, hubURL string) (JoinCodeResponse, error) {
	now := s.clock()
	if n, err := s.store.CountActiveMachineJoinCodes(ctx, now); err != nil {
		return JoinCodeResponse{}, err
	} else if n >= MaxActiveJoinCodes {
		return JoinCodeResponse{}, ErrTooManyJoinCodes
	}
	code, err := auth.NewJoinCode()
	if err != nil {
		return JoinCodeResponse{}, err
	}
	norm, _ := auth.NormalizeJoinCode(code)
	jc, err := s.store.CreateMachineJoinCode(ctx, store.MachineJoinCode{
		CreatedBy: audit.ActorFrom(ctx).User, CreatedAt: now, ExpiresAt: now.Add(JoinCodeTTL),
	}, auth.JoinCodeHash(norm))
	if err != nil {
		return JoinCodeResponse{}, err
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action:   AuditJoinCode,
		Message:  "Created a machine join code (expires in 15 min)",
		MetaJSON: audit.Meta(map[string]any{"join_code_id": jc.ID, "expires_at": jc.ExpiresAt}),
	})
	return JoinCodeResponse{
		ID: jc.ID, Code: code, ExpiresAt: jc.ExpiresAt, HubURL: hubURL,
		Command: "syred join " + hubURL + " " + code,
	}, nil
}

// JoinCodeStatus is where a join code stands, and the machine that used it.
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

// JoinCode is the status of join code id (ErrJoinCodeNotFound when there is none).
func (s *Service) JoinCode(ctx context.Context, id string) (JoinCodeStatus, error) {
	jc, err := s.store.GetMachineJoinCode(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return JoinCodeStatus{}, ErrJoinCodeNotFound
	} else if err != nil {
		return JoinCodeStatus{}, err
	}
	st := JoinCodeStatus{ID: jc.ID, ExpiresAt: jc.ExpiresAt, UsedAt: jc.UsedAt, WorkerID: jc.WorkerID}
	switch {
	case jc.UsedAt != nil:
		st.Status = JoinCodeUsed
		if wk, err := s.store.GetWorker(ctx, jc.WorkerID); err == nil {
			st.WorkerSID, st.WorkerName = wk.SID, wk.Name
		}
	case !s.clock().Before(jc.ExpiresAt):
		st.Status = JoinCodeExpired
	default:
		st.Status = JoinCodePending
	}
	return st, nil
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

// MachineCredentialInfo is a machine's credentials.
type MachineCredentialInfo struct {
	WorkerID string                    `json:"worker_id"`
	Launch   string                    `json:"launch,omitempty"`
	Active   []store.MachineCredential `json:"active"`
	// Revoked counts the machine's revoked credentials.
	Revoked int `json:"revoked"`
}

// Credentials is machine id's credentials (ErrMachineNotFound when there is none).
func (s *Service) Credentials(ctx context.Context, id string) (MachineCredentialInfo, error) {
	row, err := s.machine(ctx, id)
	if err != nil {
		return MachineCredentialInfo{}, err
	}
	creds, err := s.store.ListMachineCredentials(ctx, row.ID)
	if err != nil {
		return MachineCredentialInfo{}, err
	}
	info := MachineCredentialInfo{WorkerID: row.ID, Launch: row.Launch, Active: []store.MachineCredential{}}
	for _, c := range creds {
		if c.RevokedAt == nil {
			info.Active = append(info.Active, c)
		} else {
			info.Revoked++
		}
	}
	return info, nil
}

// machine loads machine id (ErrMachineNotFound when there is none).
func (s *Service) machine(ctx context.Context, id string) (store.Worker, error) {
	row, err := s.store.GetWorker(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return row, ErrMachineNotFound
	}
	return row, err
}

// RevokeMachine revokes machine id's credentials and disconnects it, for the person in
// ctx; it returns how many it revoked (ErrMachineNotFound when there is no machine).
func (s *Service) RevokeMachine(ctx context.Context, id string) (int, error) {
	row, err := s.machine(ctx, id)
	if err != nil {
		return 0, err
	}
	n, err := s.RevokeAndDisconnect(ctx, row.ID, "revoked by "+audit.ActorFrom(ctx).User)
	if err != nil {
		return 0, err
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditCredRevoke, WorkerID: row.ID, WorkerSID: row.SID,
		Message:  "Revoked the credential of " + row.Name + " and disconnected it",
		MetaJSON: audit.Meta(map[string]any{"revoked": n}),
	})
	s.hub.BroadcastMachine(ctx, row.ID)
	return n, nil
}
