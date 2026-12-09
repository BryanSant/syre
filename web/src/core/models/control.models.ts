/**
 * Human control and attribution (PRD §5.8a): causes, fleet events, holds, open requests,
 * Pause everything. Mirrors internal/store/control.go.
 */
import type { ChatStatus } from './agent-chat.models';

export type ActorKind = 'user' | 'orchestrator' | 'agent' | 'scheduler' | 'system' | 'unknown';
export type Confidence = 'certain' | 'high' | 'likely' | 'unknown';

/** Who caused a state change, through which path, and how sure Syre is. */
export interface Cause {
  actor: ActorKind;
  /** ui, cli, terminal, ssh for users; mcp, worker, reaper, ... for others. */
  source?: string;
  /** The user, or the chat/task id of an agent. */
  actor_id?: string;
  confidence: Confidence;
  request_id?: string;
  command_id?: string;
  hold_id?: string;
}

/** FleetEvent.Kind (store.EventKind* in Go). */
export type FleetEventKind =
  | 'status'
  | 'action'
  | 'hold'
  | 'request'
  | 'veto'
  | 'override'
  | 'notice'
  | 'question'
  | 'pulse'
  | 'directive';

export interface FleetEvent {
  id: number;
  created_at: string;
  kind: FleetEventKind;
  action?: string;
  cause: Cause;
  worker_id?: string;
  task_id?: string;
  chat_id?: string;
  from_status?: string;
  to_status?: string;
  summary: string;
  meta_json?: string;
}

export interface FleetEventsResponse {
  events: FleetEvent[];
  next_cursor?: number;
}

export interface FleetEventQuery {
  actor?: string;
  worker_id?: string;
  task_id?: string;
  chat_id?: string;
  notable?: boolean;
  before_id?: number;
  after_id?: number;
  limit?: number;
}

export interface ControlResource {
  kind: string;
  name?: string;
  port?: number;
}

export type HoldScope = 'session' | 'machine' | 'resource' | 'issue';

export interface Hold {
  id: string;
  sid: string;
  scope_kind: HoldScope;
  worker_id?: string;
  task_id?: string;
  chat_id?: string;
  issue_id?: string;
  resource?: ControlResource;
  summary: string;
  cause: Cause;
  created_at: string;
  released_at?: string;
  released_by?: string;
  release_note?: string;
}

export type UserRequestStatus = 'open' | 'done' | 'declined' | 'canceled';

export interface UserRequest {
  id: string;
  sid: string;
  chat_id?: string;
  task_id?: string;
  worker_id: string;
  resource?: ControlResource;
  description: string;
  status: UserRequestStatus;
  created_at: string;
  resolved_at?: string;
  resolved_by?: string;
  resolution?: string;
  command_id?: string;
  /** Enriched by the hub for the queue (same impact scale as QuestionView). */
  chat_sid?: string;
  chat_title?: string;
  machine_name?: string;
  orchestrator?: boolean;
  impact: number;
}

/** Blocking impact of a request (same scale as QuestionView: 1, +2 for the orchestrator). */
export function requestImpact(r: Pick<UserRequest, 'impact' | 'orchestrator'>): number {
  if (typeof r.impact === 'number' && r.impact > 0) return r.impact;
  return r.orchestrator ? 3 : 1;
}

export type OverrideScope = 'hold' | 'session' | 'machine' | 'policy';
export type OverrideStatus = 'pending' | 'approved' | 'denied' | 'expired';

/**
 * A time-boxed exception an orchestrator asked for (break-glass): extra slots on a machine,
 * or holds lifted for a while. Enforced once approved until `expires_at`; `use_count`
 * measures whether it was actually used.
 */
export interface OverrideRequest {
  id: string;
  sid: string;
  /** The requesting orchestrator chat. */
  chat_id?: string;
  scope_kind: OverrideScope;
  worker_id?: string;
  task_id?: string;
  target_chat_id?: string;
  hold_id?: string;
  rules?: string[];
  duration_seconds: number;
  reason: string;
  /** What approving allows, in Syre's words. */
  consequences: string;
  status: OverrideStatus;
  created_at: string;
  decided_at?: string;
  decided_by?: string;
  decision_note?: string;
  approved_at?: string;
  expires_at?: string;
  ended_at?: string;
  use_count: number;
  first_used_at?: string;
  last_used_at?: string;
}

export type VetoStatus = 'sent' | 'delivered' | 'acknowledged' | 'escalated' | 'dismissed';

/** A veto, tracked until the agent it was told to acknowledges it on its next turn. */
export interface Veto {
  id: string;
  sid: string;
  reason: VetoReason;
  note?: string;
  summary: string;
  worker_id?: string;
  task_id?: string;
  chat_id?: string;
  fleet_event_id: number;
  created_at: string;
  delivered_at?: string;
  delivered_chat_id?: string;
  delivered_turn_id?: string;
  acked_at?: string;
  acked_chat_id?: string;
  escalated_at?: string;
  dismissed_at?: string;
  dismissed_by?: string;
  status: VetoStatus;
  /** When it escalates if still unacknowledged. */
  ack_deadline: string;
  /** "the orchestrator (chat c…)" */
  delivered_to?: string;
  acked_by?: string;
}

/** Whether a veto still waits for the agent (or a dismissal). */
export function vetoOpen(v: Veto): boolean {
  return !v.acked_at && !v.dismissed_at;
}

/** "30m", "2h", "1h30m". */
export function formatDuration(seconds: number): string {
  const m = Math.round(seconds / 60);
  if (m < 60) return `${m}m`;
  return m % 60 === 0 ? `${m / 60}h` : `${Math.floor(m / 60)}h${m % 60}m`;
}

export interface FleetPause {
  paused: boolean;
  paused_at?: string;
  paused_by?: string;
}

export interface FleetPauseResult extends FleetPause {
  affected?: number;
}

export type VetoReason = 'wrong_approach' | 'wrong_machine' | 'not_now' | 'dangerous' | 'other';

export const VETO_REASONS: ReadonlyArray<{ id: VetoReason; label: string }> = [
  { id: 'wrong_approach', label: 'Wrong approach' },
  { id: 'wrong_machine', label: 'Wrong machine' },
  { id: 'not_now', label: 'Not now' },
  { id: 'dangerous', label: 'Dangerous' },
  { id: 'other', label: 'Other' },
];

export interface ChatActionResult {
  ok: boolean;
  chat_id: string;
  status: string;
}

export interface TaskActionResult {
  ok: boolean;
  task_id: string;
  task_sid: string;
  status: string;
}

export interface WorkerControlResult {
  ok: boolean;
  worker_id: string;
  drained: boolean;
  affected: number;
  /** The stop grace period in seconds, when the action stops sessions. */
  grace_s?: number;
}

const SOURCE_LABELS: Record<string, string> = {
  ui: 'the Syre UI',
  cli: 'the CLI',
  terminal: 'a Syre terminal',
  ssh: 'SSH',
  mcp: 'MCP',
  orchestrator: 'Orchestrator',
  auto_permission: 'Auto permission',
};

export type ActionActorKind = 'you' | 'auto' | 'autopilot' | 'orchestrator' | 'agent';

export interface ActionActorBadge {
  kind: ActionActorKind;
  label: string;
}

const AUTOPILOT_SOURCES = new Set(['autopilot', 'auto-delegate', 'recommendation', 'delegation']);

/**
 * Canonical actor attribution pill for the Actions timeline:
 * - `You` (human)
 * - `Orchestrator` (orchestrator decisions/directives)
 * - `Autopilot` (Track 1/2 autopilot, auto-delegate, recommendation)
 * - `Auto` (90s Auto permission approval, system, scheduler)
 * - `Agent` (agent-originated events)
 */
export function actionActorBadge(c: Cause | undefined | null): ActionActorBadge {
  const actor = (c?.actor ?? '').toLowerCase();
  const source = (c?.source ?? '').toLowerCase();
  if (actor === 'user') return { kind: 'you', label: 'You' };
  if (actor === 'orchestrator') return { kind: 'orchestrator', label: 'Orchestrator' };
  if (actor === 'autopilot' || AUTOPILOT_SOURCES.has(source)) {
    return { kind: 'autopilot', label: 'Autopilot' };
  }
  if (actor === 'agent') return { kind: 'agent', label: 'Agent' };
  return { kind: 'auto', label: 'Auto' };
}

/**
 * Directive id a receipt can undo: a user-created directive that is still active.
 * System usage-limit directives and already-ended ones return ''.
 */
export function directiveUndoId(
  ev: FleetEvent,
  active: readonly { id: string; ended_at?: string; provenance?: string }[],
): string {
  if (ev.kind !== 'directive' || ev.action !== 'created' || ev.cause?.actor !== 'user') return '';
  let meta: { directive_id?: string; provenance?: string } = {};
  if (ev.meta_json) {
    try {
      meta = JSON.parse(ev.meta_json) as { directive_id?: string; provenance?: string };
    } catch {
      return '';
    }
  }
  if (meta.provenance && meta.provenance !== 'user') return '';
  const id = meta.directive_id || '';
  if (!id) return '';
  const live = active.find((d) => d.id === id);
  if (!live || live.ended_at) return '';
  if (live.provenance && live.provenance !== 'user') return '';
  return id;
}

/** Who did it, from the viewer's perspective ("You", "The orchestrator", ...). */
export function actorLabel(c: Cause | undefined | null): string {
  switch (c?.actor) {
    case 'user':
      return 'You';
    case 'orchestrator':
      return 'The orchestrator';
    case 'agent':
      return 'An agent';
    case 'scheduler':
      return 'The scheduler';
    case 'system':
      return 'Syre';
    default:
      return 'Unknown';
  }
}

/** "via the Syre UI" etc.; empty when the source is unknown. */
export function sourceLabel(c: Cause | undefined | null): string {
  const s = c?.source;
  if (!s) return '';
  return `via ${SOURCE_LABELS[s] ?? s}`;
}

/** Past-tense verb for a status a cause led to. */
function statusVerb(status: string): string {
  switch (status) {
    case 'canceled':
    case 'cancelled':
      return 'Canceled';
    case 'suspended':
      return 'Suspended';
    case 'failed':
      return 'Failed';
    case 'completed':
    case 'done':
      return 'Finished';
    case 'queued':
      return 'Queued';
    case 'running':
    case 'working':
      return 'Started';
    default:
      return status
        ? status.charAt(0).toUpperCase() + status.slice(1).replace(/_/g, ' ')
        : 'Changed';
  }
}

/** One line such as "Canceled by you via the Syre UI" (empty without a cause). */
export function causeLine(status: string, c: Cause | undefined | null): string {
  if (!c?.actor) return '';
  const who =
    c.actor === 'user' ? 'you' : actorLabel(c).replace(/^The /, 'the ').replace(/^An /, 'an ');
  const via = sourceLabel(c);
  const unsure = c.confidence && c.confidence !== 'certain' ? ` (${c.confidence})` : '';
  return `${statusVerb(status)} by ${who}${via ? ' ' + via : ''}${unsure}`;
}

/** Short description of a hold/request resource ("service nginx", "port 80"). */
export function resourceLabel(r: ControlResource | undefined | null): string {
  if (!r) return '';
  if (r.port) return `${r.kind || 'port'} ${r.port}`;
  return [r.kind, r.name].filter(Boolean).join(' ');
}

/** Merges events by id, newest (highest id) first. */
export function mergeFleetEvents(
  existing: FleetEvent[],
  incoming: FleetEvent[],
  cap = 500,
): FleetEvent[] {
  const byId = new Map<number, FleetEvent>();
  for (const ev of existing) byId.set(ev.id, ev);
  for (const ev of incoming) byId.set(ev.id, ev);
  return [...byId.values()].sort((a, b) => b.id - a.id).slice(0, cap);
}

/**
 * Whether an event belongs in the Actions timeline: anything the user caused, plus
 * how agents and Syre responded (holds, requests, vetoes, notices). Routine status
 * transitions of agents are left out.
 */
export function isTimelineEvent(ev: FleetEvent): boolean {
  if (ev.cause?.actor === 'user') return true;
  return ev.kind !== 'status';
}

// --- Observed Adopt & Chat Release (SYR-JN03G, SYR-HY0DX) ---

export type AdoptMode = 'auto' | 'interrupt' | 'when_idle';

export interface AdoptObservedResult {
  ok: boolean;
  state: 'adopted' | 'waiting' | 'conflict' | 'cannot_stop' | (string & {});
  task_id?: string;
  chat_id?: string;
  chat_sid?: string;
  live?: boolean;
  pid?: number;
  status?: ChatStatus;
  active_jobs?: number;
  lock_held?: boolean;
  can_stop?: boolean;
  stopped_pid?: number;
  reason?: string;
}

export interface ObservedAdoptUpdate {
  task_id: string;
  state: 'waiting' | 'adopted' | 'canceled' | 'failed' | (string & {});
  chat_id?: string;
  chat_sid?: string;
  reason?: string;
}

export interface ReleaseChatResult {
  ok: boolean;
  chat_id: string;
  chat_sid?: string;
  status?: ChatStatus;
  session_id?: string;
  cwd?: string;
  agent?: string;
  cli_command?: string;
  env?: Record<string, string>;
  conflict?: boolean;
  reason?: string;
}
