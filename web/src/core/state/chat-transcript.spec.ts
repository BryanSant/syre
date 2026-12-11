import { beforeEach, describe, expect, it } from 'vitest';
import { FIXTURE_CHAT_ID, ev, resetSeq, sampleTurn } from '../../testing/agent-chat.fixtures';
import {
  AssistantItem,
  ElicitationItem,
  ErrorItem,
  ThoughtItem,
  ToolItem,
  TranscriptState,
  TurnEndItem,
  addPendingUser,
  applyEvent,
  applyEvents,
  emptyTranscript,
  endsWithQuestion,
  isChatStatus,
  markAnswering,
  pendingElicitations,
  refoldItems,
  removePendingUser,
  transcriptText,
} from './chat-transcript';

function run(events = sampleTurn()): TranscriptState {
  return applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events);
}

function ofType<T>(s: TranscriptState, type: string): T[] {
  return s.items.filter((i) => i.type === type) as T[];
}

describe('transcript reducer', () => {
  beforeEach(() => resetSeq());

  it('builds a full turn: user, thinking, tool card, plan, final message, usage at the end', () => {
    const s = run();
    expect(s.items.map((i) => i.type)).toEqual(['user', 'thought', 'tool', 'plan', 'assistant', 'turn_end']);
    expect(s.model).toBe('sonnet');
    expect(s.agentSessionId).toBe('sess-abc');
    expect(s.status).toBe('done');
    expect(s.lastSeq).toBe(14);
    const end = ofType<TurnEndItem>(s, 'turn_end')[0];
    expect(end.usage).toEqual({ input_tokens: 1200, output_tokens: 340, cache_read_tokens: 9000, cost_usd: 0.012 });
    expect(end.repliedWithQuestion).toBe(true);
  });

  it('shows a notice as its own line, neither a message nor an error', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('notice', { text: 'This side conversation restarted from the agent\'s current conversation.' }),
      ev('notice', {}),
    ]);
    expect(s.items).toHaveLength(1);
    expect(s.items[0]).toMatchObject({ type: 'notice', text: expect.stringContaining('restarted') });
    expect(s.status).not.toBe('failed');
  });

  it('shows a machine switch as a notice with its summary', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('machine_switched', { text: 'Moved from desk to mini-pc: 2 checkouts restored, session moved.' }),
    ]);
    expect(s.items).toEqual([expect.objectContaining({ type: 'notice', text: expect.stringContaining('Moved from desk') })]);
  });

  it('streams message_delta text and replaces it with the final message', () => {
    const events = sampleTurn();
    let s = emptyTranscript(FIXTURE_CHAT_ID);
    s = applyEvents(s, events.slice(0, 10)); // through both deltas
    const live = ofType<AssistantItem>(s, 'assistant')[0];
    expect(live.text).toBe('All tests pass.');
    expect(live.streaming).toBe(true);
    expect(s.status).toBe('working');
    s = applyEvent(s, events[10]);
    const final = ofType<AssistantItem>(s, 'assistant');
    expect(final).toHaveLength(1);
    expect(final[0].text).toBe('All tests pass. Want me to commit?');
    expect(final[0].streaming).toBe(false);
  });

  it('coalesces thought_delta into one collapsible thought that closes when output starts', () => {
    const events = sampleTurn();
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events.slice(0, 5));
    let th = ofType<ThoughtItem>(s, 'thought');
    expect(th).toHaveLength(1);
    expect(th[0].text).toBe('Let me look at the test suite.');
    expect(th[0].streaming).toBe(true);
    s = applyEvent(s, events[5]); // tool call
    th = ofType<ThoughtItem>(s, 'thought');
    expect(th[0].streaming).toBe(false);
  });

  it('updates a tool card in place by id and keeps earlier fields', () => {
    const events = sampleTurn();
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events.slice(0, 6));
    expect(s.subtitle).toBe('Run: go test ./...');
    expect(ofType<ToolItem>(s, 'tool')[0].call.status).toBe('running');
    s = applyEvent(s, events[6]);
    const tools = ofType<ToolItem>(s, 'tool');
    expect(tools).toHaveLength(1);
    expect(tools[0].call).toMatchObject({
      id: 'tc1',
      kind: 'execute',
      title: 'Run: go test ./...',
      status: 'completed',
      input: '{"command":"go test ./..."}',
      output: 'ok  \tsyre/internal\t0.42s',
    });
    expect(s.subtitle).toBe('');
  });

  it('replaces the plan of a turn instead of appending', () => {
    let s = run();
    s = applyEvent(s, ev('plan', { plan: [{ text: 'Run tests', status: 'completed' }, { text: 'Fix failures', status: 'completed' }] }));
    const plans = s.items.filter((i) => i.type === 'plan');
    expect(plans).toHaveLength(1);
  });

  it('ignores replayed events (seq <= lastSeq) after reconnect catch-up', () => {
    const events = sampleTurn();
    const once = run(events);
    const twice = applyEvents(once, events);
    expect(twice).toBe(once);
  });

  it('keeps an optimistic user message until the hub echoes it, and can roll it back', () => {
    let s = addPendingUser(emptyTranscript(FIXTURE_CHAT_ID), 't9', 'hello');
    expect(s.status).toBe('working');
    expect(s.items[0]).toMatchObject({ type: 'user', pending: true, text: 'hello' });
    expect(removePendingUser(s, 't9').items).toHaveLength(0);
    s = applyEvent(s, ev('user_message', { turn_id: 't9', text: 'hello' }));
    expect(s.items).toHaveLength(1);
    expect(s.items[0]).toMatchObject({ type: 'user', text: 'hello' });
    expect((s.items[0] as { pending?: boolean }).pending).toBeUndefined();
  });

  it('replaces the optimistic prompt even when the hub assigned a different turn id', () => {
    // Seen live: the prompt appeared twice because the echoed user_message had another turn id.
    let s = addPendingUser(emptyTranscript(FIXTURE_CHAT_ID), 'client-turn', 'what is the capital of France?');
    s = applyEvent(s, ev('user_message', { turn_id: 'hub-turn', text: 'what is the capital of France?' }));
    expect(s.items.filter((i) => i.type === 'user')).toHaveLength(1);
  });

  it('takes agent CLI wrappers out of a prompt: a task notification becomes a notice (SYR-BBFEJ)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', {
        turn_id: 't1',
        text: 'Run the tests\n<system-reminder>\nplan mode\n</system-reminder>',
      }),
      ev('user_message', {
        turn_id: 't2',
        text: '<task-notification>\n<status>completed</status>\n<summary>Background command "make" completed (exit code 0)</summary>\n</task-notification>',
      }),
    ]);
    expect(s.items.map((i) => i.type)).toEqual(['user', 'notice']);
    expect(s.items[0]).toMatchObject({ text: 'Run the tests' });
    expect(s.items[1]).toMatchObject({ text: 'Background command "make" completed (exit code 0)' });
  });

  it('shows the event attachments as file chips', () => {
    const s = applyEvent(emptyTranscript(FIXTURE_CHAT_ID), ev('user_message', { text: 'see file', attachments: ['/tmp/x/a.png'] }));
    expect(s.items[0]).toMatchObject({ text: 'see file', files: ['/tmp/x/a.png'] });
  });

  it('keeps has_detail from whichever of a tool call’s events carries it (SYR-3K9GB)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'e1', name: 'Edit', kind: 'edit', status: 'running' } }),
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'e1', name: 'Edit', status: 'completed', has_detail: true } }),
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'e1', name: 'Edit', status: 'completed', output: 'ok' } }),
    ]);
    expect(ofType<ToolItem>(s, 'tool')[0].call.has_detail).toBe(true);
  });

  describe('elicitation lifecycle', () => {
    const permission = () =>
      ev('elicitation', {
        elicitation: {
          id: 'el1',
          kind: 'permission',
          title: 'Run rm -rf build?',
          tool_call: { id: 'tc9', name: 'Bash', kind: 'execute', title: 'Run: rm -rf build' },
          options: [
            { id: 'allow_once', label: 'Allow once', kind: 'allow_once' },
            { id: 'allow_always', label: 'Always allow', kind: 'allow_always' },
            { id: 'reject_once', label: 'Deny', kind: 'reject_once' },
          ],
        },
      });

    it('pending -> awaiting_decision, answering, resolved -> working', () => {
      let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [ev('status', { status: 'working' }), permission()]);
      expect(s.status).toBe('awaiting_decision');
      expect(pendingElicitations(s)).toHaveLength(1);
      s = markAnswering(s, 'el1', 'Allow once');
      const el = ofType<ElicitationItem>(s, 'elicitation')[0];
      expect(el.state).toBe('answering');
      expect(el.answer).toBe('Allow once');
      s = applyEvent(s, ev('elicitation_resolved', { elicitation: { id: 'el1', kind: 'permission', title: '' } }));
      expect(ofType<ElicitationItem>(s, 'elicitation')[0].state).toBe('resolved');
      expect(s.status).toBe('working');
      expect(pendingElicitations(s)).toHaveLength(0);
    });

    it('expires a still-pending elicitation when its turn ends', () => {
      let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [permission()]);
      s = applyEvent(s, ev('turn_end', { stop_reason: 'canceled' }));
      expect(ofType<ElicitationItem>(s, 'elicitation')[0].state).toBe('expired');
      expect(s.status).toBe('canceled');
    });
  });

  describe('errors', () => {
    const kinds: Array<[string, Record<string, unknown>]> = [
      ['usage_limit', { message: 'limit reached', window: 'seven_day', resets_at: '2026-11-25T23:40:00Z' }],
      ['auth', { message: 'OAuth token has expired' }],
      ['exit', { message: 'claude exited', exit_code: 1, stderr: 'boom' }],
      ['rate_limit', { message: 'overloaded', retryable: true }],
      ['not_installed', { message: 'grok not found' }],
      ['model', { message: 'unknown model' }],
      ['protocol', { message: 'bad json' }],
      ['other', { message: 'something' }],
    ];
    for (const [kind, extra] of kinds) {
      it(`a ${kind} error fails the turn and adds an error card`, () => {
        let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
          ev('status', { status: 'working' }),
          ev('message_delta', { message_id: 'm1', text: 'partial' }),
        ]);
        s = applyEvent(s, ev('error', { error: { kind, ...extra } as never }));
        expect(s.status).toBe('failed');
        const errs = ofType<ErrorItem>(s, 'error');
        expect(errs).toHaveLength(1);
        expect(errs[0].error.kind).toBe(kind);
        expect(ofType<AssistantItem>(s, 'assistant')[0].streaming).toBe(false);
      });
    }

    it('a timeout keeps the turn working (the engine is still alive)', () => {
      let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [ev('status', { status: 'working' })]);
      s = applyEvent(s, ev('error', { error: { kind: 'timeout', message: 'no progress for 10m' } }));
      expect(s.status).toBe('working');
      expect(ofType<ErrorItem>(s, 'error')[0].error.kind).toBe('timeout');
    });
  });

  it('usage that arrives after turn_end attaches to the turn', () => {
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [ev('message', { message_id: 'm', text: 'ok.' }), ev('turn_end', { stop_reason: 'end_turn' })]);
    s = applyEvent(s, ev('usage', { usage: { input_tokens: 5, output_tokens: 6 } }));
    expect(ofType<TurnEndItem>(s, 'turn_end')[0].usage).toEqual({ input_tokens: 5, output_tokens: 6 });
    expect(ofType<TurnEndItem>(s, 'turn_end')[0].repliedWithQuestion).toBe(false);
  });

  it('records rate_limit state from the stream', () => {
    const s = applyEvent(emptyTranscript(FIXTURE_CHAT_ID), ev('rate_limit', { rate_limit: { window: 'five_hour', used_percent: 85, state: 'warning' } }));
    expect(s.rateLimit?.used_percent).toBe(85);
  });

  it('detects questions through trailing markdown', () => {
    expect(endsWithQuestion('Should I commit?')).toBe(true);
    expect(endsWithQuestion('Should I **commit?**')).toBe(true);
    expect(endsWithQuestion('Done.')).toBe(false);
  });

  it('tracks start, end, and duration across spanned activities', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('thought_delta', { text: 'plan', at: '2026-12-08T18:00:00Z' }),
      ev('thought_delta', { text: 'ning', at: '2026-12-08T18:00:03Z' }),
      ev('tool_call', {
        at: '2026-12-08T18:00:04Z',
        tool_call: { id: 'tc1', name: 'Bash', status: 'running', started_at: '2026-12-08T18:00:04Z' },
      }),
      ev('tool_call', {
        at: '2026-12-08T18:00:09Z',
        tool_call: {
          id: 'tc1',
          name: 'Bash',
          status: 'completed',
          started_at: '2026-12-08T18:00:04Z',
          ended_at: '2026-12-08T18:00:09Z',
          duration_ms: 5000,
        },
      }),
      ev('elicitation', {
        at: '2026-12-08T18:00:10Z',
        elicitation: { id: 'el1', kind: 'permission', title: 'Run test' },
      }),
      ev('elicitation_resolved', {
        at: '2026-12-08T18:00:25Z',
        duration_ms: 15_000,
        elicitation: { id: 'el1', kind: 'permission', title: '' },
      }),
      ev('message_delta', { message_id: 'm1', text: 'All ', at: '2026-12-08T18:00:26Z' }),
      ev('message', { message_id: 'm1', text: 'All good.', at: '2026-12-08T18:00:28Z' }),
      ev('turn_end', {
        stop_reason: 'end_turn',
        at: '2026-12-08T18:00:29Z',
        duration_ms: 29_000,
        wait_duration_ms: 15_000,
      }),
    ]);

    const thought = ofType<ThoughtItem>(s, 'thought')[0];
    expect(thought.at).toBe('2026-12-08T18:00:00Z');
    expect(thought.endedAt).toBe('2026-12-08T18:00:03Z');

    const tool = ofType<ToolItem>(s, 'tool')[0];
    expect(tool.at).toBe('2026-12-08T18:00:04Z');
    expect(tool.endedAt).toBe('2026-12-08T18:00:09Z');
    expect(tool.durationMs).toBe(5000);

    const el = ofType<ElicitationItem>(s, 'elicitation')[0];
    expect(el.at).toBe('2026-12-08T18:00:10Z');
    expect(el.endedAt).toBe('2026-12-08T18:00:25Z');
    expect(el.durationMs).toBe(15_000);

    const msg = ofType<AssistantItem>(s, 'assistant')[0];
    expect(msg.at).toBe('2026-12-08T18:00:26Z');
    expect(msg.endedAt).toBe('2026-12-08T18:00:28Z');

    const end = ofType<TurnEndItem>(s, 'turn_end')[0];
    expect(end.durationMs).toBe(29_000);
    expect(end.waitDurationMs).toBe(15_000);
  });
});

describe('refolding a moved window (SYR-HXACJ)', () => {
  beforeEach(() => resetSeq());

  it('rebuilds items from the resident events, keeping the header and local marks', () => {
    const events = [
      ev('user_message', { text: 'first' }),
      ev('elicitation', { elicitation: { id: 'el1', kind: 'question', title: 'Which?' } }),
      ev('error', { error: { kind: 'timeout', message: 'slow' } }),
      ev('user_message', { turn_id: 't2', text: 'second' }),
    ];
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events);
    s = markAnswering(s, 'el1', 'A');
    s = { ...s, items: s.items.map((i) => (i.type === 'error' ? { ...i, dismissed: true } : i)) };
    s = addPendingUser(s, 't3', 'third');

    // The first event was paged out; the window follows the tail.
    const r = refoldItems(s, events.slice(1), true);
    expect(r.lastSeq).toBe(s.lastSeq);
    expect(r.status).toBe(s.status);
    expect(r.items.map((i) => i.type)).toEqual(['elicitation', 'error', 'user', 'user']);
    expect(r.items[0]).toMatchObject({ state: 'answering', answer: 'A' });
    expect(r.items[1]).toMatchObject({ dismissed: true });
    expect(r.items[3]).toMatchObject({ text: 'third', pending: true });
    // Away from the tail, a pending prompt is not shown in the middle of old history.
    expect(refoldItems(s, events.slice(0, 2), false).items.some((i) => i.type === 'user' && i.pending)).toBe(false);
  });

  it('formats a conversation as text for Copy', () => {
    const text = transcriptText(run().items);
    expect(text).toContain('You:\nRun the tests and fix failures');
    expect(text).toContain('[tool] Run: go test ./...');
    expect(text).toContain('Agent:\nAll tests pass. Want me to commit?');
    expect(transcriptText([])).toBe('');
  });

  it('merges tool call exit_code including zero without clobbering it (SYR-QYAA4)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', { tool_call: { id: 't1', name: 'exec', kind: 'execute', status: 'running', input: 'echo ok' } }),
      ev('tool_call', { tool_call: { id: 't1', name: 'exec', status: 'completed', output: 'ok', exit_code: 0 } }),
      ev('tool_call', { tool_call: { id: 't1', name: 'exec', status: 'completed' } }),
      ev('tool_call', { tool_call: { id: 't2', name: 'exec', kind: 'execute', status: 'failed', output: 'err', exit_code: 3 } }),
    ]);
    const tools = s.items.filter((i) => i.type === 'tool');
    expect(tools[0].call.exit_code).toBe(0);
    expect(tools[1].call.exit_code).toBe(3);
  });

  it('keeps the original tool name when a later result has an empty or fallback name (SYR-CR4RZ)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', { tool_call: { id: 't1', name: 'Bash', kind: 'execute', title: 'Run tests', status: 'running', input: '{"command":"go test"}' } }),
      ev('tool_call', { tool_call: { id: 't1', name: '', status: 'completed', output: 'ok' } }),
      ev('tool_call', { tool_call: { id: 't2', name: 'Read', kind: 'read', title: 'Read main.go', status: 'running' } }),
      ev('tool_call', { tool_call: { id: 't2', name: 'tool', status: 'completed', output: 'package main' } }),
      ev('tool_call', { tool_call: { id: 't3', name: '', status: 'completed', output: 'orphan' } }),
    ]);
    const tools = s.items.filter((i) => i.type === 'tool');
    expect(tools[0].call).toMatchObject({ id: 't1', name: 'Bash', kind: 'execute', title: 'Run tests', status: 'completed', output: 'ok' });
    expect(tools[1].call).toMatchObject({ id: 't2', name: 'Read', kind: 'read', title: 'Read main.go', status: 'completed', output: 'package main' });
    expect(transcriptText([tools[2]]).trim()).toBe('[tool] tool');
  });

  it('nests sub-agent tool calls under their parent card instead of mixing into the parent turn (SYR-YY6DS)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 't1', text: 'Check the repo' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'agent-1', name: 'Agent', kind: 'think', title: 'Agent: Inspect files', status: 'running', input: '{"description":"Inspect files","prompt":"List files"}' },
      }),
      ev('thought_delta', { turn_id: 't1', parent_tool_call_id: 'agent-1', text: 'Sub-agent thinking' }),
      ev('message_delta', { turn_id: 't1', parent_tool_call_id: 'agent-1', text: 'Sub-agent chatter' }),
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'agent-1',
        tool_call: { id: 'sub-1', name: 'Bash', kind: 'execute', title: 'Run: ls', status: 'running', input: '{"command":"ls"}' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'agent-1',
        tool_call: { id: 'sub-1', name: 'Bash', status: 'completed', output: 'a.go\nb.go' },
      }),
      // Nested sub-agent inside agent-1, plus an update that omits parent_tool_call_id.
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'agent-1',
        tool_call: { id: 'agent-2', name: 'Task', kind: 'think', title: 'Agent: Inner', status: 'running' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'agent-2',
        tool_call: { id: 'sub-2', name: 'Read', kind: 'read', title: 'Read: a.go', status: 'running' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'sub-2', name: 'Read', status: 'completed', output: 'package a' },
      }),
      // Sub-agent permission prompt still surfaces at top level.
      ev('elicitation', {
        turn_id: 't1',
        parent_tool_call_id: 'agent-1',
        elicitation: { id: 'el-sub', kind: 'permission', title: 'Sub-agent asks: Allow Write?' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'agent-1', name: 'Agent', status: 'completed', output: 'Found 2 files.' },
      }),
    ]);

    const tools = s.items.filter((i) => i.type === 'tool');
    expect(tools).toHaveLength(1);
    expect(tools[0].call.id).toBe('agent-1');
    expect(tools[0].children?.map((c) => c.call.id)).toEqual(['sub-1', 'agent-2']);
    expect(tools[0].children?.[0].call).toMatchObject({ status: 'completed', output: 'a.go\nb.go' });
    expect(tools[0].children?.[1].children?.map((c) => c.call.id)).toEqual(['sub-2']);
    expect(tools[0].children?.[1].children?.[0].call).toMatchObject({ status: 'completed', output: 'package a' });
    // Sub-agent chatter did not leak into top-level thoughts or assistant messages.
    expect(s.items.some((i) => i.type === 'thought' || i.type === 'assistant')).toBe(false);
    // Sub-agent elicitation stays pending at the top level.
    expect(pendingElicitations(s).map((e) => e.elicitation.id)).toEqual(['el-sub']);
  });

  it('keeps an orphaned child tool call visible when its parent is paged out, and cancels running children on turn_end (SYR-YY6DS)', () => {
    const orphan = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'missing-parent',
        tool_call: { id: 'sub-orphan', name: 'Read', kind: 'read', status: 'completed', output: 'hi' },
      }),
    ]);
    expect(orphan.items.filter((i) => i.type === 'tool').map((t) => t.call.id)).toEqual(['sub-orphan']);

    const cancelled = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'p1', name: 'Agent', kind: 'think', status: 'running' } }),
      ev('tool_call', { turn_id: 't1', parent_tool_call_id: 'p1', tool_call: { id: 'c1', name: 'Bash', kind: 'execute', status: 'running' } }),
      ev('turn_end', { turn_id: 't1', stop_reason: 'canceled' }),
    ]);
    const parent = cancelled.items.find((i) => i.type === 'tool');
    expect(parent?.call.status).toBe('canceled');
    expect(parent?.children?.[0].call.status).toBe('canceled');
  });

  it('merges image references on tool calls and assistant messages without duplicating (SYR-5FQ0H)', () => {
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'r1', name: 'Read', kind: 'read', status: 'running', input: '{"file_path":"/work/repo/shot.png"}', paths: ['/work/repo/shot.png'] },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: {
          id: 'r1',
          name: 'Read',
          kind: 'read',
          status: 'completed',
          images: [{ path: '/work/repo/shot.png', media_type: 'image/png', name: 'shot.png' }],
        },
      }),
      ev('message_delta', {
        turn_id: 't1',
        message_id: 'm1',
        text: 'Preview: ',
        images: [{ id: 'img1', media_type: 'image/png', name: 'acp.png' }],
      }),
      ev('message', {
        turn_id: 't1',
        message_id: 'm1',
        text: 'Preview: done',
        images: [{ id: 'img1', media_type: 'image/png', name: 'acp.png' }],
      }),
    ]);
    const tool = s.items.find((i) => i.type === 'tool');
    expect(tool?.call.images).toEqual([{ path: '/work/repo/shot.png', media_type: 'image/png', name: 'shot.png' }]);
    const msg = s.items.find((i) => i.type === 'assistant');
    expect(msg?.images).toEqual([{ id: 'img1', media_type: 'image/png', name: 'acp.png' }]);
  });

  it('keeps working status on session_ready when a pending user prompt is waiting', () => {
    // Without a pending prompt, session_ready transitions starting -> idle.
    const idle = applyEvent(emptyTranscript(FIXTURE_CHAT_ID, 'starting'), ev('session_ready', { agent_session_id: 's1' }));
    expect(idle.status).toBe('idle');

    // With a pending user prompt, session_ready transitions starting -> working so the spinner never blinks off.
    let active = addPendingUser(emptyTranscript(FIXTURE_CHAT_ID, 'idle'), 't-new', 'hello');
    active = applyEvent(active, ev('status', { status: 'starting' }));
    expect(active.status).toBe('starting');
    active = applyEvent(active, ev('session_ready', { agent_session_id: 's2' }));
    expect(active.status).toBe('working');
  });

  it('refoldItems deduplicates pending user prompts already echoed in the fetched tail', () => {
    const first = ev('user_message', { turn_id: 't1', text: 'repeat' });
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [first]);
    s = addPendingUser(s, 't2', 'repeat');

    // Before the hub echoes t2, refolding at tail keeps the pending prompt alongside the older same-text prompt.
    const beforeEcho = refoldItems(s, [first], true);
    expect(beforeEcho.items.filter((i) => i.type === 'user')).toHaveLength(2);
    expect(beforeEcho.items.at(-1)).toMatchObject({ type: 'user', turnId: 't2', pending: true });

    // Once the fetched tail already includes t2 (same turnId), refoldItems does not duplicate it.
    const echoedSameId = ev('user_message', { turn_id: 't2', text: 'repeat' });
    const afterSameId = refoldItems(s, [first, echoedSameId], true);
    expect(afterSameId.items.filter((i) => i.type === 'user')).toHaveLength(2);
    expect(afterSameId.items.some((i) => i.type === 'user' && i.pending)).toBe(false);

    // Even if the hub assigned a different turn id at a newer seq, refoldItems does not duplicate it.
    const echoedNewId = ev('user_message', { turn_id: 'hub-t2', text: 'repeat' });
    const afterNewId = refoldItems(s, [first, echoedNewId], true);
    expect(afterNewId.items.filter((i) => i.type === 'user')).toHaveLength(2);
    expect(afterNewId.items.some((i) => i.type === 'user' && i.pending)).toBe(false);
  });
});

describe('chat statuses', () => {
  beforeEach(() => resetSeq());

  it('knows ready and dormant, so a detached chat shows as dormant', () => {
    expect(isChatStatus('ready')).toBe(true);
    expect(isChatStatus('dormant')).toBe(true);
    expect(isChatStatus('bogus')).toBe(false);
    expect(isChatStatus('toString')).toBe(false);
    const s = applyEvent(emptyTranscript(FIXTURE_CHAT_ID, 'done'), ev('status', { status: 'dormant' }));
    expect(s.status).toBe('dormant');
  });

  it("puts a sub-agent's message and tool call seqs on the card it ran under, so find lands on it (F9)", () => {
    const events = [
      ev('user_message', { turn_id: 't1', text: 'Check' }),
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'agent-1', name: 'Agent', status: 'running' } }),
      ev('tool_call', { turn_id: 't1', parent_tool_call_id: 'agent-1', tool_call: { id: 'agent-2', name: 'Task', status: 'running' } }),
      ev('tool_call', { turn_id: 't1', parent_tool_call_id: 'agent-2', tool_call: { id: 'sub-2', name: 'Read', status: 'running' } }),
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'sub-2', name: 'Read', status: 'completed', output: 'needle' } }),
      ev('message', { turn_id: 't1', parent_tool_call_id: 'agent-2', text: 'found the needle' }),
    ];
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events);
    const card = s.items.find((i) => i.type === 'tool') as ToolItem;
    expect(card.call.id).toBe('agent-1');
    expect(card.seqs).toEqual([2, 3, 4, 5, 6]);
    expect(s.items.filter((i) => i.type === 'assistant')).toHaveLength(0);
  });

  it('folds syre_note with a structured BoardPulse into a SyreNoteItem and skips fork history preambles', () => {
    const pulse = {
      autopilot_state: 'off' as const,
      time: '18:48',
      fleet_up: 10,
      fleet_total: 10,
      ready: 0,
      dispatchable: 0,
      running: 0,
      awaiting_decision: 0,
      review: 0,
      triggers: [{ kind: 'exec_finished' as const, summary: 'x-1 on bocabox-1 → completed after 5m' }],
    };
    const s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('syre_note', { turn_id: 't1', text: '<syre-session-history chat="c1">\n--- turn 1\n</syre-session-history>' }),
      ev('syre_note', { turn_id: 't2', text: '[SYRE PULSE | autopilot off | 18:48]\nFleet: 10/10 up', pulse }),
      ev('syre_note', { turn_id: 't3', text: '[Syre] Since your last turn:\n- 18:50 User paused bocabox-1' }),
    ]);
    expect(s.items).toHaveLength(2);
    expect(s.items[0].type).toBe('syre_note');
    if (s.items[0].type === 'syre_note') {
      expect(s.items[0].pulse).toEqual(pulse);
      expect(s.items[0].seqs).toEqual([2]);
    }
    expect(s.items[1].type).toBe('syre_note');
    if (s.items[1].type === 'syre_note') {
      expect(s.items[1].pulse).toBeUndefined();
      expect(s.items[1].text).toContain('User paused bocabox-1');
    }
    const plain = transcriptText(s.items);
    expect(plain).toContain('[pulse] [SYRE PULSE | autopilot off | 18:48]');
    expect(plain).toContain('[syre] [Syre] Since your last turn:');
  });

  it('starts a turn at the note of a turn Syre started: the chat is working, and what follows is that turn\'s', () => {
    let s = applyEvents(emptyTranscript(FIXTURE_CHAT_ID, 'idle'), [
      ev('user_message', { turn_id: 't1', text: 'go' }),
      ev('turn_end', { turn_id: 't1' }),
      ev('status', { turn_id: '', status: 'idle' }),
      // A note with no mark starts nothing.
      ev('syre_note', { turn_id: 't1', text: '[Syre] steered in' }),
    ]);
    expect(s.status).toBe('idle');
    expect(s.currentTurnId).toBe('t1');
    s = applyEvents(s, [
      ev('syre_note', { turn_id: 't2', text: '[SYRE PULSE | autopilot on | 14:32]', starts_turn: true }),
      ev('notice', { turn_id: '', text: 'Syre moved this chat.' }),
    ]);
    expect(s.status).toBe('working');
    expect(s.currentTurnId).toBe('t2');
    const note = s.items.at(-2);
    expect(note?.type === 'syre_note' && note.startsTurn).toBe(true);
    expect(s.items.at(-1)?.turnId).toBe('t2');
  });
});
