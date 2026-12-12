/**
 * Agent chat on subscriptions: TypeScript mirror of internal/protocol/agentchat.go.
 * Field names are the Go JSON tags; times are RFC 3339 strings; `omitempty` fields are
 * optional. Keep this file in lockstep with the Go protocol.
 */

/** Event kinds (AgentChatEvent.kind). */
export const AGENT_EVENT = {
  sessionReady: 'session_ready',
  status: 'status',
  messageDelta: 'message_delta',
  message: 'message',
  thoughtDelta: 'thought_delta',
  toolCall: 'tool_call',
  plan: 'plan',
  elicitation: 'elicitation',
  elicitationResolved: 'elicitation_resolved',
  usage: 'usage',
  rateLimit: 'rate_limit',
  title: 'title',
  turnEnd: 'turn_end',
  subagent: 'subagent',
  job: 'job',
  error: 'error',
  userMessage: 'user_message',
  /**
   * What Syre itself told the agent (a note or a board pulse): with a user's prompt, into
   * a running turn, or as the whole prompt of a turn Syre started (starts_turn).
   */
  syreNote: 'syre_note',
  /** Something the user should know that is neither the agent's words nor a failure. */
  notice: 'notice',
  steerHeard: 'steer_heard',
  /** The hub moved the idle chat to another machine (text: a one-line summary). */
  machineSwitched: 'machine_switched',
  /** An observed session carried on in another of the agent's sessions (continued_in). */
  continued: 'continued',
} as const;
/** What an AgentChatEvent says (ChatEventKind in Go). */
export type ChatEventKind = (typeof AGENT_EVENT)[keyof typeof AGENT_EVENT];

/** Chat statuses (ChatStatus* in Go): the chat window's status pill. */
export type ChatStatus =
  | 'starting'
  | 'ready'
  | 'idle'
  | 'working'
  | 'awaiting_decision'
  | 'done'
  | 'dormant'
  | 'failed'
  | 'canceled'
  | 'suspended'
  | 'released';

/** Why a turn ended (StopReason in Go). */
export type StopReason = 'end_turn' | 'max_tokens' | 'max_turns' | 'refusal' | 'canceled' | 'error' | 'inferred_idle';

export interface AgentChatEvent {
  chat_id: string;
  turn_id?: string;
  seq: number;
  kind: ChatEventKind;
  at: string;
  /** UTC end time for a coalesced event that spans a range (e.g. folded deltas). */
  ended_at?: string;
  /** Monotonic elapsed milliseconds for a completed span (worker-computed). */
  duration_ms?: number;
  /** Monotonic milliseconds spent waiting on user elicitations during a turn. */
  wait_duration_ms?: number;

  /** Parent tool call that started this sub-agent's event, when any. */
  parent_tool_call_id?: string;

  status?: ChatStatus;
  agent_session_id?: string;
  message_id?: string;
  text?: string;

  tool_call?: AgentToolCall;
  attachments?: string[];
  images?: AgentImage[];
  plan?: AgentPlanItem[];
  elicitation?: AgentElicitation;
  usage?: AgentTokenUsage;
  rate_limit?: AgentRateLimit;
  error?: AgentChatError;

  /** Why the turn ended (on turn_end). */
  stop_reason?: StopReason;

  model?: string;
  effort?: string;
  approval_mode?: ApprovalMode;

  /** On machine_switched: where the chat moved and how its conversation came along. */
  switch?: MachineSwitch;
  /** On syre_note: structured board pulse when this note carries a pulse. */
  pulse?: BoardPulse;
  /** On syre_note: the note begins a turn Syre started (that turn has no user_message). */
  starts_turn?: boolean;
  /** On continued: the agent's id of the session this one carries on in. */
  continued_in?: string;
  /** On an observed session's awaiting_decision status: the tool call it waits for approval of. */
  pending_call?: ObservedPendingCall;
  /** On session_ready for an issue-backed chat: its working directory. */
  workdir?: string;
}

/** How a chat's agent conversation followed it to another machine (SwitchSession in Go). */
export type SwitchSession = 'native' | 'replay' | 'none';

/** A machine_switched event's detail (MachineSwitch in Go). */
export interface MachineSwitch {
  from: string;
  to: string;
  from_name?: string;
  to_name?: string;
  session: SwitchSession;
  cwd?: string;
  account_id?: string;
  model?: string;
  /** The old machine was not linked: the checkouts are the hub's latest stored turn's. */
  from_offline?: boolean;
  repos?: string[];
  replay_turns?: number;
  replay_omitted?: number;
}

/** Autopilot state on a board pulse header (PulseAutopilot in Go). */
export type PulseAutopilot = 'on' | 'off' | 'paused';

/** What actionable transition triggered a board pulse (PulseTriggerKind in Go). */
export type PulseTriggerKind =
  | 'review'
  | 'failed'
  | 'awaiting_decision'
  | 'followups'
  | 'needs_decomposition'
  | 'directive_expiring'
  | 'board_idle'
  | 'task_completed'
  | 'task_failed'
  | 'task_waiting_input'
  | 'stalled_session'
  | 'pipeline_failed'
  | 'deploy_awaiting_approval'
  | 'deploy_rolled_back'
  | 'incident_opened'
  | 'incident_resolved'
  | 'maintenance_tripped'
  | 'exec_checkin'
  | 'exec_finished'
  | 'batch_completed';

/** One actionable change summarized on a pulse's Trigger line (PulseTrigger in Go). */
export interface PulseTrigger {
  kind: PulseTriggerKind;
  issue_sid?: string;
  issue_sids?: string[];
  unblocked_sids?: string[];
  followups?: number;
  category?: ErrorKind;
  project?: string;
  summary?: string;
}

/** Compact hub -> Orchestrator status push carried on syre_note (BoardPulse in Go). */
export interface BoardPulse {
  autopilot_state: PulseAutopilot;
  time: string;
  fleet_up: number;
  fleet_total: number;
  fleet_notable?: string[];
  ready: number;
  dispatchable: number;
  running: number;
  awaiting_decision: number;
  awaiting_decision_sids?: string[];
  review: number;
  triggers?: PulseTrigger[];
}

/** What a tool call does (ToolCallKind in Go). */
export type ToolCallKind = 'read' | 'edit' | 'execute' | 'search' | 'fetch' | 'think' | 'other';
/** Where a tool call is (ToolCallStatus in Go). */
export type ToolCallStatus = 'pending' | 'running' | 'completed' | 'failed';

/** What kind of resource or artifact a tool call linked (AgentLinkKind in Go). */
export type AgentLinkKind = 'artifact' | 'file' | 'external';

/** A remote URL or local artifact file created or updated by a tool call (AgentLink in Go). */
export interface AgentLink {
  url?: string;
  path?: string;
  title?: string;
  kind?: AgentLinkKind;
  /** Stable resource identifier across updates (e.g. an artifact slug or file path). */
  id?: string;
}

export interface AgentToolCall {
  id: string;
  name: string;
  kind?: ToolCallKind;
  title?: string;
  status?: ToolCallStatus;
  input?: string;
  output?: string;
  exit_code?: number;
  paths?: string[];
  images?: AgentImage[];
  links?: AgentLink[];
  started_at?: string;
  ended_at?: string;
  duration_ms?: number;
  /** The hub holds this call's full input or file snapshots (GET .../tool-calls/{id}/detail). */
  has_detail?: boolean;
}

/**
 * A tool call as the transcript shows it: a call still pending or running when its turn
 * ended reads as canceled. 'canceled' is the transcript's own; the wire never carries it.
 */
export type ShownToolCall = Omit<AgentToolCall, 'status'> & { status?: ToolCallStatus | 'canceled' };

/** A reference to an image an agent read or returned (fetched through GET .../image). */
export interface AgentImage {
  id?: string;
  path?: string;
  media_type?: string;
  name?: string;
  size?: number;
  too_large?: boolean;
}

/** Where a plan entry is (PlanItemStatus in Go). */
export type PlanItemStatus = 'pending' | 'in_progress' | 'completed';

export interface AgentPlanItem {
  text: string;
  status?: PlanItemStatus;
}

export type ElicitationKind = 'permission' | 'question';

export type PermissionAction = 'run' | 'edit' | 'read' | 'fetch' | 'other';

/** What choosing an elicitation option does (OptionKind in Go). */
export type OptionKind = 'allow_once' | 'allow_always' | 'reject_once' | 'reject_always' | 'choice';

/**
 * The tool call an observed session's native permission prompt asks about, as its machine
 * read it from the agent's own records (ObservedPendingCall in Go).
 */
export interface ObservedPendingCall {
  tool: string;
  action: PermissionAction;
  command?: string;
  paths?: string[];
  url?: string;
  summary?: string;
  note?: string;
}

export interface AgentPermission {
  action: PermissionAction;
  summary?: string;
  command?: string;
  paths?: string[];
  url?: string;
  tool?: string;
  cwd?: string;
  note?: string;
  raw?: string;
}

export interface AgentElicitation {
  id: string;
  kind: ElicitationKind;
  title: string;
  detail?: string;
  permission?: AgentPermission;
  tool_call?: AgentToolCall;
  options?: AgentElicitationOption[];
  allow_text?: boolean;
  /** The hub's question (q…) this card shows; answered through the question queue. */
  question_id?: string;
  /** A hard stop (destructive or irreversible) that no auto-approval may answer. */
  hard_stop?: boolean;
  hard_stop_reason?: string;
}

export interface AgentElicitationOption {
  id: string;
  label: string;
  kind?: OptionKind;
  /** What happens if the user picks it (ask_user questions). */
  consequence?: string;
  recommended?: boolean;
}

export interface AgentTokenUsage {
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_create_tokens?: number;
  cost_usd?: number;
}

/** How much of a usage window is left (RateLimitState in Go). */
export type RateLimitState = 'ok' | 'warning' | 'exhausted';

export interface AgentRateLimit {
  /** five_hour, seven_day, seven_day_opus, monthly, daily, ... */
  window: string;
  used_percent?: number;
  resets_at?: string;
  state?: RateLimitState;
  /** The vendor's name for a bucket ("Gemini Models"); shown in place of the window's name. */
  label?: string;
  window_minutes?: number;
  /** When the numbers were read (a fetch or a session's report). */
  observed_at?: string;
  /** The provider's credit top-up page; set only on the RATE_LIMIT_WINDOW_CREDITS window. */
  billing_url?: string;
}

/** The window of prepaid API credits (Go protocol.RateLimitWindowCredits): no reset time. */
export const RATE_LIMIT_WINDOW_CREDITS = 'credits';

/** What kind of failure it was (ErrorKind in Go): a chat error's kind, an attempt's failure category. */
export type ErrorKind =
  | 'auth'
  | 'usage_limit'
  | 'rate_limit'
  | 'exit'
  | 'not_installed'
  | 'model'
  | 'timeout'
  | 'protocol'
  | 'other'
  | 'oom'
  | 'disk_full'
  | 'missing_tool'
  | 'verify'
  | 'agent_error'
  | 'canceled'
  | 'lost'
  | 'conflict'
  | 'stalled'
  | 'memory_pressure_shed'
  | 'host_memory_full'
  | 'migration'
  | 'prepare';

export interface AgentChatError {
  kind: ErrorKind;
  message: string;
  exit_code?: number;
  stderr?: string;
  resets_at?: string;
  window?: string;
  billing_url?: string;
  retryable?: boolean;
}

// --- Agent interactive sign-in (protocol/agentlogin.go) -----------------------------

/** What a sign-in event says (LoginEventKind in Go). */
export type LoginEventKind = 'url' | 'user_code' | 'needs_code' | 'done' | 'error' | 'handover';
/** The kind of sign-in a login flow walks the user through (LoginFlowKind in Go). */
export type LoginFlowKind = 'device_code' | 'device_link' | 'paste_back' | 'browser_link';

export interface AgentLoginStart {
  login_id?: string;
  worker_id?: string;
  account_id?: string;
  provider?: string;
  subscription_name?: string;
}

export interface AgentLoginCallback {
  login_id: string;
  worker_id?: string;
  callback_url: string;
}

export interface AgentLoginCode {
  login_id?: string;
  worker_id?: string;
  account_id?: string;
  code: string;
}

export interface AgentLoginCancel {
  login_id?: string;
  worker_id?: string;
  account_id?: string;
}

/**
 * One event streamed from the worker's sign-in engine. URL and user_code are
 * sensitive: never store them in localStorage, logs, or console output.
 */
export interface AgentLoginEvent {
  login_id: string;
  worker_id?: string;
  account_id: string;
  kind: LoginEventKind;
  flow?: LoginFlowKind;
  url?: string;
  user_code?: string;
  needs_code?: boolean;
  pty_id?: string;
  message?: string;
  at: string;
}

// --- Capabilities -------------------------------------------------------------------

export type AuthState = 'ok' | 'logged_out' | 'expiring' | 'unknown';
/** Where an account's model list came from (ModelsSource in Go). */
export type ModelsSource = 'discovered' | 'fallback';
/** How an account signs in (AuthMethod in Go). */
export type AuthMethod = 'oauth' | 'long_lived_token' | 'api_key';

export interface AgentAccount {
  id: string;
  agent: string;
  label: string;
  is_default: boolean;
  version?: string;

  auth: AgentAuthStatus;
  plan?: string;
  models?: AgentModel[];
  models_source?: ModelsSource;
  default_model?: string;
  approval_modes?: AgentApprovalMode[];
  default_approval_mode?: ApprovalMode;
  usage?: AgentRateLimit[];
  usage_note?: string;
  checked_at: string;
  chat_supported: boolean;
  /** The plan's prepaid credit balance, when it has one (codex). */
  credits?: { balance?: string; unlimited?: boolean; currency?: string };
  /** The engine can fork a session (a copy that runs on its own). */
  fork?: boolean;
}

export interface AgentAuthStatus {
  state: AuthState;
  method?: AuthMethod;
  email?: string;
  expires_at?: string;
  detail?: string;
}

export interface AgentModel {
  id: string;
  display_name: string;
  description?: string;
  is_default?: boolean;
  efforts?: AgentEffort[];
  default_effort?: string;
  context_tokens?: number;
}

export interface AgentEffort {
  id: string;
  label: string;
  short?: string;
}

/** One of Syre's canonical approval modes (Go protocol.ApprovalMode). */
export type ApprovalMode = 'plan' | 'ask' | 'auto' | 'full-access';

/** An approval mode's icon (Go protocol.ApprovalIcon). */
export type ApprovalIcon = 'eye' | 'shield' | 'shield-check' | 'shield-alert';

export interface AgentApprovalMode {
  id: ApprovalMode;
  label: string;
  description?: string;
  /** 0 read-only/plan, 1 asks, 2 accepts edits, 3 auto/approve-for-me, 4 full access. */
  risk: number;
  icon?: ApprovalIcon;
  /**
   * When non-empty, the mode can't be used on this worker and this is why (e.g. syred
   * runs with --sandbox, which refuses full-access modes).
   */
  disabled?: string;
}

/**
 * One subscription as the hub lists it (SYR-2Q6YJ),
 * usable on every machine with its CLI. worker_id is its keeper, the machine that reads its
 * login and usage ("" while none with the CLI is connected).
 */
export interface FleetAccount extends AgentAccount {
  worker_id: string;
  worker_name?: string;
  worker_online: boolean;
  updated_at: string;
  /** A usage window is used up (exhausted_window, until exhausted_until when known). */
  exhausted: boolean;
  exhausted_window?: string;
  exhausted_until?: string;
  /**
   * The account work moves to while this one cannot take it (used up, signed out, off):
   * the hub's choice, the next usable one in the person's order. Absent when none.
   */
  substitute?: string;
  /** A management key is stored on the hub for this Grok account (never the key; SYR-WKC7A). */
  xai_management_key?: boolean;
  /** Why the xAI prepaid balance is missing, when a management key is set. */
  balance_note?: string;
  /** An API-key account's cost so far (no subscription windows; SYR-BA6HV). */
  spend?: { today_usd: number; month_usd: number; as_of: string };
}

// --- Hub chat sessions (browser-facing) ---------------------------------------------

/** Where a chat's title came from (ChatTitleSource* in Go). */
export type ChatTitleSource = 'default' | 'prompt' | 'agent' | 'user';

/** Fields the PWA sends when creating an agent chat. */
export interface AgentChatCreateRequest {
  title?: string;
  title_source?: ChatTitleSource;
  worker_id?: string;
  agent?: string;
  account_id?: string;
  model?: string;
  effort?: string;
  approval_mode?: ApprovalMode;
  cwd?: string;
  fleet_tools?: boolean;
  project_id?: string;
  issue_id?: string;
  repo_id?: string;
  branch?: string;
  use_checkout?: boolean;
  new_task?: { title: string; kind?: string; repo_ids?: string[] };
}

/** PATCH /api/chats/{id}: rename or change session settings. */
export interface AgentChatPatch {
  title?: string;
  model?: string;
  effort?: string;
  approval_mode?: ApprovalMode;
  account_id?: string;
  cwd?: string;
}
