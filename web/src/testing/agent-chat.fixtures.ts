/**
 * Fixtures shaped exactly like the Go protocol JSON (internal/protocol/agentchat.go):
 * snake_case tags, RFC 3339 times, omitempty fields left out. Used by specs and the
 * dev-only visual preview.
 */
import { AgentAccount, AgentApprovalMode, AgentChatEvent, ChatEventKind, FleetAccount } from '../core/models/agent-chat.models';

export const FIXTURE_WORKER_ID = 'w-bocamacmini';
export const FIXTURE_CHAT_ID = 'chat-1';

const CLAUDE_EFFORTS = [
  { id: 'low', label: 'Low', short: 'Low' },
  { id: 'medium', label: 'Medium', short: 'Med' },
  { id: 'high', label: 'High', short: 'High' },
  { id: 'xhigh', label: 'Extra high', short: 'XHigh' },
  { id: 'max', label: 'Max', short: 'Max' },
];

const CANONICAL_APPROVALS: AgentApprovalMode[] = [
  { id: 'plan', label: 'Plan', description: 'Read-only planning and exploration; no file edits or mutating commands.', risk: 1, icon: 'eye' },
  {
    id: 'ask',
    label: 'Ask',
    description: 'Strict human gate: asks before file edits and commands.',
    risk: 2,
    icon: 'shield',
  },
  {
    id: 'auto',
    label: 'Auto',
    description: "Claude's built-in auto mode: approves routine actions and asks on risky ones.",
    risk: 3,
    icon: 'shield-check',
  },
  {
    id: 'full-access',
    label: 'Full access',
    description: 'Auto-approve every tool request without asking.',
    risk: 4,
    icon: 'shield-alert',
  },
];

export function claudeAccount(over: Partial<AgentAccount> = {}): AgentAccount {
  return {
    id: 'claude',
    agent: 'claude',
    label: 'Claude',
    is_default: true,
    version: '2.3.1',
    auth: { state: 'ok', method: 'oauth', email: 'me@example.com' },
    plan: 'max',
    models: [
      {
        id: 'opus',
        display_name: 'Opus 5',
        description: 'Most capable for complex work',
        efforts: CLAUDE_EFFORTS,
        default_effort: 'high',
        context_tokens: 1000000,
      },
      {
        id: 'sonnet',
        display_name: 'Sonnet 5.5',
        description: 'Best for everyday tasks',
        is_default: true,
        efforts: CLAUDE_EFFORTS.slice(0, 4),
        default_effort: 'medium',
      },
      { id: 'haiku', display_name: 'Haiku 5', description: 'Fastest for quick answers' },
    ],
    models_source: 'discovered',
    default_model: 'sonnet',
    approval_modes: CANONICAL_APPROVALS,
    default_approval_mode: 'auto',
    usage: [
      { window: 'five_hour', used_percent: 42, resets_at: '2026-11-23T22:40:00Z', state: 'ok' },
      { window: 'seven_day', used_percent: 18, resets_at: '2026-11-28T09:00:00Z', state: 'ok' },
    ],
    checked_at: '2026-11-23T20:00:00Z',
    chat_supported: true,
    ...over,
  };
}

export function claude2Account(over: Partial<AgentAccount> = {}): AgentAccount {
  return claudeAccount({
    id: 'claude2',
    label: 'Claude 2',
    is_default: false,
    auth: { state: 'ok', method: 'long_lived_token' },
    // The user's real situation: weekly window exhausted.
    usage: [
      { window: 'five_hour', used_percent: 12, resets_at: '2026-11-23T23:40:00Z', state: 'ok' },
      { window: 'seven_day', used_percent: 100, resets_at: '2026-11-25T23:40:00Z', state: 'exhausted' },
    ],
    ...over,
  });
}

export function codexLoggedOut(over: Partial<AgentAccount> = {}): AgentAccount {
  return {
    id: 'codex',
    agent: 'codex',
    label: 'Codex',
    is_default: true,
    auth: {
      state: 'logged_out',
      detail: 'codex login status exited 1',
    },
    checked_at: '2026-11-23T20:00:00Z',
    chat_supported: true,
    ...over,
  };
}

/** Grok Build (grok 2.0): a merged Cursor plan, so Cursor's pools. */
export function grokAccount(over: Partial<AgentAccount> = {}): AgentAccount {
  return {
    id: 'grok',
    agent: 'grok',
    label: 'Grok',
    is_default: true,
    auth: { state: 'ok', method: 'oauth' },
    models: [
      { id: 'auto', display_name: 'Auto', description: 'Grok picks the model', is_default: true },
      { id: 'composer-2', display_name: 'Composer 2', description: 'Its own coding model' },
    ],
    default_model: 'auto',
    approval_modes: CANONICAL_APPROVALS,
    default_approval_mode: 'auto',
    plan: 'premium',
    usage: [
      { window: 'monthly', label: 'Plan total', used_percent: 41.5, resets_at: '2026-12-01T00:00:00Z', state: 'ok' },
      { window: 'monthly_cursor_models', label: 'Cursor Models', used_percent: 30, resets_at: '2026-12-01T00:00:00Z', state: 'ok' },
      { window: 'monthly_other_models', label: 'Other Models', used_percent: 82, resets_at: '2026-12-01T00:00:00Z', state: 'warning' },
    ],
    checked_at: '2026-11-23T20:00:00Z',
    chat_supported: true,
    ...over,
  };
}

/** Antigravity: a weekly and a 5-hour bucket per model group; an untouched group has no reset. */
export function agyAccount(over: Partial<AgentAccount> = {}): AgentAccount {
  return {
    id: 'agy',
    agent: 'agy',
    label: 'Antigravity',
    is_default: true,
    auth: { state: 'ok' },
    usage: [
      { window: 'seven_day_gemini', label: 'Gemini Models · weekly', used_percent: 13.7, resets_at: '2026-12-03T07:01:50Z', state: 'ok' },
      { window: 'five_hour_gemini', label: 'Gemini Models · 5-hour', used_percent: 0, resets_at: '2026-11-28T10:16:56Z', state: 'ok' },
      { window: 'seven_day_claude_gpt', label: 'Claude and GPT models · weekly', used_percent: 0, state: 'ok' },
    ],
    checked_at: '2026-11-28T05:00:00Z',
    chat_supported: true,
    ...over,
  };
}

/** Copilot: the monthly chat quota from its plan cache. */
export function copilotAccount(over: Partial<AgentAccount> = {}): AgentAccount {
  return {
    id: 'copilot',
    agent: 'copilot',
    label: 'Copilot',
    is_default: true,
    auth: { state: 'ok' },
    usage: [{ window: 'monthly_chat', label: 'Copilot Chat', used_percent: 30.1, resets_at: '2026-12-01T00:00:00Z', state: 'ok' }],
    checked_at: '2026-11-28T05:00:00Z',
    chat_supported: true,
    ...over,
  };
}

/** An account as the hub lists it, kept by workerId (online). */
export function fleetAccount(a: AgentAccount, workerId = FIXTURE_WORKER_ID, over: Partial<FleetAccount> = {}): FleetAccount {
  return { ...a, worker_id: workerId, worker_online: true, updated_at: a.checked_at, exhausted: false, ...over };
}

/** The fleet's subscriptions as GET /api/agents/accounts lists them (keeper: workerId). */
export function fleetAccounts(workerId = FIXTURE_WORKER_ID): FleetAccount[] {
  return [claudeAccount(), claude2Account(), codexLoggedOut(), grokAccount()].map((a) => fleetAccount(a, workerId));
}

let seq = 0;
export function resetSeq(n = 0): void {
  seq = n;
}

/** Builds one AgentChatEvent with an auto-incrementing seq. */
export function ev(kind: ChatEventKind, fields: Partial<AgentChatEvent> = {}): AgentChatEvent {
  seq++;
  return {
    chat_id: FIXTURE_CHAT_ID,
    turn_id: 't1',
    seq,
    kind,
    at: new Date(Date.UTC(2026, 10, 23, 20, 0, seq)).toISOString(),
    ...fields,
  };
}

/** A complete turn: thinking, streamed text, a tool call, a plan, the final message. */
export function sampleTurn(): AgentChatEvent[] {
  resetSeq();
  return [
    ev('session_ready', { turn_id: undefined, agent_session_id: 'sess-abc', model: 'sonnet', effort: 'medium', approval_mode: 'auto' }),
    ev('user_message', { text: 'Run the tests and fix failures' }),
    ev('status', { status: 'working' }),
    ev('thought_delta', { text: 'Let me look at ' }),
    ev('thought_delta', { text: 'the test suite.' }),
    ev('tool_call', {
      tool_call: { id: 'tc1', name: 'Bash', kind: 'execute', title: 'Run: go test ./...', status: 'running', input: '{"command":"go test ./..."}' },
    }),
    ev('tool_call', {
      tool_call: { id: 'tc1', name: 'Bash', status: 'completed', output: 'ok  \tsyre/internal\t0.42s' },
    }),
    ev('plan', {
      plan: [
        { text: 'Run tests', status: 'completed' },
        { text: 'Fix failures', status: 'in_progress' },
        { text: 'Commit', status: 'pending' },
      ],
    }),
    ev('message_delta', { message_id: 'm1', text: 'All tests ' }),
    ev('message_delta', { message_id: 'm1', text: 'pass.' }),
    ev('message', { message_id: 'm1', text: 'All tests pass. Want me to commit?' }),
    ev('usage', { usage: { input_tokens: 1200, output_tokens: 340, cache_read_tokens: 9000, cost_usd: 0.012 } }),
    ev('turn_end', { stop_reason: 'end_turn' }),
    ev('status', { status: 'done' }),
  ];
}
