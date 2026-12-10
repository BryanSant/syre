/**
 * Activity data: session activity (SYR-NAYVC), machine load (SYR-RJ8P7) and project
 * narration (SYR-H5BXK). Wire shapes mirror internal/protocol/activity.go and
 * internal/controller/load.go; see docs/design/activity.md.
 */

import { AgentChatEvent } from './agent-chat.models';
import type { IssueStatus } from './syre.models';

/** What a session is doing right now. */
export type ActivityState =
  | 'thinking'
  | 'working'
  | 'speaking'
  | 'asking'
  | 'blocked'
  | 'queued'
  | 'done'
  | 'error';

/** Where an activity came from, from the most to the least precise (ActivitySource in Go). */
export type ActivitySource = 'stream' | 'session_log' | 'hook' | 'passive' | 'hub';

/** The browser's own source: an activity it derived from a task's or chat's status before the hub sent one. */
export type DerivedActivitySource = 'status';

/**
 * The label of a done activity whose session has not taken a prompt yet (ActivityReadyLabel
 * in Go): it reads "ready", not "done", and holds no settlement.
 */
export const ACTIVITY_READY_LABEL = 'Ready';

/** One session's live activity (fleet.update kind "activity"; GET /api/fleet `activity`). */
export interface SessionActivity {
  chat_id?: string;
  task_id?: string;
  worker_id?: string;
  state: ActivityState;
  /** The running tool (working). */
  tool?: string;
  /**
   * A short human line: the tool call's raw title ("Run: cd /x && go test ./..."; calls
   * running at once joined with " · "), the question asked, the error.
   */
  label?: string;
  /**
   * The readable now line of a working session ("running tests", "editing wc.py"), made
   * by the hub (internal/nowline) with paths shortened against the checkout. Shown
   * instead of the label, which stays available as the line's hover title.
   */
  summary?: string;
  /**
   * The last paragraph of the agent's final reply when a turn completes (state === 'done'),
   * cleaned of Markdown. Shown on Queue done rows and in their hover tooltip.
   */
  settlement?: string;
  /** Output rate while speaking (estimated, ~4 characters per token). */
  tokens_per_sec?: number;
  /** Best-effort state from a weak signal (session log, hooks, process inspection). */
  coarse?: boolean;
  source?: ActivitySource;
  /** The parent only waits on its sub-agents (every running tool call starts one). */
  waiting?: boolean;
  /**
   * The session's ownership tree (docs/design/activity.md, "The ownership tree"): its
   * sub-agents, and the agents, shells and servers its agent process runs, each naming
   * its parent (another node's id, or none for the session's own row). syred built it;
   * the views render it as it is and never move a node.
   */
  nodes?: ActivityNode[];
  /** When the current state began. */
  since: string;
  /** When this was derived. */
  at: string;
}

/** An activity as the page shows it: the hub's, or one the browser derived from a status. */
export interface ShownActivity extends Omit<SessionActivity, 'source'> {
  source?: ActivitySource | DerivedActivitySource;
}

/** What a node of a session's tree is. */
export type NodeKind = 'subagent' | 'agent' | 'shell' | 'server';

/** Where a node is: a shell's running/idle, an agent's live state, how it ended. */
export type NodeState = 'running' | 'idle' | 'thinking' | 'working' | 'speaking' | 'asking' | 'done' | 'failed' | 'killed';

/** Who reported a node: the agent, the process tree, or both (matched). */
export type NodeSource = 'agent' | 'process' | 'both';

/** One node of a session's ownership tree (SessionActivity.nodes). */
export interface ActivityNode {
  /** The tool call that started it, else "pid:<pid>:<start ms>". */
  id: string;
  /** The node it hangs under; absent for the session's own row. */
  parent_id?: string;
  kind: NodeKind;
  /** A sub-agent's description, a nested agent's conversation title, an agent's description of its shell. */
  title?: string;
  /** A process's command line (cleaned, secrets redacted by the hub). */
  command?: string;
  /**
   * A shell's or server's readable line, shown above its command, ready from the hub: the
   * agent's description, else nowline's summary. Never equal to `command`; absent when it
   * would say nothing more, so the command alone is the line.
   */
  summary?: string;
  state: NodeState;
  /** What a running agent does now, or what it asks. */
  label?: string;
  /** A nested agent's CLI ("grok"). */
  agent?: string;
  /** A nested agent's current conversation. */
  conversation_id?: string;
  /** When it started; absent when unknown (never shown as an age). */
  started_at?: string;
  since?: string;
  ended_at?: string;
  exit_code?: number;
  tool_call_id?: string;
  agent_task_id?: string;
  agent_type?: string;
  background?: boolean;
  pid?: number;
  proc_started_at?: string;
  dangling?: boolean;
  /** Its output (shell) or transcript (agent) can be read: GET /api/{tasks,chats}/{id}/nodes/{node}. */
  has_output?: boolean;
  source?: NodeSource;
}

/** Whether a node has ended. */
export function isNodeFinished(n: Pick<ActivityNode, 'state'>): boolean {
  switch (n.state) {
    case 'done':
    case 'failed':
    case 'killed':
      return true;
    case 'running':
    case 'idle':
    case 'thinking':
    case 'working':
    case 'speaking':
    case 'asking':
      return false;
  }
}

/** Whether a node is an agent (a sub-agent or an agent process). */
function isAgentNode(n: Pick<ActivityNode, 'kind'>): boolean {
  switch (n.kind) {
    case 'subagent':
    case 'agent':
      return true;
    case 'shell':
    case 'server':
      return false;
  }
}

/** The running agents of an activity's tree (sub-agents and nested agent processes). */
export function activeAgentNodes(a: Pick<SessionActivity, 'nodes'> | null | undefined): ActivityNode[] {
  return (a?.nodes ?? []).filter((n) => isAgentNode(n) && !isNodeFinished(n));
}

/** The shells of an activity's tree still running, and how many run a command. */
export function shellCounts(a: Pick<SessionActivity, 'nodes'> | null | undefined): { shells: number; busy: number } {
  let shells = 0;
  let busy = 0;
  for (const n of a?.nodes ?? []) {
    if (n.kind !== 'shell' || isNodeFinished(n)) continue;
    shells++;
    if (n.state === 'running') busy++;
  }
  return { shells, busy };
}

/** An agent node's live state as one of the four SubagentState values. */
export function agentStateOfNode(state: NodeState): SubagentState {
  switch (state) {
    case 'thinking':
    case 'working':
    case 'speaking':
    case 'asking':
      return state;
    case 'running':
    case 'idle':
    case 'done':
    case 'failed':
    case 'killed':
      return 'working';
  }
}

/** A node's detail (GET /api/{tasks,chats}/{id}/nodes/{node}). */
export interface NodeDetail {
  node_id: string;
  available: boolean;
  reason?: string;
  output?: string;
  output_truncated?: boolean;
  prompt?: string;
  agent_type?: string;
  events?: AgentChatEvent[];
  events_truncated?: boolean;
}

/** What Syre does about shells a finished session left running (SYR-DCEZV). */
export type ShellPolicyMode = 'remind' | 'ask' | 'stop';

export interface ShellPolicySettings {
  mode: ShellPolicyMode;
  idle_minutes: number;
  /** Project id → mode; missing or '' = the global mode. */
  projects: Record<string, ShellPolicyMode | ''>;
}

/** The Decisions item for a session that left shells running. */
export interface ShellReminder {
  /** "task:<id>" or "chat:<id>". */
  id: string;
  task_id?: string;
  chat_id?: string;
  worker_id?: string;
  /** "2 shells left running by Fix login". */
  title: string;
  session_title: string;
  shells: number;
  shell_list?: ActivityNode[];
  idle_since: string;
  /** The agent can still be asked to clean up. */
  can_ask: boolean;
  mode: ShellPolicyMode;
  /** Why Syre reminds instead of acting. */
  note?: string;
  created_at: string;
  /** In a fleet.update: the item is gone. */
  resolved?: boolean;
}

/** The states a sub-agent reports. */
export type SubagentState = 'thinking' | 'working' | 'speaking' | 'asking';

export type LoadLevel = 'light' | 'medium' | 'heavy';
export type LoadCause = 'cpu' | 'mem' | 'gpu' | 'disk';

/** A machine's smoothed 0..1 load score (Worker.load). */
export interface WorkerLoad {
  /** EWMA-smoothed score (~30 s time constant). */
  score: number;
  /** Latest unsmoothed score. */
  raw: number;
  level: LoadLevel;
  /** The component dominating the raw score. */
  cause: LoadCause;
  components?: Partial<Record<LoadCause, number>>;
  /** At the session limit its user set (machine policy max_sessions or a throttle). */
  full?: boolean;
  updated_at: string;
}

/** One downsampled load bucket (GET /api/fleet/load); null = no data (offline, no history). */
export interface LoadSample {
  /** Mean smoothed score over the bucket. */
  score: number;
  /** Highest smoothed score in the bucket. */
  max: number;
  /** The cause at the highest score. */
  cause: LoadCause;
}

/**
 * Load history per machine over a range (GET /api/fleet/load?range=12h&points=48). 12h reads
 * raw samples; 24h, 3d and 1w read hourly roll-ups, so they have at most one point per hour
 * (24h gives 24 points): use the length of `samples`, not the points asked for.
 */
export interface LoadHistory {
  range: string;
  start: string;
  end: string;
  step_seconds: number;
  /** The history tier the points come from. */
  tier: 'raw' | 'hourly';
  /** How long machine history is kept, in plain words. */
  retention: string;
  workers: Array<{ worker_id: string; samples: Array<LoadSample | null> }>;
}

/** Shown where machine history appears (mirrors VitalsRetentionText on the hub). */
export const MACHINE_HISTORY_RETENTION =
  'Machine history keeps every sample for 12 hours, hourly summaries for 30 days and daily summaries for a year.';

/** Load thresholds (documented in docs/design/activity.md). */
export const LOAD_MEDIUM_AT = 0.4;
export const LOAD_HEAVY_AT = 0.75;

/** Which bucket a session counts in for a project's counts. */
export type WorkBucket = 'running' | 'queued' | 'awaiting_decision' | 'blocked' | 'done';

export interface WorkCounts {
  running: number;
  queued: number;
  awaiting_decision: number;
  blocked: number;
  done: number;
  /** Of done: the ones that failed. */
  failed: number;
}

/** Where a narration line came from. */
export type NarrationSource = 'orchestrator' | 'activity' | 'title' | 'issue' | 'prompt' | 'agent' | 'counts' | 'project';

/** One task or chat in the queue views. */
export interface WorkItem {
  kind: 'task' | 'chat';
  id: string;
  sid: string;
  workerId: string;
  agent: string;
  /** Short name: task title, issue title, the prompt's first line or the chat title. */
  title: string;
  /** True when the session has no real title yet (renders as italic "New session"). */
  untitled?: boolean;
  /** The one-line "now": the orchestrator's narration, else the live tool label, else facts. */
  now: string;
  nowSource: NarrationSource;
  /** The full tool line behind a summarised now (hover title); absent when not working. */
  nowTitle?: string;
  /** The last paragraph of the session's final reply when done, for Queue done rows and hover tooltips. */
  settlement?: string;
  issueId?: string;
  issueTitle?: string;
  activity: ShownActivity;
  bucket: WorkBucket;
  /** A session started outside Syre (observed). */
  observed: boolean;
  /** The task its conversation went on in (an observed session moved to a background session). */
  continuedInId?: string;
  /** The session still exists (its task isn't finished, its chat engine is open),
   * whatever it is doing: it stays listed, idle when its activity is done. */
  alive: boolean;
  createdAt: string;
}

/** A project (or "External Agents") with its sessions and counts. */
export interface ProjectGroup {
  /** Project id, or OTHER_WORK_KEY. */
  key: string;
  projectId: string | null;
  name: string;
  /** The orchestrator's headline, else a line made from facts; never blank. */
  headline: string;
  headlineSource: NarrationSource;
  counts: WorkCounts;
  items: WorkItem[];
}

export const DEFAULT_WORK_KEY = 'default';
export const DEFAULT_WORK_NAME = 'Ad-hoc';
export const OTHER_WORK_KEY = 'other';
export const OTHER_WORK_NAME = 'External Agents';

/**
 * Stall handling (docs/design/stall-handling.md): the hub's record of one agent session
 * (fleet.update kind "stall", "stall_deleted"; GET /api/fleet `stalls`). Mirrors
 * stall.SessionStall.
 */
export type StallState = 'active' | 'waiting_user' | 'declared' | 'quiet' | 'paused' | 'interrupted' | 'stalled';
/** What a quiet session waits on (StallShape in Go). */
export type StallShape = 'between_turns' | 'mid_turn';
/** A foreground command's activity (CommandState in Go). */
export type CommandState = 'working' | 'polling' | 'inert' | 'unknown';
/** How a session declared a wait (WaitKind in Go). */
export type WaitKind = 'wait_for' | 'waiting_on';
/** What a wait condition checks (ConditionKind in Go). */
export type ConditionKind = 'time' | 'job' | 'issue' | 'ci_checks';
/** How a declared wait resolved (WaitOutcome in Go). */
export type WaitOutcome = 'met' | 'failed' | 'timed_out' | 'ended';

export interface WaitCondition {
  kind: ConditionKind;
  at?: string;
  job?: string;
  job_id?: string;
  issue?: string;
  status?: IssueStatus;
  repo?: string;
  pr?: number;
}

export interface DeclaredWait {
  kind: WaitKind;
  what?: string;
  condition?: WaitCondition;
  declared_at: string;
  until: string;
  extensions?: { at: string; until: string }[];
  capped?: boolean;
  resolved_at?: string;
  outcome?: WaitOutcome;
  detail?: string;
  told?: boolean;
}

export interface SessionStall {
  chat_id?: string;
  task_id?: string;
  issue_id?: string;
  automatic?: boolean;
  state: StallState;
  shape?: StallShape;
  quiet_since?: string;
  subject?: string;
  command_state?: CommandState;
  facts?: string;
  paused?: string;
  wait?: DeclaredWait;
  notes?: number;
  last_note_at?: string;
  note_delivered?: boolean;
  note_heard?: boolean;
  interrupted_at?: string;
  orchestrator_at?: string;
  stalled_at?: string;
  at: string;
}
