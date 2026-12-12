import type {
  AgentProfile,
  AgentSetupBinding,
  SetupScope,
  UpsertAgentProfileRequest,
} from '../models/agent-profile.models';
import type {
  AgentRoster,
  CreateSubscriptionRequest,
  SubscriptionMeta,
  ImportSubscriptionRequest,
  UpdateSubscriptionRequest,
} from '../models/subscription.models';
import type {
  CurrentFile,
  EditorAvailability,
  EditorOpenResult,
  EditorSettings,
  PathRoots,
  SaveSessionResult,
  ToolCallDetail,
  TranscriptSource,
} from '../models/file-view.models';
import type { UpdateSettings, UpdateStatus } from '../models/update.models';
import type { AgentUpdateFleetStatus, AgentUpdateSettings } from '../models/agent-update.models';
import type { WorkspaceFolders } from '../../shared/machines/workspace-folder';
import type {
  DiscoveredRepoProposal,
  DiscoveryApplyRequest,
  DiscoveryApplyResponse,
  DiscoveryIgnoreItem,
  ProjectDiscoveryClassifyResponse,
  ProjectDiscoveryResponse,
  SharedRepoDisambiguateRequest,
  SharedRepoDisambiguateResponse,
} from '../models/discovery.models';
import type { ChatScopeView, MachineGroup, MachineTarget } from '../../shared/machines/machine-target';
import type {
  AppSettings,
  AuditListResponse,
  AuditQuery,
  AuthMe,
  AutopilotProjectState,
  AutopilotState,
  ChatMessage,
  ChatSession,
  CompactionRun,
  RetentionDays,
  StorageResponse,
  Task,
  DispatchTaskRequest,
  FSListResult,
  FleetSnapshotResponse,
  CreateDirectiveRequest,
  PolicyDirective,
  PolicyProposal,
  GitCommitResult,
  GitInspectResult,
  QueueItem,
  Project,
  Repo,
  IssueSteerRequest,
  SSHBootstrapResult,
  SetupStatus,
  AddLocalWorkerResult,
  GuestBootstrapRequest,
  GuestBootstrapResult,
  HostGuestDiscovery,
  JoinCode,
  JoinCodeStatus,
  MachineCredentialInfo,
  WorkerPorts,
  MachineDaemonStatus,
  RotationResponse,
  SSHHost,
  SessionDefaults,
  TaskEvent,
  Attempt,
  RunDigest,
  Issue,
  ExternalRef,
  IssueComment,
  IssueDigestLine,
  IssueEdge,
  IssueRepoBinding,
  IssueRollup,
  WakeLockStatus,
  Worker,
  AutonomyPolicy,
  PolicyReport,
  MetricSeries,
  ProcessKillResult,
  MachinePolicy,
  PlacementLogEntry,
  PushPrefs,
  TerminalScrollback,
  ShareResolution,
  FleetCapacity,
  MachineMeters,
} from '../models/syre.models';
import type { LoadHistory, NodeDetail, ShellPolicySettings, ShellReminder } from '../models/activity.models';
import type {
  DevicesResponse,
  Device,
  LoginRequest,
  McpCredential,
  NetworkStatus,
  PairResponse,
  PairingCode,
} from '../models/device.models';
import type { Acceptance, DeliveryPlan, Review, ReviewVerdict, ReviewResult } from '../models/review.models';
import type {
  ForgeDetectResult,
  ForgeDevicePoll,
  ForgeDeviceStart,
  ForgeHost,
  ForgeKind,
  ForgeTokenSaveResult,
} from '../models/forge.models';
import type { AgentChatCreateRequest, AgentChatEvent, AgentChatPatch, FleetAccount } from '../models/agent-chat.models';
import type {
  AdoptMode,
  AdoptObservedResult,
  ChatActionResult,
  FleetEventQuery,
  FleetEventsResponse,
  FleetPause,
  FleetPauseResult,
  Hold,
  OverrideRequest,
  ReleaseChatResult,
  TaskActionResult,
  UserRequest,
  Veto,
  VetoReason,
  WorkerControlResult,
} from '../models/control.models';
import type {
  AutopilotPolicyBundle,
  AutopilotPolicyUpdate,
} from '../models/autopilot-policy.models';
import type {
  QuestionAdoptReplyRequest,
  QuestionAdoptReplyResult,
  QuestionAnswerRequest,
  QuestionContextTurns,
  QuestionMetrics,
  QuestionSettings,
  QuestionSettingsUpdate,
  QuestionView,
} from '../models/question.models';
import type { ChatEventsPage } from '../state/chat-window';
import { CHAT_PROTOCOL, type ChatEventSearchResult, type ChatEventsQuery } from './chat-protocol';

/** A login with its display name (SYR-98VFV). */
export interface Person {
  login: string;
  display_name?: string;
  /** The name the user set themselves ('' = detected). */
  override?: string;
}

/** GET /api/tasks/{id}/transcript: an observed session's transcript, read on its machine. */
export interface ObservedTranscriptResponse {
  external_id: string;
  available: boolean;
  reason?: string;
  truncated?: boolean;
  events?: AgentChatEvent[] | null;
}

/** One capped page from GET /api/issues/{id}/inspect. */
export interface InspectResult {
  target?: string;
  kind?: string;
  text?: string;
  truncated?: boolean;
  offset?: number;
  next_offset?: number;
  max_lines?: number;
  note?: string;
  repo?: string;
  task_id?: string;
  task_sid?: string;
}

/** Error thrown for non-2xx responses; carries the HTTP status and the JSON error body's other fields. */
export class ApiError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly details: Readonly<Record<string, unknown>> = {},
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

/**
 * Custom header sent on every PWA request. Browsers never attach custom headers to
 * cross-site form posts / simple requests, so the hub can treat its presence as a
 * CSRF signal alongside Origin / Sec-Fetch-Site checks.
 */
export const SYRE_REQUEST_HEADER = 'X-Syre-Request';

/** Paths whose 401 means "bad credentials" rather than "session expired". */
const AUTH_EXEMPT_PATHS = ['/api/auth/login', '/api/auth/pair'];

export interface SSHBootstrapRequest {
  target: string;
  sandbox?: boolean;
  enable_mock?: boolean;
  /** SHA256 fingerprint the operator confirmed after a host_key_confirmation result. */
  accept_host_key?: string;
}

/** Frames streamed by POST /api/ssh/bootstrap. Unknown types are passed through. */
export type SSHBootstrapEvent =
  | { type: 'stage'; stage?: string; label?: string; detail?: string }
  | { type: 'done'; result: SSHBootstrapResult }
  | { type: string; [key: string]: unknown };

export type GuestBootstrapEvent =
  | { type: 'stage'; stage?: string; label?: string; status?: string; detail?: string }
  | { type: 'done'; result: GuestBootstrapResult }
  | { type: string; [key: string]: unknown };

export interface SSHBootstrapOptions {
  /** Aborts the request (closing the stream) when signalled, e.g. on modal close. */
  signal?: AbortSignal;
  /** Receives every streamed frame in order. */
  onEvent?: (ev: SSHBootstrapEvent) => void;
}

/**
 * Parses a `text/event-stream` body, yielding the JSON payload of each `data:` event.
 * Multi-line data fields are joined per the SSE spec; malformed JSON is skipped.
 */
export async function* readServerSentEvents<T>(body: ReadableStream<Uint8Array>): AsyncGenerator<T> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = '';
  const parse = (block: string): T | undefined => {
    const data = block
      .split('\n')
      .filter((l) => l.startsWith('data:'))
      .map((l) => l.slice(5).replace(/^ /, ''))
      .join('\n');
    if (!data) return undefined;
    try {
      return JSON.parse(data) as T;
    } catch {
      return undefined;
    }
  };
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true }).replace(/\r\n/g, '\n');
      let sep: number;
      while ((sep = buf.indexOf('\n\n')) !== -1) {
        const ev = parse(buf.slice(0, sep));
        buf = buf.slice(sep + 2);
        if (ev !== undefined) yield ev;
      }
    }
    const tail = parse((buf + decoder.decode()).trim());
    if (tail !== undefined) yield tail;
  } finally {
    reader.releaseLock();
  }
}

export class ApiClientService {
  private unauthorizedHandler: (() => void) | null = null;

  constructor(auth?: { handleSessionExpired(): void }) {
    if (auth) {
      this.unauthorizedHandler = () => auth.handleSessionExpired();
    }
  }

  /** Registers the callback invoked when any request reports an expired/invalid session. */
  setUnauthorizedHandler(fn: (() => void) | null): void {
    this.unauthorizedHandler = fn;
  }

  /**
   * Low-level fetch wrapper: same-origin credentials, the CSRF marker header, a JSON
   * Content-Type for every state-changing request (bodiless ones get `{}`), 401
   * session-expiry detection and ApiError mapping for non-2xx responses.
   */
  private async send(
    path: string,
    init: RequestInit = {},
    opts: { json?: boolean; acceptStatuses?: number[] } = {},
  ): Promise<Response> {
    const method = (init.method ?? 'GET').toUpperCase();
    const headers = new Headers(init.headers);
    headers.set(SYRE_REQUEST_HEADER, '1');
    let body = init.body;
    if (opts.json !== false) {
      if (!headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
      if (body == null && (method === 'POST' || method === 'PUT' || method === 'PATCH')) {
        body = '{}';
      }
    }
    const res = await fetch(path, { ...init, method, headers, body, credentials: 'same-origin' });
    if (!res.ok && !opts.acceptStatuses?.includes(res.status)) {
      if (res.status === 401 && !AUTH_EXEMPT_PATHS.includes(path.split('?')[0])) {
        this.unauthorizedHandler?.();
      }
      const err = await readErrorBody(res);
      throw new ApiError(friendlyErrorMessage(res, err.message), res.status, err.details);
    }
    return res;
  }

  /** A JSON request; a domain's own API service (features/pipeline) builds on it. */
  async request<T>(path: string, init?: RequestInit): Promise<T> {
    const res = await this.send(path, init);
    return (await res.json()) as T;
  }

  /** A request whose success has no body (204 No Content). */
  async requestNoContent(path: string, init?: RequestInit): Promise<void> {
    await this.send(path, init);
  }

  getMe(): Promise<AuthMe> {
    return this.request<AuthMe>('/api/auth/me');
  }

  /** The login page's "Use recovery key" fallback: signs this browser in as a new device. */
  login(token: string, name = ''): Promise<PairResponse> {
    return this.request('/api/auth/login', {
      method: 'POST',
      body: JSON.stringify({ token, name }),
    });
  }

  /** Signing out revokes this browser's device credential. */
  logout(): Promise<{ ok: boolean }> {
    return this.request('/api/auth/logout', { method: 'POST' });
  }

  /** Redeems a pairing code (/pair/{code}); the hub sets the session cookie. */
  pair(code: string, name: string): Promise<PairResponse> {
    return this.request('/api/auth/pair', { method: 'POST', body: JSON.stringify({ code, name }) });
  }

  getUpdate(): Promise<UpdateStatus> {
    return this.request<UpdateStatus>('/api/update');
  }

  checkUpdate(): Promise<UpdateStatus> {
    return this.request<UpdateStatus>('/api/update/check', { method: 'POST' });
  }

  applyUpdate(): Promise<UpdateStatus> {
    return this.request<UpdateStatus>('/api/update/apply', { method: 'POST' });
  }

  putUpdateSettings(settings: UpdateSettings): Promise<UpdateStatus> {
    return this.request<UpdateStatus>('/api/update/settings', { method: 'PUT', body: JSON.stringify(settings) });
  }

  /** Agent CLI auto-updates: each (machine, agent) pair's state and the fleet settings. */
  getAgentUpdates(): Promise<AgentUpdateFleetStatus> {
    return this.request<AgentUpdateFleetStatus>('/api/agent-updates');
  }

  putAgentUpdateSettings(settings: AgentUpdateSettings): Promise<AgentUpdateFleetStatus> {
    return this.request<AgentUpdateFleetStatus>('/api/agent-updates/settings', {
      method: 'PUT',
      body: JSON.stringify(settings),
    });
  }

  listDevices(): Promise<DevicesResponse> {
    return this.request<DevicesResponse>('/api/devices');
  }

  renameDevice(id: string, name: string): Promise<Device> {
    return this.request<Device>(`/api/devices/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify({ name }) });
  }

  revokeDevice(id: string): Promise<{ ok: boolean }> {
    return this.request(`/api/devices/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  createPairingCode(): Promise<PairingCode> {
    return this.request<PairingCode>('/api/pairing-codes', { method: 'POST' });
  }

  getNetworkStatus(): Promise<NetworkStatus> {
    return this.request<NetworkStatus>('/api/network');
  }

  setNetworkAccess(enabled: boolean): Promise<NetworkStatus> {
    return this.request<NetworkStatus>('/api/network/access', {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    });
  }

  createMcpCredential(name: string): Promise<McpCredential> {
    return this.request<McpCredential>('/api/devices/mcp', { method: 'POST', body: JSON.stringify({ name }) });
  }

  getLoginRequest(code: string): Promise<LoginRequest> {
    return this.request<LoginRequest>(`/api/auth/device-code/${encodeURIComponent(code)}`);
  }

  decideLoginRequest(code: string, approve: boolean): Promise<{ ok: boolean }> {
    return this.request(`/api/auth/device-code/${encodeURIComponent(code)}/${approve ? 'approve' : 'deny'}`, { method: 'POST' });
  }

  getFleet(): Promise<FleetSnapshotResponse> {
    return this.request<FleetSnapshotResponse>('/api/fleet');
  }

  /** Approve or request changes on finished work; the hub also reviews the PR with gh. */
  reviewTask(taskId: string, decision: ReviewVerdict, note?: string): Promise<ReviewResult> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/review`, {
      method: 'POST',
      body: JSON.stringify({ decision, note: note || undefined }),
    });
  }

  /** Pins a task or chat ("Keep") so retention never compacts it, or unpins it. */
  setKeep(kind: 'task', id: string, keep: boolean): Promise<{ task: Task }>;
  setKeep(kind: 'chat', id: string, keep: boolean): Promise<{ chat: ChatSession }>;
  setKeep(kind: 'task' | 'chat', id: string, keep: boolean): Promise<{ task?: Task; chat?: ChatSession }> {
    return this.request(`/api/${kind === 'task' ? 'tasks' : 'chats'}/${encodeURIComponent(id)}/keep`, {
      method: 'PUT',
      body: JSON.stringify({ keep }),
    });
  }

  /** Settings → Storage: size, breakdown, retention and the last compaction pass. */
  getStorage(fresh = false): Promise<StorageResponse> {
    return this.request(`/api/storage${fresh ? '?fresh=1' : ''}`);
  }

  setRetention(r: RetentionDays): Promise<StorageResponse> {
    return this.request('/api/storage/retention', { method: 'PUT', body: JSON.stringify(r) });
  }

  /** Load history of subjects (task:<id>, chat:<id>, agent:<worker>, other:<worker>). */
  getMetrics(subjects: string[], range: string): Promise<{ range: string; series: MetricSeries[] | null }> {
    return this.request(`/api/metrics?subject=${encodeURIComponent(subjects.join(','))}&range=${encodeURIComponent(range)}`);
  }

  /** Stops one process on a machine (the start time guards against a reused PID). */
  killProcess(workerId: string, pid: number, startedAt?: string): Promise<ProcessKillResult> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/processes/kill`, {
      method: 'POST',
      body: JSON.stringify({ pid, started_at: startedAt ?? '0001-01-01T00:00:00Z' }),
    });
  }

  /** How often each agent ran through Syre lately (SYR-EJN4F). */
  getAgentUse(): Promise<{ days: number; since: string; counts: Record<string, number> }> {
    return this.request('/api/usage/agents');
  }

  /** Web Push: the hub's VAPID key and this device's subscriptions and prefs (SYR-Z15J6). */
  getPushConfig(): Promise<{ public_key: string; endpoints: string[]; prefs: PushPrefs }> {
    return this.request('/api/push');
  }

  addPushSubscription(sub: PushSubscriptionJSON, prefs?: PushPrefs): Promise<{ ok: boolean }> {
    return this.request('/api/push/subscriptions', { method: 'POST', body: JSON.stringify({ ...sub, prefs }) });
  }

  removePushSubscription(endpoint: string): Promise<{ ok: boolean }> {
    return this.request('/api/push/subscriptions', { method: 'DELETE', body: JSON.stringify({ endpoint }) });
  }

  setPushPrefs(prefs: PushPrefs): Promise<{ ok: boolean; prefs: PushPrefs }> {
    return this.request('/api/push/prefs', { method: 'PUT', body: JSON.stringify(prefs) });
  }

  sendTestPush(): Promise<{ sent: number; subscriptions: number }> {
    return this.request('/api/push/test', { method: 'POST', body: '{}' });
  }

  /** Placement log entries for a subject ("task:<id>"), newest first. */
  getPlacementLog(subject: string, limit = 1): Promise<{ entries: PlacementLogEntry[] }> {
    return this.request(`/api/placement/log?subject=${encodeURIComponent(subject)}&limit=${limit}`);
  }

  /** A machine's policy (empty when none). */
  getWorkerPolicy(id: string): Promise<{ policy: MachinePolicy }> {
    return this.request(`/api/workers/${encodeURIComponent(id)}/policy`);
  }

  /** Replaces a machine's policy (an empty one clears it). */
  setWorkerPolicy(id: string, policy: MachinePolicy): Promise<{ ok: boolean; policy: MachinePolicy }> {
    return this.request(`/api/workers/${encodeURIComponent(id)}/policy`, { method: 'PUT', body: JSON.stringify(policy) });
  }

  /** The machine's meters as they would be under a draft policy (the policy editor's preview). */
  previewWorkerMeters(id: string, policy: MachinePolicy): Promise<MachineMeters> {
    return this.request(`/api/workers/${encodeURIComponent(id)}/meters/preview`, {
      method: 'POST',
      body: JSON.stringify(policy),
    });
  }

  /** Updates a machine's Syre Share dial and Boost-when-away settings live (SYR-6KKCC). */
  patchWorkerShare(
    id: string,
    patch: { share_pct?: number; boost_when_away?: boolean; away_share_pct?: number; away_after_s?: number },
  ): Promise<{ ok: boolean; policy: MachinePolicy; share: ShareResolution }> {
    return this.request(`/api/workers/${encodeURIComponent(id)}/share`, { method: 'PATCH', body: JSON.stringify(patch) });
  }

  /** Returns the fleet-wide aggregated capacity pool (SYR-R3J1R). */
  getFleetCapacity(): Promise<FleetCapacity> {
    return this.request('/api/fleet/capacity');
  }

  // --- Operator labels, machine groups, Orchestrator chat scope (SYR-FJA2T) ---

  addMachineLabel(workerId: string, label: string): Promise<{ worker_id: string; labels: string[] }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/labels`, { method: 'POST', body: JSON.stringify({ label }) });
  }

  removeMachineLabel(workerId: string, label: string): Promise<{ worker_id: string; labels: string[] }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/labels/${encodeURIComponent(label)}`, { method: 'DELETE' });
  }

  /** Creates a group, or with id renames it and replaces its machines. */
  saveMachineGroup(group: { id?: string; name: string; worker_ids: string[] }): Promise<MachineGroup> {
    const body = JSON.stringify({ name: group.name, worker_ids: group.worker_ids });
    return group.id
      ? this.request(`/api/machine-groups/${encodeURIComponent(group.id)}`, { method: 'PUT', body })
      : this.request('/api/machine-groups', { method: 'POST', body });
  }

  deleteMachineGroup(id: string): Promise<{ ok: boolean }> {
    return this.request(`/api/machine-groups/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  getChatScope(chatId: string): Promise<ChatScopeView> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/scope`);
  }

  /** People with a known display name (SYR-98VFV). */
  getPeople(): Promise<{ people: Person[]; owner?: string }> {
    return this.request('/api/people');
  }

  /** Sets (or with '' clears) the signed-in user's own display name. */
  setMyName(displayName: string): Promise<Person> {
    return this.request('/api/people/me', { method: 'PUT', body: JSON.stringify({ display_name: displayName }) });
  }

  /** Folders the machines' home surveys found, ranked (SYR-W3SVZ). */
  getWorkspaceFolders(): Promise<WorkspaceFolders> {
    return this.request('/api/workspace-folders');
  }

  getChatWorkFolder(chatId: string): Promise<{ chat_id: string; folder: string; effective: string }> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/work-folder`);
  }

  /** An Orchestrator chat's own workspace folder ('' = the fleet default). */
  setChatWorkFolder(chatId: string, folder: string): Promise<{ chat_id: string; folder: string; effective: string }> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/work-folder`, { method: 'PUT', body: JSON.stringify({ folder }) });
  }

  /** An issue's Run on: where its work may be placed (SYR-0M4QQ). */
  getIssueScope(issueId: string): Promise<{ issue_id: string; scope: MachineTarget; label: string; machine_ids: string[] }> {
    return this.request(`/api/issues/${encodeURIComponent(issueId)}/scope`);
  }

  setIssueScope(issueId: string, scope: MachineTarget): Promise<{ issue_id: string; scope: MachineTarget; label: string; machine_ids: string[] }> {
    return this.request(`/api/issues/${encodeURIComponent(issueId)}/scope`, { method: 'PUT', body: JSON.stringify(scope) });
  }

  /** Where an Orchestrator chat may send work; applies to its next dispatch. */
  setChatScope(chatId: string, scope: MachineTarget): Promise<ChatScopeView> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/scope`, { method: 'PUT', body: JSON.stringify(scope) });
  }

  /** Settings → Policy report: how often rules blocked work and the overrides that followed. */
  getPolicyReport(days = 7): Promise<PolicyReport> {
    return this.request(`/api/policy/report?days=${days}`);
  }

  /** Starts a full compaction pass in the background (Compact now). */
  compactNow(): Promise<{ compaction: CompactionRun }> {
    return this.request('/api/storage/compact', { method: 'POST' });
  }

  getCompaction(): Promise<{ compaction: CompactionRun }> {
    return this.request('/api/storage/compact');
  }

  /** Puts a task or chat in (or takes it out of) the Expedite lane. */
  setExpedite(kind: 'task' | 'chat', id: string, expedite: boolean): Promise<{ review: Review }> {
    return this.request(`/api/${kind === 'task' ? 'tasks' : 'chats'}/${encodeURIComponent(id)}/expedite`, {
      method: 'PUT',
      body: JSON.stringify({ expedite }),
    });
  }

  /**
   * Fleet shell cleanup: kill shells of a task or chat (syred terminates each one's
   * process tree), or ask its agent to stop them. No shells listed: all of them.
   */
  shellAction(
    kind: 'task' | 'chat',
    id: string,
    action: 'kill' | 'ask',
    shells: Array<{ pid: number; started_at: string }> = [],
  ): Promise<{ ok: boolean; shells: number; delivery?: 'now' | 'after_turn' }> {
    return this.request(`/api/${kind === 'task' ? 'tasks' : 'chats'}/${encodeURIComponent(id)}/shells/${action}`, {
      method: 'POST',
      body: JSON.stringify(shells.length ? { shells } : {}),
    });
  }

  /** Keep running: snoozes the "shells left running" reminder of a task or chat. */
  keepShells(kind: 'task' | 'chat', id: string): Promise<{ ok: boolean }> {
    return this.request(`/api/${kind === 'task' ? 'tasks' : 'chats'}/${encodeURIComponent(id)}/shells/keep`, { method: 'POST', body: '{}' });
  }

  /** Open "shells left running" reminders (SYR-DCEZV). */
  listShellReminders(): Promise<{ reminders: ShellReminder[] }> {
    return this.request('/api/shells/reminders');
  }

  /** What Syre does about shells left running: global mode, idle period, per-project modes. */
  getShellPolicy(): Promise<ShellPolicySettings> {
    return this.request('/api/settings/shells');
  }

  setShellPolicy(p: ShellPolicySettings): Promise<ShellPolicySettings> {
    return this.request('/api/settings/shells', { method: 'PUT', body: JSON.stringify(p) });
  }

  /** The task's acceptance criteria: its ka issue's items, else its prompt's bullets. */
  getTaskAcceptance(taskId: string): Promise<Acceptance> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/acceptance`);
  }

  /** What Approve will do for this task (mode, merge style, PR/fork info, approve label). */
  getTaskDelivery(taskId: string): Promise<DeliveryPlan> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/delivery`);
  }

  steerTask(taskId: string, inputText: string, appendNewline = true): Promise<{ ok: boolean }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/steer`, {
      method: 'POST',
      body: JSON.stringify({ input_text: inputText, append_newline: appendNewline }),
    });
  }

  /** Fleet-wide host wake lock wish plus each worker's state. */
  getWakeLock(): Promise<WakeLockStatus> {
    return this.request<WakeLockStatus>('/api/wakelock');
  }

  /** Applies a host wake lock to every host (and hosts that connect later). */
  setFleetWakeLock(enabled: boolean, reason?: string): Promise<{ ok: boolean; sent_to: string[]; status: WakeLockStatus }> {
    return this.request('/api/wakelock', {
      method: 'POST',
      body: JSON.stringify({ enabled, reason }),
    });
  }

  /** Applies a host wake lock to one host, overriding the fleet-wide wish. */
  setWorkerWakeLock(workerId: string, enabled: boolean, reason?: string): Promise<{ ok: boolean; sent: boolean }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/wakelock`, {
      method: 'POST',
      body: JSON.stringify({ enabled, reason }),
    });
  }

  /**
   * Reports the Take Control (Interactive) toggle so the hub can audit who took or
   * released interactive control of a task.
   */
  setTaskControl(taskId: string, enabled: boolean): Promise<{ ok: boolean; hold_id?: string }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/control`, {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    });
  }

  /**
   * Audit + hold signal: record that the user took interactive control of or
   * handed back a managed agent chat (SYR-2HEVD).
   */
  setChatControl(chatId: string, enabled: boolean): Promise<{ ok: boolean; hold_id?: string }> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/control`, {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    });
  }

  /** Fleet-wide operator audit log, newest first. */
  listAudit(q: AuditQuery = {}): Promise<AuditListResponse> {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(q)) {
      if (v !== undefined && v !== null && v !== '' && v !== 0) params.set(k, String(v));
    }
    const qs = params.toString();
    return this.request<AuditListResponse>(`/api/audit${qs ? `?${qs}` : ''}`);
  }

  /** An observed session's transcript, read on its machine (cached on the hub briefly). */
  getObservedTranscript(taskId: string): Promise<ObservedTranscriptResponse> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/transcript`);
  }

  /** One node's detail, read on its machine: a shell's output, an agent's transcript. */
  nodeDetail(kind: 'task' | 'chat', sessionId: string, nodeId: string): Promise<NodeDetail> {
    const scope = kind === 'chat' ? 'chats' : 'tasks';
    return this.request(`/api/${scope}/${encodeURIComponent(sessionId)}/nodes/${encodeURIComponent(nodeId)}`);
  }

  /** A range of a terminal's scrollback read on its machine, or the lines matching q. */
  terminalScrollback(
    taskId: string,
    q: { line?: number; count?: number; endLine?: number; q?: string },
  ): Promise<TerminalScrollback> {
    const params = new URLSearchParams();
    if (q.line !== undefined) params.set('line', String(Math.max(0, Math.floor(q.line))));
    if (q.count !== undefined) params.set('count', String(q.count));
    if (q.endLine !== undefined) params.set('end_line', String(Math.max(0, Math.floor(q.endLine))));
    if (q.q) params.set('q', q.q);
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/scrollback?${params}`);
  }

  /** Ends a user's terminal as closing its window would (its shell and job are hung up). */
  closeTerminal(taskId: string): Promise<{ ok: boolean }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/close`, { method: 'POST' });
  }

  cancelTask(taskId: string): Promise<{ ok: boolean }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/cancel`, {
      method: 'POST',
    });
  }

  // --- Human control (PRD §5.8a) ---

  suspendTask(taskId: string): Promise<TaskActionResult> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/suspend`, { method: 'POST' });
  }

  resumeTask(taskId: string): Promise<TaskActionResult> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/resume`, { method: 'POST' });
  }

  /** Cancels the task and records why, so the orchestrator does not simply retry it. */
  vetoTask(taskId: string, reason: VetoReason, note?: string): Promise<TaskActionResult> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/veto`, {
      method: 'POST',
      body: JSON.stringify({ reason, note: note || undefined }),
    });
  }

  suspendChat(chatId: string): Promise<ChatActionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/suspend`, { method: 'POST' });
  }

  resumeChat(chatId: string): Promise<ChatActionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/resume`, { method: 'POST' });
  }

  stopChatTurn(chatId: string): Promise<ChatActionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/stop`, { method: 'POST' });
  }

  /**
   * Ends the chat's session (a grace makes the stop end it, not just its turn): any turn
   * is stopped within graceS, and a session on an issue ends and moves the issue on.
   */
  endChatSession(chatId: string, graceS: number): Promise<ChatActionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/stop`, {
      method: 'POST',
      body: JSON.stringify({ grace_s: graceS }),
    });
  }

  vetoChat(chatId: string, reason: VetoReason, note?: string): Promise<ChatActionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/veto`, {
      method: 'POST',
      body: JSON.stringify({ reason, note: note || undefined }),
    });
  }

  async adoptObservedTask(taskId: string, mode: AdoptMode = 'auto'): Promise<AdoptObservedResult> {
    const res = await this.send(
      `/api/tasks/${encodeURIComponent(taskId)}/adopt`,
      { method: 'POST', body: JSON.stringify({ mode }) },
      { acceptStatuses: [409] },
    );
    return (await res.json()) as AdoptObservedResult;
  }

  cancelPendingAdopt(taskId: string): Promise<{ ok: boolean; task_id: string; canceled: boolean }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/adopt`, { method: 'DELETE' });
  }

  listPendingAdopts(): Promise<{ task_ids: string[] }> {
    return this.request('/api/observed/adopts');
  }

  async releaseChat(chatId: string, force = false): Promise<ReleaseChatResult> {
    const res = await this.send(
      `/api/chats/${encodeURIComponent(chatId)}/release`,
      { method: 'POST', body: JSON.stringify({ force }) },
      { acceptStatuses: [409] },
    );
    return (await res.json()) as ReleaseChatResult;
  }

  chatReleaseHint(chatId: string): Promise<ReleaseChatResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/release-hint`);
  }

  async readoptChat(chatId: string, mode: Exclude<AdoptMode, 'when_idle'> = 'auto'): Promise<AdoptObservedResult> {
    const res = await this.send(
      `/api/chats/${encodeURIComponent(chatId)}/readopt`,
      { method: 'POST', body: JSON.stringify({ mode }) },
      { acceptStatuses: [409] },
    );
    return (await res.json()) as AdoptObservedResult;
  }

  setWorkerDrained(workerId: string, drained: boolean): Promise<WorkerControlResult> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/drain`, {
      method: 'POST',
      body: JSON.stringify({ drained }),
    });
  }

  listDirectives(query?: { target?: string; kind?: string; active?: boolean }): Promise<{ directives: PolicyDirective[] }> {
    const q = new URLSearchParams();
    if (query?.target) q.set('target', query.target);
    if (query?.kind) q.set('kind', query.kind);
    if (query?.active === false) q.set('active', '0');
    const qs = q.toString();
    const suffix = qs ? `?${qs}` : '';
    return this.request(`/api/directives${suffix}`);
  }

  createDirective(body: CreateDirectiveRequest): Promise<PolicyDirective> {
    return this.request<PolicyDirective>('/api/directives', { method: 'POST', body: JSON.stringify(body) });
  }

  endDirective(id: string): Promise<PolicyDirective> {
    return this.request<PolicyDirective>(`/api/directives/${encodeURIComponent(id)}/end`, { method: 'POST' });
  }

  listPolicyProposals(query?: { status?: string }): Promise<{ proposals: PolicyProposal[] }> {
    const q = new URLSearchParams();
    if (query?.status) q.set('status', query.status);
    const qs = q.toString();
    return this.request(`/api/policy-proposals${qs ? `?${qs}` : ''}`);
  }

  approvePolicyProposal(id: string): Promise<PolicyDirective> {
    return this.request<PolicyDirective>(`/api/policy-proposals/${encodeURIComponent(id)}/approve`, { method: 'POST' });
  }

  denyPolicyProposal(id: string): Promise<PolicyProposal> {
    return this.request<PolicyProposal>(`/api/policy-proposals/${encodeURIComponent(id)}/deny`, { method: 'POST' });
  }

  /** Bulk machine control: suspend-all, resume-all or stop-all (optional grace_s). */
  workerBulk(
    workerId: string,
    action: 'suspend-all' | 'resume-all' | 'stop-all',
    graceS?: number,
  ): Promise<WorkerControlResult> {
    const init: RequestInit = { method: 'POST' };
    if (action === 'stop-all' && graceS !== undefined) {
      init.body = JSON.stringify({ grace_s: graceS });
    }
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/${action}`, init);
  }

  /** Per-machine load history over a range, downsampled to `points` buckets (oldest first). */
  getLoadHistory(range: string, points = 48): Promise<LoadHistory> {
    return this.request<LoadHistory>(`/api/fleet/load?range=${encodeURIComponent(range)}&points=${points}`);
  }

  getFleetPause(): Promise<FleetPause> {
    return this.request('/api/fleet/pause');
  }

  pauseFleet(): Promise<FleetPauseResult> {
    return this.request('/api/fleet/pause', { method: 'POST' });
  }

  stopFleet(graceS = 10): Promise<FleetPauseResult> {
    return this.request('/api/fleet/stop', {
      method: 'POST',
      body: JSON.stringify({ grace_s: graceS }),
    });
  }

  resumeFleet(): Promise<FleetPauseResult> {
    return this.request('/api/fleet/resume', { method: 'POST' });
  }

  getAutopilot(): Promise<AutopilotState> {
    return this.request<AutopilotState>('/api/autopilot');
  }

  getProjectAutopilot(projectId: string): Promise<AutopilotProjectState> {
    return this.request<AutopilotProjectState>(`/api/projects/${encodeURIComponent(projectId)}/autopilot`);
  }

  setProjectAutopilot(projectId: string, play: boolean): Promise<AutopilotProjectState> {
    return this.request<AutopilotProjectState>(`/api/projects/${encodeURIComponent(projectId)}/autopilot`, {
      method: 'POST',
      body: JSON.stringify({ play }),
    });
  }

  getAutopilotPolicy(projectId?: string): Promise<AutopilotPolicyBundle> {
    const qs = projectId ? `?project_id=${encodeURIComponent(projectId)}` : '';
    return this.request<AutopilotPolicyBundle>(`/api/autopilot/policy${qs}`);
  }

  putAutopilotPolicy(update: AutopilotPolicyUpdate, projectId?: string): Promise<AutopilotPolicyBundle> {
    const qs = projectId ? `?project_id=${encodeURIComponent(projectId)}` : '';
    return this.request<AutopilotPolicyBundle>(`/api/autopilot/policy${qs}`, {
      method: 'PUT',
      body: JSON.stringify(update),
    });
  }

  listHolds(q: { active?: boolean; worker_id?: string } = {}): Promise<{ holds: Hold[] }> {
    const params = new URLSearchParams();
    if (q.active) params.set('active', '1');
    if (q.worker_id) params.set('worker_id', q.worker_id);
    const qs = params.toString();
    return this.request(`/api/holds${qs ? `?${qs}` : ''}`);
  }

  /** Places a hold the user asked for: a session (task or chat), a whole machine, or a queued issue. */
  createHold(target: { task_id?: string; chat_id?: string; worker_id?: string; issue_id?: string; note?: string }): Promise<Hold> {
    return this.request('/api/holds', { method: 'POST', body: JSON.stringify(target) });
  }

  releaseHold(holdId: string, note?: string): Promise<Hold> {
    return this.request(`/api/holds/${encodeURIComponent(holdId)}/release`, {
      method: 'POST',
      body: JSON.stringify({ note: note || undefined }),
    });
  }

  listRequests(q: { status?: string; worker_id?: string } = {}): Promise<{ requests: UserRequest[] }> {
    const params = new URLSearchParams();
    if (q.status) params.set('status', q.status);
    if (q.worker_id) params.set('worker_id', q.worker_id);
    const qs = params.toString();
    return this.request(`/api/requests${qs ? `?${qs}` : ''}`);
  }

  resolveRequest(requestId: string, status: 'done' | 'declined', note?: string): Promise<UserRequest> {
    return this.request(`/api/requests/${encodeURIComponent(requestId)}/resolve`, {
      method: 'POST',
      body: JSON.stringify({ status, note: note || undefined }),
    });
  }

  listOverrides(q: { status?: string } = {}): Promise<{ overrides: OverrideRequest[] }> {
    const qs = q.status ? `?status=${encodeURIComponent(q.status)}` : '';
    return this.request(`/api/overrides${qs}`);
  }

  decideOverride(id: string, decision: 'approve' | 'deny', note?: string): Promise<OverrideRequest> {
    return this.request(`/api/overrides/${encodeURIComponent(id)}/${decision}`, {
      method: 'POST',
      body: JSON.stringify({ note: note || undefined }),
    });
  }

  listVetoes(q: { open?: boolean } = {}): Promise<{ vetoes: Veto[]; ack_minutes?: number }> {
    return this.request(`/api/vetoes${q.open ? '?open=1' : ''}`);
  }

  dismissVeto(id: string): Promise<Veto> {
    return this.request(`/api/vetoes/${encodeURIComponent(id)}/dismiss`, { method: 'POST' });
  }

  // --- Questions (PRD §5.8b) ---

  /** The fleet-wide question queue (pending, sorted by blocking impact); `all` adds recent closed ones. */
  listQuestions(q: { all?: boolean; chat_id?: string } = {}): Promise<{ questions: QuestionView[] }> {
    const params = new URLSearchParams();
    if (q.all) params.set('status', 'all');
    if (q.chat_id) params.set('chat_id', q.chat_id);
    const qs = params.toString();
    return this.request(`/api/questions${qs ? `?${qs}` : ''}`);
  }

  /** Auto-decided and delegated questions for the Decisions / Autopilot Audit Log. */
  listQuestionDecisions(q: { days?: number; chat_id?: string } = {}): Promise<{ questions: QuestionView[] }> {
    const params = new URLSearchParams();
    if (q.days) params.set('days', String(q.days));
    if (q.chat_id) params.set('chat_id', q.chat_id);
    const qs = params.toString();
    return this.request(`/api/questions/decisions${qs ? `?${qs}` : ''}`);
  }

  getQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}`);
  }

  answerQuestion(id: string, body: QuestionAnswerRequest): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/answer`, { method: 'POST', body: JSON.stringify(body) });
  }

  revertQuestion(id: string, body: QuestionAnswerRequest): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/revert`, { method: 'POST', body: JSON.stringify(body) });
  }

  /** "Discuss in a side chat": a message in the question's side conversation. */
  askAboutQuestion(id: string, text: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/ask`, { method: 'POST', body: JSON.stringify({ text }) });
  }

  /** Recent user and assistant turns preceding the question's closing message. */
  getQuestionTurns(id: string, limit?: number): Promise<QuestionContextTurns> {
    const qs = limit ? `?limit=${encodeURIComponent(String(limit))}` : '';
    return this.request(`/api/questions/${encodeURIComponent(id)}/turns${qs}`);
  }

  delegateQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/delegate`, { method: 'POST', body: '{}' });
  }

  acceptQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/accept`, { method: 'POST', body: '{}' });
  }

  holdQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/hold`, { method: 'POST', body: '{}' });
  }

  resumeQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/resume`, { method: 'POST', body: '{}' });
  }

  snoozeQuestion(id: string, minutes: number): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/snooze`, { method: 'POST', body: JSON.stringify({ minutes }) });
  }

  dismissQuestion(id: string): Promise<QuestionView> {
    return this.request(`/api/questions/${encodeURIComponent(id)}/dismiss`, { method: 'POST', body: '{}' });
  }

  async adoptReplyQuestion(id: string, req: QuestionAdoptReplyRequest): Promise<QuestionAdoptReplyResult> {
    const res = await this.send(
      `/api/questions/${encodeURIComponent(id)}/adopt-reply`,
      { method: 'POST', body: JSON.stringify(req) },
      { acceptStatuses: [409] },
    );
    return (await res.json()) as QuestionAdoptReplyResult;
  }

  questionMetrics(days = 7): Promise<QuestionMetrics> {
    return this.request(`/api/questions/metrics?days=${days}`);
  }

  getQuestionSettings(): Promise<QuestionSettings> {
    return this.request('/api/questions/settings');
  }

  putQuestionSettings(s: QuestionSettingsUpdate): Promise<QuestionSettings> {
    return this.request('/api/questions/settings', { method: 'PUT', body: JSON.stringify(s) });
  }

  /** Fleet timeline (attributed events), newest first. */
  listFleetEvents(q: FleetEventQuery = {}): Promise<FleetEventsResponse> {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(q)) {
      if (v === undefined || v === null || v === '' || v === 0 || v === false) continue;
      params.set(k, v === true ? '1' : String(v));
    }
    const qs = params.toString();
    return this.request<FleetEventsResponse>(`/api/events${qs ? `?${qs}` : ''}`);
  }

  getTaskEvents(taskId: string, afterId = 0): Promise<{ events: TaskEvent[] }> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/events?after_id=${afterId}`);
  }

  listChatSessions(): Promise<{ sessions: ChatSession[] }> {
    return this.request('/api/chats');
  }

  createChatSession(title = 'Orchestrator Session'): Promise<ChatSession> {
    return this.request('/api/chats', {
      method: 'POST',
      body: JSON.stringify({ title }),
    });
  }

  listChatMessages(sessionId: string): Promise<{ messages: ChatMessage[] }> {
    return this.request(`/api/chats/${encodeURIComponent(sessionId)}/messages`);
  }

  renameChatSession(sessionId: string, title: string): Promise<ChatSession> {
    return this.request(`/api/chats/${encodeURIComponent(sessionId)}`, {
      method: 'PATCH',
      body: JSON.stringify({ title }),
    });
  }

  deleteChatSession(sessionId: string): Promise<{ ok: boolean; id: string }> {
    return this.request(`/api/chats/${encodeURIComponent(sessionId)}`, {
      method: 'DELETE',
    });
  }

  // --- Agent chat (subscription agents) -------------------------------------------

  /** Creates an agent chat on a worker's agent account. */
  createAgentChat(req: AgentChatCreateRequest): Promise<ChatSession> {
    return this.request(CHAT_PROTOCOL.restCreate, {
      method: 'POST',
      body: JSON.stringify({ backend: 'agent', ...req }),
    });
  }

  /** One page of a chat's events (after_seq, before_seq or offset), with where it sits. */
  pageAgentChatEvents(chatId: string, q: ChatEventsQuery): Promise<ChatEventsPage> {
    return this.request<ChatEventsPage>(CHAT_PROTOCOL.restEventsPage(chatId, q));
  }

  /** Searches a chat's whole stored history for a substring (SYR-FHWRV). */
  async searchAgentChatEvents(chatId: string, q: string, includeTools = false): Promise<ChatEventSearchResult> {
    const res = await this.request<Partial<ChatEventSearchResult>>(CHAT_PROTOCOL.restEventsSearch(chatId, q, includeTools));
    const matches = res.matches ?? [];
    return { matches, total: res.total ?? matches.length, truncated: res.truncated };
  }

  patchAgentChat(chatId: string, patch: AgentChatPatch): Promise<ChatSession> {
    return this.request(CHAT_PROTOCOL.restChat(chatId), {
      method: 'PATCH',
      body: JSON.stringify(patch),
    });
  }

  /** Every subscription, one entry each (worker_id is its keeper). */
  listAgentAccounts(): Promise<{ accounts: FleetAccount[] }> {
    return this.request(CHAT_PROTOCOL.restAccounts);
  }

  /**
   * Asks keepers to re-probe their subscriptions (optionally one account). usage reads a
   * setup-token Claude account's 5-hour and weekly windows too: "auto" only when it has not
   * reported for 30 minutes, "now" always (SYR-SC0PQ).
   */
  refreshAgentAccounts(req: { account_id?: string; usage?: 'auto' | 'now' } = {}): Promise<unknown> {
    return this.request(CHAT_PROTOCOL.restAccountsRefresh, {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  /** Stores a Grok account's xAI management key on the hub (write-only; SYR-WKC7A). */
  putXaiManagementKey(accountId: string, teamId: string, managementKey: string): Promise<unknown> {
    return this.request('/api/agents/accounts/xai-management-key', {
      method: 'PUT',
      body: JSON.stringify({ account_id: accountId, team_id: teamId, management_key: managementKey }),
    });
  }

  deleteXaiManagementKey(accountId: string): Promise<unknown> {
    const q = `account_id=${encodeURIComponent(accountId)}`;
    return this.request(`/api/agents/accounts/xai-management-key?${q}`, { method: 'DELETE' });
  }

  async uploadAttachment(
    file: File,
    opts?: { workerId?: string; sessionId?: string },
  ): Promise<{ ok: boolean; worker_id: string; remote_path: string; filename: string; size: number; is_image?: boolean; media_type?: string }> {
    const fd = new FormData();
    fd.append('file', file, file.name);
    if (opts?.workerId) fd.append('worker_id', opts.workerId);
    if (opts?.sessionId) fd.append('session_id', opts.sessionId);

    // No explicit Content-Type: the browser sets multipart/form-data with the boundary.
    const res = await this.send('/api/attachments', { method: 'POST', body: fd }, { json: false });
    return (await res.json()) as { ok: boolean; worker_id: string; remote_path: string; filename: string; size: number; is_image?: boolean; media_type?: string };
  }

  getSettings(): Promise<AppSettings> {
    return this.request('/api/settings');
  }

  updateSettings(payload: Partial<AppSettings> & { llm_api_key?: string; clear_api_key?: boolean }): Promise<AppSettings> {
    return this.request('/api/settings', {
      method: 'PUT',
      body: JSON.stringify(payload),
    });
  }

  inspectGit(params: { taskId?: string; spaceId?: string; workerId?: string; workdir?: string }): Promise<GitInspectResult> {
    const sp = new URLSearchParams();
    if (params.taskId) sp.set('task_id', params.taskId);
    if (params.spaceId) sp.set('space_id', params.spaceId);
    if (params.workerId) sp.set('worker_id', params.workerId);
    if (params.workdir) sp.set('workdir', params.workdir);
    return this.request(`/api/git/inspect?${sp.toString()}`);
  }

  commitGit(req: {
    task_id?: string;
    space_id?: string;
    worker_id?: string;
    workdir?: string;
    message: string;
    stage_all?: boolean;
  }): Promise<GitCommitResult> {
    return this.request('/api/git/commit', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  cleanupCheckout(req: { task_id?: string; worker_id?: string; workdir?: string }): Promise<{ ok: boolean; error?: string }> {
    return this.request('/api/git/checkout/cleanup', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  deleteWorker(workerId: string): Promise<{ ok: boolean; id: string }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}`, {
      method: 'DELETE',
    });
  }

  listRemoteFS(params: { workerId?: string; path: string; prefix?: string; dirsOnly?: boolean }): Promise<FSListResult> {
    const sp = new URLSearchParams();
    if (params.workerId) sp.set('worker_id', params.workerId);
    sp.set('path', params.path || '~');
    if (params.prefix) sp.set('prefix', params.prefix);
    if (params.dirsOnly === false) sp.set('dirs_only', 'false');
    return this.request(`/api/fs/list?${sp.toString()}`);
  }

  /** The repo roots, home and cwd a session's paths are shown from (SYR-AGZBX). */
  getPathRoots(src: TranscriptSource): Promise<PathRoots> {
    return this.request(`/api/${src.scope}/${encodeURIComponent(src.id)}/path-roots`);
  }

  /** A tool call's full input and file snapshots, when the hub holds them (SYR-3K9GB). */
  getToolCallDetail(src: TranscriptSource, callId: string): Promise<ToolCallDetail> {
    return this.request(`/api/${src.scope}/${encodeURIComponent(src.id)}/tool-calls/${encodeURIComponent(callId)}/detail`);
  }

  /** A file as it is now, from inside the session's folder (SYR-4BX4X). */
  getCurrentFile(src: TranscriptSource, path: string): Promise<CurrentFile> {
    return this.request(`/api/${src.scope}/${encodeURIComponent(src.id)}/file?path=${encodeURIComponent(path)}`);
  }

  /** Saves a chat session as Markdown to ~/.syre/sessions on the hub (SYR-3HRV2). */
  saveChat(chatId: string): Promise<SaveSessionResult> {
    return this.request(`/api/chats/${encodeURIComponent(chatId)}/save`, { method: 'POST' });
  }

  /** Saves a terminal (or observed chat) task to ~/.syre/sessions on the hub (SYR-3HRV2). */
  saveTask(taskId: string): Promise<SaveSessionResult> {
    return this.request(`/api/tasks/${encodeURIComponent(taskId)}/save`, { method: 'POST' });
  }

  /** Reads a saved session file from ~/.syre/sessions on the hub for the code viewer (SYR-3HRV2). */
  getSavedSessionFile(filename: string): Promise<CurrentFile> {
    return this.request(`/api/saved-sessions/${encodeURIComponent(filename)}`);
  }

  /**
   * Whether the hub opens a session's files (or a saved session) in an editor for this
   * browser, and which machine holds them (SYR-KQNW8, SYR-6AWRA). `base` is
   * /api/{chats,tasks}/{id} or /api/saved-sessions/{name}.
   */
  getEditorAvailable(base: string): Promise<EditorAvailability> {
    return this.request<EditorAvailability>(`${base}/open-in-editor`);
  }

  /** Opens a file of the session (or the saved session) in the user's editor on the hub's machine. */
  openInEditor(base: string, path: string, line?: number): Promise<EditorOpenResult> {
    return this.request(`${base}/open-in-editor`, { method: 'POST', body: JSON.stringify({ path, line: line ?? 0 }) });
  }

  /** Settings → Editor (SYR-1KFC1). */
  getEditorSettings(): Promise<EditorSettings> {
    return this.request('/api/settings/editor');
  }

  setEditorSettings(app: string, command?: string): Promise<EditorSettings> {
    return this.request('/api/settings/editor', { method: 'PUT', body: JSON.stringify(command === undefined ? { app } : { app, command }) });
  }

  /** A machine's SSH host for remote opens ("" = its default; SYR-X4DDA). */
  setMachineSSHHost(workerId: string, sshHost: string): Promise<EditorSettings> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/ssh-host`, { method: 'PUT', body: JSON.stringify({ ssh_host: sshHost }) });
  }

  /** Whether the hub reaches the machine over SSH now. */
  testMachineSSH(workerId: string): Promise<{ ok: boolean; host: string; error?: string }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/ssh-test`, { method: 'POST' });
  }

  /** First-run state and the hub's own machine (syred found / running). */
  getSetup(): Promise<SetupStatus> {
    return this.request('/api/setup');
  }

  /** Records that first-run setup is done, so Add Machine stops opening on load. */
  dismissSetup(): Promise<{ ok: boolean }> {
    return this.request('/api/setup/dismiss', { method: 'POST' });
  }

  /** Adds the hub's machine: attaches a running syred or starts one. */
  addLocalWorker(): Promise<AddLocalWorkerResult> {
    return this.request('/api/workers/local', { method: 'POST' });
  }

  /** Creates a short-lived join code for `syred join` (Add machine → Manual). */
  createJoinCode(): Promise<JoinCode> {
    return this.request('/api/machines/join-codes', { method: 'POST' });
  }

  getJoinCode(id: string): Promise<JoinCodeStatus> {
    return this.request(`/api/machines/join-codes/${encodeURIComponent(id)}`);
  }

  /** Asks the machine for its listening ports now (falls back to the last list it sent). */
  getWorkerPorts(workerId: string): Promise<WorkerPorts> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/ports`);
  }

  getMachineCredential(workerId: string): Promise<MachineCredentialInfo> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/credential`);
  }

  /** Revokes a machine's credential; the hub disconnects it at once. */
  revokeMachineCredential(workerId: string): Promise<{ ok: boolean; revoked: number }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/credential/revoke`, { method: 'POST' });
  }

  /** Revokes the credentials of machines that joined by hand (they need new join codes). */
  rotateMachineCredentials(machine?: string): Promise<RotationResponse> {
    return this.request('/api/machines/credentials/rotate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(machine ? { machine } : {}),
    });
  }

  /** Why the machine's syred is not running; fresh asks again rather than reusing the hub's last answer. */
  getWorkerDaemon(workerId: string, fresh = false): Promise<MachineDaemonStatus> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/daemon${fresh ? '?fresh=1' : ''}`);
  }

  /** Retries starting a hub-managed machine's syred. */
  /** Asks a machine to install an agent's CLI (Add Agent); progress comes as agent_install.status. */
  installAgent(workerId: string, agent: string): Promise<{ state: string }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/agents/${encodeURIComponent(agent)}/install`, {
      method: 'POST',
    });
  }

  startWorker(workerId: string): Promise<{ worker_id: string; state: string }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/start`, { method: 'POST' });
  }

  listSSHHosts(): Promise<{ hosts: SSHHost[] }> {
    return this.request('/api/ssh/hosts');
  }

  /**
   * Bootstraps syred on an SSH target. Progress is streamed as server-sent events
   * (`stage` frames, then a terminal `done` frame carrying the result); every frame is
   * passed to `opts.onEvent`, so new interactive steps (e.g. host-key confirmation) can
   * be handled by the caller without changing this method. Abort via `opts.signal`.
   */
  async bootstrapSSH(req: SSHBootstrapRequest, opts: SSHBootstrapOptions = {}): Promise<SSHBootstrapResult> {
    const res = await this.send('/api/ssh/bootstrap', {
      method: 'POST',
      headers: { Accept: 'text/event-stream' },
      body: JSON.stringify(req),
      signal: opts.signal,
    });
    if (!res.body) {
      throw new Error('SSH bootstrap returned no stream');
    }
    let result: SSHBootstrapResult | null = null;
    for await (const ev of readServerSentEvents<SSHBootstrapEvent>(res.body)) {
      opts.onEvent?.(ev);
      if (ev.type === 'done' && 'result' in ev && ev.result) {
        result = ev.result as SSHBootstrapResult;
      }
    }
    if (!result) {
      throw new Error('SSH bootstrap ended without a result');
    }
    return result;
  }

  /** On-demand Tier 2 discovery of WSL distros, VMs, and containers on connected hosts. */
  discoverGuests(opts: { host?: string; refresh?: boolean } = {}): Promise<{ hosts: HostGuestDiscovery[] }> {
    const params = new URLSearchParams();
    if (opts.host) params.set('host', opts.host);
    if (opts.refresh) params.set('refresh', '1');
    const qs = params.toString();
    return this.request(`/api/guests/discover${qs ? `?${qs}` : ''}`);
  }

  /** Bootstraps a host-proxied guest machine (WSL, container, or VM) with SSE stage updates. */
  async bootstrapGuest(
    req: GuestBootstrapRequest,
    opts: { signal?: AbortSignal; onEvent?: (ev: GuestBootstrapEvent) => void } = {},
  ): Promise<GuestBootstrapResult> {
    const res = await this.send('/api/guests/bootstrap', {
      method: 'POST',
      headers: { Accept: 'text/event-stream' },
      body: JSON.stringify(req),
      signal: opts.signal,
    });
    if (!res.body) {
      throw new Error('Guest bootstrap returned no stream');
    }
    let result: GuestBootstrapResult | null = null;
    for await (const ev of readServerSentEvents<GuestBootstrapEvent>(res.body)) {
      opts.onEvent?.(ev);
      if (ev.type === 'done' && 'result' in ev && ev.result) {
        result = ev.result as GuestBootstrapResult;
      }
    }
    if (!result) {
      throw new Error('Guest bootstrap ended without a result');
    }
    return result;
  }

  createSession(req: DispatchTaskRequest): Promise<{
    task_id: string;
    worker_id?: string;
    agent?: string;
    model?: string;
    session_kind?: string;
    status: string;
  }> {
    return this.request('/api/tasks', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  /** Sets (or clears with '') a machine's default terminal shell. */
  setWorkerDefaultShell(workerId: string, defaultShell: string): Promise<{ ok: boolean; default_shell: string; worker: Worker }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/default-shell`, {
      method: 'PUT',
      body: JSON.stringify({ default_shell: defaultShell }),
    });
  }

  /** Enables or disables configuring agent CLIs to use Git Bash on a Windows machine. */
  setWorkerAgentsUseGitBash(
    workerId: string,
    enabled: boolean,
  ): Promise<{ ok: boolean; agents_use_git_bash: boolean; worker: Worker }> {
    return this.request(`/api/workers/${encodeURIComponent(workerId)}/agents-use-git-bash`, {
      method: 'PUT',
      body: JSON.stringify({ agents_use_git_bash: enabled }),
    });
  }

  getSessionDefaults(params?: { workerId?: string; agent?: string; model?: string }): Promise<SessionDefaults> {
    const sp = new URLSearchParams();
    if (params?.workerId) sp.set('worker_id', params.workerId);
    if (params?.agent) sp.set('agent', params.agent);
    if (params?.model) sp.set('model', params.model);
    const qs = sp.toString();
    return this.request(`/api/sessions/defaults${qs ? '?' + qs : ''}`);
  }

  listProjects(): Promise<{ projects: Project[] }> {
    return this.request('/api/projects');
  }

  createProject(req: {
    name: string;
    autonomy?: AutonomyPolicy;
    delivery_mode?: string;
    merge_style?: string;
  }): Promise<Project> {
    return this.request('/api/projects', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  updateProject(
    id: string,
    patch: {
      name?: string;
      autonomy?: AutonomyPolicy;
      delivery_mode?: string;
      merge_style?: string;
      max_concurrent?: number;
      container_image?: string;
      containerfile?: string;
      branch_template?: string;
    },
  ): Promise<Project> {
    return this.request(`/api/projects/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    });
  }

  deleteProject(id: string): Promise<{ ok: boolean; id: string }> {
    return this.request(`/api/projects/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  getProjectDiscovery(): Promise<ProjectDiscoveryResponse> {
    return this.request('/api/projects/discovery');
  }

  applyProjectDiscovery(req: DiscoveryApplyRequest): Promise<DiscoveryApplyResponse> {
    return this.request('/api/projects/discovery/apply', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  ignoreDiscoveredRepo(item: DiscoveryIgnoreItem): Promise<{ ok: boolean; key: string }> {
    return this.request('/api/projects/discovery/ignore', {
      method: 'POST',
      body: JSON.stringify(item),
    });
  }

  unignoreDiscoveredRepo(key: string): Promise<{ ok: boolean; key: string }> {
    return this.request(`/api/projects/discovery/ignore?key=${encodeURIComponent(key)}`, {
      method: 'DELETE',
    });
  }

  classifyProjectDiscovery(proposals?: DiscoveredRepoProposal[]): Promise<ProjectDiscoveryClassifyResponse> {
    return this.request('/api/projects/discovery/classify', {
      method: 'POST',
      body: JSON.stringify(proposals ? { proposals } : {}),
    });
  }

  disambiguateSharedRepo(req: SharedRepoDisambiguateRequest): Promise<SharedRepoDisambiguateResponse> {
    return this.request('/api/projects/discovery/disambiguate', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  listRepos(): Promise<{ repos: Repo[] }> {
    return this.request('/api/repos');
  }

  listProjectRepos(projectId: string): Promise<{ repos: Repo[] }> {
    return this.request(`/api/projects/${encodeURIComponent(projectId)}/repos`);
  }

  createRepo(
    projectId: string,
    req: {
      repo_id?: string;
      remote_url?: string;
      name?: string;
      default_branch?: string;
      pipeline?: string;
      delivery_mode?: string;
      merge_style?: string;
      /** The hub hosts the new repo (no remote_url). */
      hosted?: boolean;
      /** A repository whose branches and tags a new hosted repo starts with. */
      import_url?: string;
    },
  ): Promise<Repo> {
    return this.request(`/api/projects/${encodeURIComponent(projectId)}/repos`, {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  updateRepo(
    projectId: string,
    repoId: string,
    patch: {
      name?: string;
      remote_url?: string;
      default_branch?: string;
      pipeline?: string;
      delivery_mode?: string;
      merge_style?: string;
    },
  ): Promise<Repo> {
    return this.request(`/api/projects/${encodeURIComponent(projectId)}/repos/${encodeURIComponent(repoId)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    });
  }

  deleteRepo(projectId: string, repoId: string): Promise<{ ok: boolean; id: string; deleted?: boolean; repo?: Repo }> {
    return this.request(`/api/projects/${encodeURIComponent(projectId)}/repos/${encodeURIComponent(repoId)}`, {
      method: 'DELETE',
    });
  }

  listIssues(params?: { project_id?: string; parent_id?: string; status?: string; kind?: string }): Promise<{ issues: Issue[]; edges?: IssueEdge[]; digests?: IssueDigestLine[] }> {
    const sp = new URLSearchParams();
    if (params?.project_id) sp.set('project_id', params.project_id);
    if (params?.parent_id) sp.set('parent_id', params.parent_id);
    if (params?.status) sp.set('status', params.status);
    if (params?.kind) sp.set('kind', params.kind);
    const qs = sp.toString();
    return this.request(`/api/issues${qs ? '?' + qs : ''}`);
  }

  getIssue(id: string): Promise<{ issue: Issue; blocked_by: IssueEdge[]; repo_bindings: IssueRepoBinding[]; external_refs?: ExternalRef[]; rollup?: IssueRollup; digest?: RunDigest }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}`);
  }

  createIssue(req: Partial<Issue> & { title: string }): Promise<Issue> {
    return this.request('/api/issues', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  updateIssue(id: string, patch: Partial<Issue>): Promise<Issue> {
    return this.request(`/api/issues/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(patch),
    });
  }

  deleteIssue(id: string): Promise<{ ok: boolean; id: string }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  listIssueComments(id: string): Promise<{ comments: IssueComment[] }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/comments`);
  }

  listIssueAttempts(id: string): Promise<{ attempts: Attempt[] }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/attempts`);
  }

  createIssueComment(id: string, body: string): Promise<IssueComment> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/comments`, {
      method: 'POST',
      body: JSON.stringify({ body }),
    });
  }

  addIssueEdge(id: string, blockedById: string): Promise<IssueEdge> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/edges`, {
      method: 'POST',
      body: JSON.stringify({ blocked_by_id: blockedById }),
    });
  }

  removeIssueEdge(id: string, blockerId: string): Promise<{ ok: boolean }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/edges/${encodeURIComponent(blockerId)}`, { method: 'DELETE' });
  }

  putIssueRepo(id: string, repoId: string, binding?: { base_branch?: string; target_branch?: string }): Promise<IssueRepoBinding> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/repos/${encodeURIComponent(repoId)}`, {
      method: 'PUT',
      body: JSON.stringify(binding ?? {}),
    });
  }

  removeIssueRepo(id: string, repoId: string): Promise<{ ok: boolean }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/repos/${encodeURIComponent(repoId)}`, { method: 'DELETE' });
  }

  getIssuePacket(id: string): Promise<{ packet: unknown; text: string; tokens: number }> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/packet`);
  }

  inspectIssue(
    id: string,
    q: { kind: string; repo?: string; path?: string; max_lines?: number; offset?: number },
  ): Promise<InspectResult> {
    const params = new URLSearchParams();
    params.set('kind', q.kind);
    if (q.repo) params.set('repo', q.repo);
    if (q.path) params.set('path', q.path);
    if (q.max_lines != null) params.set('max_lines', String(q.max_lines));
    if (q.offset != null) params.set('offset', String(q.offset));
    return this.request(`/api/issues/${encodeURIComponent(id)}/inspect?${params.toString()}`);
  }

  requeueIssue(id: string, note?: string): Promise<Issue> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/requeue`, {
      method: 'POST',
      body: JSON.stringify({ note: note ?? '' }),
    });
  }

  cancelIssue(id: string, note?: string): Promise<Issue> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/cancel`, {
      method: 'POST',
      body: JSON.stringify({ note: note ?? '' }),
    });
  }

  steerIssue(id: string, body: IssueSteerRequest): Promise<Issue> {
    return this.request(`/api/issues/${encodeURIComponent(id)}/steer`, {
      method: 'POST',
      body: JSON.stringify(body),
    });
  }

  getQueue(projectId?: string): Promise<{ items: QueueItem[] }> {
    const qs = projectId ? `?project_id=${encodeURIComponent(projectId)}` : '';
    return this.request(`/api/queue${qs}`);
  }

  reorderQueue(body: {
    bump_issue_id?: string;
    clear_issue_id?: string;
    issue_ids?: string[];
    project_id?: string;
  }): Promise<{ ok: boolean; items: QueueItem[] }> {
    return this.request('/api/queue/reorder', {
      method: 'POST',
      body: JSON.stringify(body),
    });
  }

  // --- Forges (SYR-QHGWZ / SYR-CK7S2) ---

  listForges(): Promise<{ forges: ForgeHost[] }> {
    return this.request('/api/forges');
  }

  detectForge(req: { remote_url?: string; host?: string }): Promise<ForgeDetectResult> {
    return this.request('/api/forges/detect', {
      method: 'POST',
      body: JSON.stringify(req),
    });
  }

  putForgeToken(host: string, token: string, kind?: ForgeKind): Promise<ForgeTokenSaveResult> {
    return this.request(`/api/forges/${encodeURIComponent(host)}/token`, {
      method: 'PUT',
      body: JSON.stringify({ token, kind: kind || undefined }),
    });
  }

  deleteForgeToken(host: string): Promise<{ ok: boolean; host: string }> {
    return this.request(`/api/forges/${encodeURIComponent(host)}/token`, {
      method: 'DELETE',
    });
  }

  startForgeDevice(host: string, kind?: ForgeKind): Promise<ForgeDeviceStart> {
    return this.request(`/api/forges/${encodeURIComponent(host)}/device`, {
      method: 'POST',
      body: JSON.stringify({ kind: kind || undefined }),
    });
  }

  pollForgeDevice(host: string, id: string): Promise<ForgeDevicePoll> {
    return this.request(`/api/forges/${encodeURIComponent(host)}/device/${encodeURIComponent(id)}`);
  }

  listSubscriptions(): Promise<{ subscriptions: SubscriptionMeta[] }> {
    return this.request('/api/subscriptions');
  }

  createSubscription(req: CreateSubscriptionRequest): Promise<SubscriptionMeta> {
    return this.request('/api/subscriptions', { method: 'POST', body: JSON.stringify(req) });
  }

  updateSubscription(id: string, req: UpdateSubscriptionRequest): Promise<SubscriptionMeta> {
    return this.request(`/api/subscriptions/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(req) });
  }

  /** Puts the subscriptions in the order of ids (every one, once). */
  reorderSubscriptions(ids: string[]): Promise<{ subscriptions: SubscriptionMeta[] }> {
    return this.request('/api/subscriptions/order', { method: 'PUT', body: JSON.stringify({ ids }) });
  }

  /** Names the subscription the Orchestrator runs on ('' for none). */
  setOrchestratorSubscription(id: string): Promise<{ subscriptions: SubscriptionMeta[] }> {
    return this.request('/api/subscriptions/orchestrator', { method: 'PUT', body: JSON.stringify({ id }) });
  }

  /** The arrangement of the fleet's agents. */
  agentRoster(): Promise<AgentRoster> {
    return this.request('/api/agents/roster');
  }

  setAgentActive(agent: string, active: boolean): Promise<AgentRoster> {
    return this.request(`/api/agents/${encodeURIComponent(agent)}/active`, {
      method: 'PUT',
      body: JSON.stringify({ active }),
    });
  }

  deleteSubscription(id: string): Promise<{ deleted: boolean }> {
    return this.request(`/api/subscriptions/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  importSubscriptionFromMachine(req: ImportSubscriptionRequest): Promise<SubscriptionMeta> {
    return this.request('/api/subscriptions/import-from-machine', { method: 'POST', body: JSON.stringify(req) });
  }

  listAgentProfiles(): Promise<{ profiles: AgentProfile[] }> {
    return this.request('/api/agent-profiles');
  }

  createAgentProfile(req: UpsertAgentProfileRequest): Promise<AgentProfile> {
    return this.request('/api/agent-profiles', { method: 'POST', body: JSON.stringify(req) });
  }

  updateAgentProfile(id: string, req: Partial<UpsertAgentProfileRequest>): Promise<AgentProfile> {
    return this.request(`/api/agent-profiles/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(req) });
  }

  deleteAgentProfile(id: string): Promise<{ deleted: boolean }> {
    return this.request(`/api/agent-profiles/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  listAgentSetupBindings(): Promise<{ bindings: AgentSetupBinding[] }> {
    return this.request('/api/agent-setup');
  }

  upsertAgentSetupBinding(req: Omit<AgentSetupBinding, 'updated_at'>): Promise<AgentSetupBinding> {
    return this.request('/api/agent-setup', { method: 'PUT', body: JSON.stringify(req) });
  }

  deleteAgentSetupBinding(scopeType: SetupScope, scopeId: string): Promise<{ deleted: boolean }> {
    return this.request(`/api/agent-setup/${encodeURIComponent(scopeType)}/${encodeURIComponent(scopeId)}`, { method: 'DELETE' });
  }
}

/**
 * Maps hub statuses that have a well-known cause to an actionable message; the
 * server's own text is kept where it adds detail.
 */
export function friendlyErrorMessage(res: Response, serverMsg: string): string {
  switch (res.status) {
    case 429: {
      const retry = Number.parseInt(res.headers.get('Retry-After') || '', 10);
      return Number.isFinite(retry) && retry > 0
        ? `Too many attempts, try again in ${retry}s.`
        : 'Too many attempts, try again shortly.';
    }
    case 403:
      return `The hub rejected this request as cross-site (${serverMsg}). Reload Syre from the hub's own address and try again.`;
    case 415:
      return `The hub rejected the request format (${serverMsg}). Reload Syre to pick up the latest version.`;
    case 413:
      return serverMsg.startsWith('HTTP ') ? 'That upload is too large for the hub.' : `Too large: ${serverMsg}.`;
    default:
      return serverMsg;
  }
}

async function readErrorBody(res: Response): Promise<{ message: string; details: Record<string, unknown> }> {
  try {
    const body = (await res.json()) as Record<string, unknown> | null;
    if (body && typeof body === 'object') {
      const { error, ...details } = body;
      return { message: typeof error === 'string' && error ? error : `HTTP ${res.status}`, details };
    }
  } catch {
    // non-JSON error body
  }
  return { message: `HTTP ${res.status}`, details: {} };
}
