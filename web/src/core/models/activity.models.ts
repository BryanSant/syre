/**
 * Activity data: session activity (SYR-NAYVC), machine load (SYR-RJ8P7) and project
 * narration (SYR-H5BXK). Wire shapes mirror internal/protocol/activity.go and
 * internal/controller/load.go; see docs/design/activity.md.
 */

import { AgentChatEvent } from './agent-chat.models';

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

/**
 * Where an activity came from, from the most to the least precise (ActivitySource in Go).
 * 'status' is the browser's own: an activity it derived from a task's or chat's status
 * before the hub sent one.
 */
export type ActivitySource = 'stream' | 'session_log' | 'hook' | 'passive' | 'hub' | 'status';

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
   * Shell processes under the session's agent (from its process tree, background ones
   * included; they keep counting after the session ended until they exit), how many run
   * a command, and up to 12 of them in detail.
   */
  shells?: number;
  shells_busy?: number;
  shell_list?: ShellInfo[];
  /**
   * Background shells and sub-agents as one list (SYR-G96YR): what the agent reported
   * matched with the process tree's shells; finished jobs stay a short while.
   */
  jobs?: BackgroundJob[];
  /** When the current state began. */
  since: string;
  /** When this was derived. */
  at: string;
}

/** What a background job is (JobKind in Go). */
export type JobKind = 'shell' | 'agent';
/** Where a background job is (JobState in Go): a running sub-agent's is what it does. */
export type JobState = 'running' | 'idle' | 'done' | 'failed' | 'killed' | SubagentState;
/** Who reported a background job (JobSource in Go). */
export type JobSource = 'agent' | 'process' | 'both';

/** One background shell or sub-agent of a session (SessionActivity.jobs). */
export interface BackgroundJob {
  /** The tool call that started it, else "pid:<pid>:<start ms>". */
  id: string;
  kind: JobKind;
  title?: string;
  command?: string;
  /** The shell's readable line (hub, internal/nowline). */
  summary?: string;
  state: JobState;
  /** What a running sub-agent does now. */
  label?: string;
  started_at: string;
  since: string;
  ended_at?: string;
  exit_code?: number;
  tool_call_id?: string;
  agent_task_id?: string;
  agent_type?: string;
  background?: boolean;
  pid?: number;
  proc_started_at?: string;
  dangling?: boolean;
  /** Its output (shell) or transcript (sub-agent) can be read: GET /api/{tasks,chats}/{id}/jobs/{job}. */
  has_output?: boolean;
  source?: JobSource;
}

/** Whether a background job has ended. */
export function isJobFinished(j: Pick<BackgroundJob, 'state'>): boolean {
  return j.state === 'done' || j.state === 'failed' || j.state === 'killed';
}

/** Running (non-finished) sub-agent jobs on an activity. */
export function activeSubagentJobs(a: Pick<SessionActivity, 'jobs'> | null | undefined): BackgroundJob[] {
  return (a?.jobs ?? []).filter((j) => j.kind === 'agent' && !isJobFinished(j));
}

/** Map a sub-agent job's state onto one of the four live SubagentState values. */
export function subagentStateOfJob(state: JobState): SubagentState {
  if (state === 'thinking' || state === 'working' || state === 'speaking' || state === 'asking') {
    return state;
  }
  return 'working';
}

/** A background job's detail (GET /api/{tasks,chats}/{id}/jobs/{job}). */
export interface JobDetail {
  job_id: string;
  available: boolean;
  reason?: string;
  output?: string;
  output_truncated?: boolean;
  prompt?: string;
  agent_type?: string;
  events?: AgentChatEvent[];
  events_truncated?: boolean;
}

/** One shell process of a session (SessionActivity.shell_list). */
export interface ShellInfo {
  pid: number;
  /** The command line, cleaned of agent wrappers. */
  command: string;
  /** Its readable line ("running tests"), from the hub. */
  summary?: string;
  started_at: string;
  /** Runs a command (a child process, or CPU use). */
  busy?: boolean;
  /** When busy last changed. */
  since: string;
  /** No longer under the agent (the session ended) but still running. */
  dangling?: boolean;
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
  shell_list?: ShellInfo[];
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
  /** The scheduler considers the machine full (active tasks >= its dynamic admission ceiling). */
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
  cause: LoadCause | string;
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
  tier?: 'raw' | 'hourly';
  /** How long machine history is kept, in plain words. */
  retention?: string;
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
  activity: SessionActivity;
  bucket: WorkBucket;
  /** A session started outside Syre (observed). */
  observed: boolean;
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
 * protocol.SessionStall.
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
  status?: string;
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
