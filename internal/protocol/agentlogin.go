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

// LoginFlowKind is the kind of sign-in a declarative login flow walks the user
// through (AgentLoginEvent.Flow). Each flow declares it, so the browser knows the
// steps ahead from the first event rather than inferring them from later ones.
type LoginFlowKind string

const (
	// LoginFlowDeviceCode: the user copies a one-time code and types it on the
	// provider's site, then the CLI finishes on its own (Codex, Copilot).
	LoginFlowDeviceCode LoginFlowKind = "device_code"
	// LoginFlowDeviceLink: the link already carries the code; the code is shown only
	// so the user can check it matches, then the CLI finishes on its own (Grok device flow).
	LoginFlowDeviceLink LoginFlowKind = "device_link"
	// LoginFlowPasteBack: the user signs in on the provider's site and pastes an
	// authorization code back into Syre (Claude, Antigravity; Antigravity may also
	// finish without a paste).
	LoginFlowPasteBack LoginFlowKind = "paste_back"
	// LoginFlowBrowserLink: the user opens a link and the CLI finishes on its own,
	// with no code at all (Grok's unified browser link).
	LoginFlowBrowserLink LoginFlowKind = "browser_link"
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
	Flow      LoginFlowKind  `json:"flow,omitempty"` // the selected flow's kind; empty before a flow is selected or when none is
	URL       string         `json:"url,omitempty"`
	UserCode  string         `json:"user_code,omitempty"`
	NeedsCode bool           `json:"needs_code,omitempty"`
	PtyID     string         `json:"pty_id,omitempty"`
	Message   string         `json:"message,omitempty"`
	At        time.Time      `json:"at"`
}
