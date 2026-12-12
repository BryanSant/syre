/**
 * Questions (PRD §5.8b): every question an agent asks — ask_user and the agents' own
 * question and permission prompts — as hub objects in one fleet-wide queue. Mirrors
 * internal/store/questions.go and question.View.
 */

import type { ChatStatus, OptionKind, PermissionAction } from './agent-chat.models';

export type QuestionStatus = 'open' | 'answered' | 'delegated' | 'expired' | 'canceled' | 'dismissed';

/** How the hub learned of a question (store.QuestionSource). */
export type QuestionSource = 'ask_user' | 'elicitation' | 'prose' | 'observed';

/** The detector rule that found a prose question (question.ProseRule). */
export type ProseRule = 'question_mark' | 'handoff_phrase' | 'recommendation' | 'next_step' | 'classifier';

/**
 * The kind of answer a prose question wants (question.ProseShape): a yes or no to what
 * the agent proposes ("Go ahead" / "No"), a pick of one listed alternative, any number of
 * the listed items, or words.
 */
export type ProseShape = 'confirm' | 'choice' | 'multi' | 'open';

/** What a yes to a prose question could do (question.ProseStakes): elevated when it could publish, delete or spend something. */
export type ProseStakes = 'routine' | 'elevated';

/** Who gave a prose question its shape (question.ProseShapeSource): the built-in detector, the classifier, or both agreeing. */
export type ProseShapeSource = 'deterministic' | 'classifier' | 'both';

/**
 * Which agent reads the closing tails the built-in detector is unsure of
 * (question.ProseClassifierMode): the agent that asked, one named agent, or none.
 */
export type ProseClassifierMode = 'asking_agent' | 'named_agent' | 'off';

export type QuestionImpact = 'low' | 'medium' | 'high';

export type QuestionReversibility = 'reversible' | 'hard_to_reverse';

export interface QuestionOption {
  id: string;
  label: string;
  consequence?: string;
  recommended?: boolean;
  /** Permission prompts: what choosing it does. */
  kind?: OptionKind;
}

export interface QuestionRef {
  kind: 'issue' | 'pr' | 'file' | 'task' | 'chat' | 'machine' | 'question';
  ref: string;
  title?: string;
  status?: string;
  excerpt?: string;
  url?: string;
  resolved: boolean;
}

export interface QuestionCause {
  actor: string;
  source?: string;
  actor_id?: string;
  confidence?: string;
}

export interface QuestionAnswer {
  option_id?: string;
  /** A multi: the options picked, in the question's order (`label` is their labels joined with "; "). */
  option_ids?: string[];
  label?: string;
  text?: string;
  summary?: string;
  by: QuestionCause;
  at: string;
  delivery?: 'tool' | 'worker' | 'note' | 'chat';
  delivered_at?: string;
  correction?: boolean;
  reverted?: boolean;
  preparing?: boolean;
}

export type QuestionAutonomyLevel = 'manual' | 'auto_override' | 'full_autopilot';

export type QuestionAnswerSource = 'recommendation' | 'orchestrator';

/** Who decided a delegated question: a configured answer source, or the Auto-mode permission countdown. */
export type DelegationSource = QuestionAnswerSource | 'auto_permission';

/**
 * How long a not-reversible question waits for the user under autopilot before it is
 * handled as a routine one (question.NotReversibleTimeout); `unlimited` is forever.
 */
export type NotReversibleTimeout = 'unlimited' | '1h' | '30m' | '15m' | '10m' | '5m' | '1m';

/** The rule by which autopilot answered or handed over a question (store.AutopilotRule). */
export type AutopilotRule =
  | 'recommendation'
  | 'prose_confident_recommendation'
  | 'orchestrator'
  | 'not_reversible_timeout';

/** Why autopilot left a question with the user (store.AutopilotStop). */
export type AutopilotStop = 'not_reversible' | 'loop_cap';

export interface QuestionDelegation {
  /** `waiting`: autopilot left the question with the user (`stop` says why). */
  state: 'pending' | 'decided' | 'delivered' | 'overridden' | 'escalated' | 'failed' | 'waiting';
  requested_at: string;
  requested_by: QuestionCause;
  auto?: boolean;
  source?: DelegationSource;
  autonomy_level?: QuestionAutonomyLevel;
  rule?: AutopilotRule;
  stop?: AutopilotStop;
  /** The user wrote to the session after this automatic answer (ends the loop cap's count). */
  human_turn_after?: boolean;
  chat_id?: string;
  sent_at?: string;
  option_id?: string;
  label?: string;
  text?: string;
  rationale?: string;
  decided_at?: string;
  deliver_at?: string;
  held_at?: string;
  held_remaining_ms?: number;
  escalation_reason?: string;
  note?: string;
}

export interface QuestionDraft {
  option_id?: string;
  label?: string;
  text?: string;
}

export interface QuestionThread {
  chat_id: string;
  answerer: 'fork' | 'orchestrator';
  agent?: string;
  account_id?: string;
  worker_id?: string;
  status: 'working' | 'idle' | 'failed';
  note?: string;
  draft?: QuestionDraft;
  started_at: string;
  discarded?: boolean;
}

export interface QuestionMessage {
  question_id: string;
  seq: number;
  role: 'user' | 'answerer' | 'system';
  text: string;
  turn_id?: string;
  created_at: string;
}

export interface QuestionPermission {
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

export interface Question {
  id: string;
  sid: string;
  chat_id: string;
  task_id?: string;
  worker_id?: string;
  agent?: string;
  account_id?: string;
  kind: 'question' | 'permission';
  source: QuestionSource;
  elicitation_id?: string;
  hard_stop?: boolean;
  hard_stop_reason?: string;
  prompt: string;
  context?: string;
  why_now?: string;
  permission?: QuestionPermission;
  options?: QuestionOption[];
  allow_text: boolean;
  recommendation?: string;
  rationale?: string;
  category?: string;
  impact?: QuestionImpact;
  reversibility?: QuestionReversibility;
  blocks?: string[];
  group_key?: string;
  refs?: QuestionRef[];
  status: QuestionStatus;
  blocked_since: string;
  snoozed_until?: string;
  abandoned?: boolean;
  ask_count: number;
  rejections?: number;
  answer?: QuestionAnswer;
  delegation?: QuestionDelegation;
  thread?: QuestionThread;
  checkpoint_ref?: string;
  checkpoint_sha?: string;
  checkpoint_workdir?: string;
  created_at: string;
  updated_at: string;
  closed_at?: string;
}

/** A question with what the UI shows around it (GET /api/questions). */
export interface QuestionView extends Question {
  turn_id?: string;
  /** Prose questions: the detector rule that found it and the kind of answer it wants. */
  prose_rule?: ProseRule;
  prose_shape?: ProseShape;
  prose_stakes?: ProseStakes;
  prose_shape_source?: ProseShapeSource;
  chat_sid?: string;
  chat_title?: string;
  task_sid?: string;
  task_title?: string;
  observed?: boolean;
  observed_client?: string;
  adopt_eligible?: boolean;
  issue_id?: string;
  issue_sid?: string;
  project_id?: string;
  project_name?: string;
  machine_name?: string;
  account_label?: string;
  orchestrator?: boolean;
  group_label?: string;
  messages: QuestionMessage[];
  thread_account_label?: string;
  thread_machine_name?: string;
}

export interface QuestionAnswerRequest {
  option_id?: string;
  /** A multi: the options picked (the hub composes the reply to the agent). */
  option_ids?: string[];
  text?: string;
}

/** The answer "Adopt and reply" sends: one of the question's options (a multi: any of them), typed text, or both. */
export interface QuestionAdoptReplyRequest {
  option_id?: string;
  option_ids?: string[];
  text?: string;
  force_stop?: boolean;
}

/** How the adoption "Adopt and reply" asked for stands (question.ObservedAdoptState). */
export type ObservedAdoptState = 'adopted' | 'conflict' | 'cannot_stop';

/** The adoption outcome, or live conflict, of "Adopt and reply" (question.ObservedAdoptResult). */
export interface QuestionAdoptResult {
  ok: boolean;
  state: ObservedAdoptState;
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

export interface QuestionAdoptReplyResult {
  question?: QuestionView;
  adopt?: QuestionAdoptResult;
  error?: string;
}

/** Who wrote one message in a question's earlier conversation turns (question.TurnRole). */
export type TurnRole = 'user' | 'assistant';

/** One user or assistant message from earlier in the asking session (question.ContextTurn). */
export interface QuestionContextTurn {
  role: TurnRole;
  text: string;
  at?: string;
}

/** Preceding turns fetched on demand for a decision card (GET /api/questions/{id}/turns). */
export interface QuestionContextTurns {
  available: boolean;
  turns?: QuestionContextTurn[];
  truncated?: boolean;
  reason?: string;
}

export interface AgentQuestionMetrics {
  agent: string;
  asked: number;
  clarified: number;
  rejected: number;
  delegated: number;
  unclear: number;
  unclear_rate: number;
}

export interface QuestionMetrics {
  days: number;
  asked: number;
  answered: number;
  answered_with_clarification: number;
  answered_without_clarification: number;
  delegated: number;
  delegation_overrides: number;
  rejected: number;
  prose_detected: number;
  prose_dismissed: number;
  open: number;
  median_blocked_seconds: number;
  p90_blocked_seconds: number;
  total_blocked_seconds: number;
  oldest_open_blocked_seconds: number;
  agents: AgentQuestionMetrics[];
}

export type DecisionRouteTarget = 'local_recommendation' | 'orchestrator' | 'human_only';

export interface QuestionSettings {
  autonomy_level: QuestionAutonomyLevel;
  answer_source: QuestionAnswerSource;
  category_routes: Record<string, DecisionRouteTarget>;
  not_reversible_timeout: NotReversibleTimeout;
  /** Automatic answers in a row in one session before autopilot checks in (1 to 50). */
  autopilot_loop_cap: number;
  auto_delegate: string[];
  delegation_grace_seconds: number;
  auto_permission_timeout_seconds: number;
  prose_classifier: ProseClassifierMode;
  /** The agent of `named_agent` ("claude", "codex", …); empty in the other modes. */
  prose_classifier_agent: string;
}

/**
 * PUT /api/questions/settings: a field left out keeps the hub's current value.
 * `prose_classifier`, when given, is sent with `prose_classifier_agent`.
 */
export type QuestionSettingsUpdate = Partial<QuestionSettings>;

export const AUTO_PERMISSION_TIMEOUT_OPTIONS: ReadonlyArray<{
  value: number;
  label: string;
  shortLabel: string;
}> = [
  { value: 0, label: 'Off', shortLabel: 'Off' },
  { value: 10, label: '10s', shortLabel: '10s' },
  { value: 30, label: '30s', shortLabel: '30s' },
  { value: 60, label: '60s', shortLabel: '60s' },
  { value: 90, label: '90s (default)', shortLabel: '90s' },
  { value: 120, label: '2m', shortLabel: '2m' },
  { value: 300, label: '5m', shortLabel: '5m' },
];

/**
 * The stops of the not-reversible timeout slider, from never (the default) to the
 * shortest wait.
 */
export const NOT_REVERSIBLE_TIMEOUT_STOPS: ReadonlyArray<{ value: NotReversibleTimeout; label: string }> = [
  { value: 'unlimited', label: 'Never' },
  { value: '1h', label: '1h' },
  { value: '30m', label: '30m' },
  { value: '15m', label: '15m' },
  { value: '10m', label: '10m' },
  { value: '5m', label: '5m' },
  { value: '1m', label: '1m' },
];

export const AUTOPILOT_LOOP_CAP_DEFAULT = 5;
export const AUTOPILOT_LOOP_CAP_MIN = 1;
export const AUTOPILOT_LOOP_CAP_MAX = 50;

export const PROSE_CLASSIFIER_OPTIONS: ReadonlyArray<{ value: ProseClassifierMode; label: string }> = [
  { value: 'asking_agent', label: 'The agent that asked (default)' },
  { value: 'named_agent', label: 'One agent for all' },
  { value: 'off', label: 'Off' },
];

export const QUESTION_AUTONOMY_OPTIONS: ReadonlyArray<{
  value: QuestionAutonomyLevel;
  label: string;
  shortLabel: string;
  hint: string;
}> = [
  {
    value: 'manual',
    label: 'Level 0 · Manual (default)',
    shortLabel: 'Manual',
    hint: 'Always halt and wait for you in Decisions with zero countdown and zero auto-answering.',
  },
  {
    value: 'auto_override',
    label: 'Level 1 · Auto-override (opt-in)',
    shortLabel: 'Auto + grace',
    hint: 'Pick an answer automatically and hold it for the grace window (10m default) so you can override before commit.',
  },
  {
    value: 'full_autopilot',
    label: 'Level 2 · Full autopilot (opt-in)',
    shortLabel: 'Full autopilot',
    hint: 'Commit immediately with zero grace wait; a question that is not reversible, or of a human-only category, still stops for you.',
  },
];

export const QUESTION_ANSWER_SOURCE_OPTIONS: ReadonlyArray<{
  value: QuestionAnswerSource;
  label: string;
  hint: string;
}> = [
  {
    value: 'recommendation',
    label: "Asking agent's recommendation (instant, 0 tokens)",
    hint: 'Uses the agent’s recommended option immediately; falls back to Orchestrator delegation when none exists.',
  },
  {
    value: 'orchestrator',
    label: 'Orchestrator review',
    hint: 'Always hands auto-answered questions to the Orchestrator to review and decide.',
  },
];

/** Non-permission question categories users can let the orchestrator decide (settings). */
export const DELEGATABLE_CATEGORIES: ReadonlyArray<{ id: string; label: string; hint: string }> = [
  { id: 'routine', label: 'Routine decisions', hint: 'Questions agents tag as routine (naming, small refactors).' },
];

export function isPending(q: Pick<Question, 'status'>): boolean {
  return q.status === 'open' || q.status === 'delegated';
}

/** True for Level 2 full_autopilot questions awaiting orchestrator fallback (never shown in Decisions). */
export function isSilentAutopilot(q: Pick<Question, 'status' | 'delegation'>): boolean {
  return (
    q.status === 'delegated' &&
    q.delegation?.autonomy_level === 'full_autopilot' &&
    q.delegation?.state !== 'failed'
  );
}

/** True for questions that were auto-decided (autopilot or orchestrator delegation) and appear in the Decisions Audit Log. */
export function isAutoDecision(q: Pick<Question, 'status' | 'answer' | 'delegation'>): boolean {
  const s = q.delegation?.state;
  if (s === 'decided' || s === 'delivered' || s === 'overridden') return true;
  return q.status === 'answered' && (q.answer?.by?.actor === 'orchestrator' || q.answer?.by?.actor === 'system');
}
