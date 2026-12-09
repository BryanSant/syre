package protocol

import "time"

// Agent sign-in: the worker drives an agent CLI's interactive login in a PTY,
// extracts the sign-in URL and device/user code, accepts a pasted authorization
// code when needed, and hands over the live PTY if a screen is not recognized.
// Sign-in URLs and codes are transient: they are delivered only to the
// requesting browser session and never spooled, logged or stored.
const (
	// MsgAgentLoginStart (browser -> hub -> worker) starts a sign-in flow for an account.
	// A new start for the same account supersedes any pending login.
	MsgAgentLoginStart = "agent.login.start"
	// MsgAgentLoginCode (browser -> hub -> worker) submits a pasted authorization code.
	MsgAgentLoginCode = "agent.login.code"
	// MsgAgentLoginCancel (browser -> hub -> worker) cancels a pending sign-in and kills its PTY.
	MsgAgentLoginCancel = "agent.login.cancel"
	// MsgAgentLoginEvent (worker -> hub -> requesting browser) streams sign-in progress.
	MsgAgentLoginEvent = "agent.login.event"
)

// LoginEventKind is what a sign-in event says (AgentLoginEvent.Kind).
type LoginEventKind string

const (
	LoginEventURL       LoginEventKind = "url"        // the sign-in URL to open (URL)
	LoginEventUserCode  LoginEventKind = "user_code"  // the device code to enter (UserCode)
	LoginEventNeedsCode LoginEventKind = "needs_code" // the flow waits for a pasted authorization code
	LoginEventDone      LoginEventKind = "done"       // signed in
	LoginEventError     LoginEventKind = "error"      // the flow failed (Message)
	LoginEventHandover  LoginEventKind = "handover"   // a screen was not recognized: the live PTY is handed over (PtyID)
)

// AgentLoginStart requests a worker to run the sign-in flow for AccountID (or for a new
// subscription when Provider and SubscriptionName are set).
type AgentLoginStart struct {
	LoginID          string `json:"login_id,omitempty"`
	WorkerID         string `json:"worker_id,omitempty"`
	AccountID        string `json:"account_id,omitempty"`
	Provider         string `json:"provider,omitempty"`
	SubscriptionName string `json:"subscription_name,omitempty"`
}

// AgentLoginCode delivers a user-pasted authorization code to an active sign-in flow.
type AgentLoginCode struct {
	LoginID   string `json:"login_id,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
	AccountID string `json:"account_id,omitempty"`
	Code      string `json:"code"`
}

// AgentLoginCancel cancels an active sign-in flow and kills its PTY.
type AgentLoginCancel struct {
	LoginID   string `json:"login_id,omitempty"`
	WorkerID  string `json:"worker_id,omitempty"`
	AccountID string `json:"account_id,omitempty"`
}

// AgentLoginEvent is one event streamed from the worker's sign-in engine to the
// requesting session. URL and UserCode are sensitive and must never be logged,
// spooled, persisted or broadcast.
type AgentLoginEvent struct {
	LoginID   string         `json:"login_id"`
	WorkerID  string         `json:"worker_id,omitempty"`
	AccountID string         `json:"account_id"`
	Kind      LoginEventKind `json:"kind"`
	URL       string         `json:"url,omitempty"`
	UserCode  string         `json:"user_code,omitempty"`
	NeedsCode bool           `json:"needs_code,omitempty"`
	PtyID     string         `json:"pty_id,omitempty"`
	Message   string         `json:"message,omitempty"`
	At        time.Time      `json:"at"`
}
