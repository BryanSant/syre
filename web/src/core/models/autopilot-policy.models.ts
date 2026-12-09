import type { ErrorKind } from './agent-chat.models';
import type { IssueKind } from './syre.models';
import { DecisionRouteTarget, QuestionSettings } from './question.models';

export type DispatchUnit = 'initiative' | 'epic' | 'issue';

export type RoutingStage = 'plan' | 'implement' | 'verify' | 'review' | 'orchestrate';
export type RoutingStrategy = 'priority_order' | 'load_balance_even' | 'best_on_machine';
export type RoutingOnExhaustion = 'fallback_to_next' | 'wait_for_reset';

export interface RoutingEntry {
  account_id?: string;
  agent?: string;
  model?: string;
  effort?: string;
}

export interface RoutingMatcher {
  kinds?: IssueKind[];
  labels?: string[];
  priority?: string[];
  epic_id?: string;
}

export interface RoutingRule {
  name?: string;
  match?: RoutingMatcher;
  pool: RoutingEntry[];
  strategy?: RoutingStrategy;
  on_exhaustion?: RoutingOnExhaustion;
}

export interface RoutingPolicy {
  stages?: Partial<Record<RoutingStage, RoutingRule[]>>;
}

/** The failure categories a recovery ladder can be set for (store.RecoveryCategories). */
export type RecoveryCategory = Extract<
  ErrorKind,
  'verify' | 'agent_error' | 'timeout' | 'oom' | 'disk_full' | 'usage_limit' | 'rate_limit' | 'auth' | 'model' | 'not_installed' | 'missing_tool' | 'prepare' | 'stalled'
>;

export type RecoveryAction =
  | 'retry_same'
  | 'switch_model_or_agent'
  | 'migrate_machine'
  | 'escalate_to_decisions'
  | 'give_up';

export interface RecoveryStep {
  action: RecoveryAction;
  max_attempts?: number;
}

export interface RecoveryPolicy {
  ladders?: Partial<Record<RecoveryCategory, RecoveryStep[]>>;
}

export interface AutopilotPolicyBundle {
  scope: 'fleet' | 'project';
  project_id?: string;
  project_name?: string;
  dispatch_unit: DispatchUnit;
  epic_affinity: boolean;
  routing_policy?: RoutingPolicy;
  recovery_policy: RecoveryPolicy;
  question_settings: QuestionSettings;
  project_question_autonomy?: string;
}

export interface AutopilotPolicyUpdate {
  dispatch_unit?: DispatchUnit | '';
  epic_affinity?: boolean;
  routing_policy?: RoutingPolicy;
  clear_routing_policy?: boolean;
  recovery_policy?: RecoveryPolicy;
  clear_recovery_policy?: boolean;
  question_settings?: QuestionSettings;
  project_question_autonomy?: string;
}

export const DISPATCH_UNIT_OPTIONS: ReadonlyArray<{ value: DispatchUnit; label: string; hint: string }> = [
  { value: 'initiative', label: 'Initiative', hint: 'Finish in-progress initiatives cleanly before spreading capacity.' },
  { value: 'epic', label: 'Epic (default)', hint: 'Finish in-progress epics together before picking up unrelated epics.' },
  { value: 'issue', label: 'Issue', hint: 'Always dispatch highest-priority ready issues globally.' },
];

export const ROUTING_STAGES: ReadonlyArray<{ id: RoutingStage; label: string }> = [
  { id: 'plan', label: 'Plan' },
  { id: 'implement', label: 'Implement' },
  { id: 'verify', label: 'Verify' },
  { id: 'review', label: 'Review' },
  { id: 'orchestrate', label: 'Orchestrate' },
];

export const ROUTING_STRATEGY_OPTIONS: ReadonlyArray<{ value: RoutingStrategy; label: string }> = [
  { value: 'priority_order', label: 'Priority order' },
  { value: 'load_balance_even', label: 'Load balance evenly' },
  { value: 'best_on_machine', label: 'Best on target machine' },
];

export const ROUTING_EXHAUSTION_OPTIONS: ReadonlyArray<{ value: RoutingOnExhaustion; label: string }> = [
  { value: 'fallback_to_next', label: 'Fallback to next' },
  { value: 'wait_for_reset', label: 'Wait for reset' },
];

export const RECOVERY_CATEGORIES: ReadonlyArray<{ id: RecoveryCategory; label: string; hint: string }> = [
  { id: 'verify', label: 'Verification failure', hint: 'Tests or verify command failed' },
  { id: 'agent_error', label: 'Agent error', hint: 'Unexpected agent exit or crash' },
  { id: 'timeout', label: 'Timeout', hint: 'A command or request timed out' },
  { id: 'oom', label: 'Out of memory', hint: 'Process killed due to memory limit' },
  { id: 'disk_full', label: 'Disk full', hint: 'Machine ran out of disk space' },
  { id: 'usage_limit', label: 'Usage limit', hint: 'Subscription usage window exhausted' },
  { id: 'rate_limit', label: 'Rate limit', hint: 'Provider throttled requests' },
  { id: 'auth', label: 'Authentication', hint: 'Agent login expired or missing' },
  { id: 'model', label: 'Model unavailable', hint: 'Requested model not found or unavailable' },
  { id: 'not_installed', label: 'Agent not installed', hint: 'Agent CLI missing on worker' },
  { id: 'missing_tool', label: 'Missing tool', hint: 'Required CLI tool not installed' },
  { id: 'prepare', label: 'Checkout prep', hint: "The repo's .syre/checkout.toml failed (prepare script or linked file)" },
  { id: 'stalled', label: 'Stalled', hint: 'No progress through the stall notes; the hub ended the attempt' },
];

export const RECOVERY_ACTION_OPTIONS: ReadonlyArray<{ value: RecoveryAction; label: string }> = [
  { value: 'retry_same', label: 'Retry same' },
  { value: 'switch_model_or_agent', label: 'Switch model / agent' },
  { value: 'migrate_machine', label: 'Migrate machine' },
  { value: 'escalate_to_decisions', label: 'Escalate to Decisions' },
  { value: 'give_up', label: 'Give up (fail)' },
];

export const DECISION_ROUTE_CATEGORIES: ReadonlyArray<{ id: string; label: string }> = [
  { id: 'implementation', label: 'Implementation' },
  { id: 'tooling', label: 'Tooling' },
  { id: 'testing', label: 'Testing' },
  { id: 'routine', label: 'Routine' },
  { id: 'architecture', label: 'Architecture' },
  { id: 'product', label: 'Product' },
  { id: 'risk', label: 'Risk' },
  { id: 'policy', label: 'Policy' },
];

export const DECISION_ROUTE_OPTIONS: ReadonlyArray<{ value: DecisionRouteTarget; label: string }> = [
  { value: 'local_recommendation', label: 'Local recommendation (0 tokens)' },
  { value: 'orchestrator', label: 'Orchestrator review' },
  { value: 'human_only', label: 'Human only (hard gate)' },
];
