import { beforeEach, describe, expect, it } from 'vitest';
import { FIXTURE_CHAT_ID, ev, resetSeq, sampleTurn } from '../../testing/agent-chat.fixtures';
import { applyEvents, emptyTranscript } from './chat-transcript';
import { duration, groupTurns, turnMarkdown, workSummary } from './chat-turns';

const items = (events = sampleTurn()) => applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events).items;

describe('groupTurns', () => {
  beforeEach(() => resetSeq());

  it('splits at each prompt and finds the final answer', () => {
    const [t] = groupTurns(items());
    expect(t.prompt?.text).toBe('Run the tests and fix failures');
    expect(t.work.map((i) => i.type)).toEqual(['thought', 'tool', 'plan']);
    expect(t.answer?.text).toContain('Want me to commit?');
    expect(t.done).toBe(true);
    expect(t.end?.usage?.input_tokens).toBe(1200);
    expect(t.toolCount).toBe(1);
  });

  it('starts a turn without a prompt after a turn ended (a background job woke the agent)', () => {
    const turns = groupTurns(
      items([
        ev('user_message', { turn_id: '', text: 'go' }),
        ev('message', { turn_id: '', message_id: 'm1', text: 'started' }),
        ev('turn_end', { turn_id: '' }),
        ev('notice', { turn_id: '', text: 'Background command "make" completed (exit code 0)' }),
        ev('message', { turn_id: '', message_id: 'm2', text: 'It passed.' }),
      ]),
    );
    expect(turns).toHaveLength(2);
    expect(turns[1].prompt).toBeUndefined();
    expect(turns[1].done).toBe(false);
    expect(turns[1].answer?.text).toBe('It passed.');
    expect(turns[1].answerStarted).toBe(true);
    expect(turns[0].key).not.toBe(turns[1].key);
  });

  it('extracts a streaming trailing assistant message into answer before turn_end, and moves it to work if tools follow', () => {
    const base = [
      ev('user_message', { turn_id: 't1', text: 'Investigate' }),
      ev('tool_call', { turn_id: 't1', tool_call: { id: 'c1', name: 'Read', kind: 'read', status: 'completed' } }),
      ev('message_delta', { turn_id: 't1', message_id: 'm1', text: 'Checking further…' }),
    ];
    const [streamingAnswer] = groupTurns(items(base));
    expect(streamingAnswer.done).toBe(false);
    expect(streamingAnswer.answerStarted).toBe(true);
    expect(streamingAnswer.answer?.text).toBe('Checking further…');
    expect(streamingAnswer.work.map((i) => i.type)).toEqual(['tool']);

    // Once another tool call arrives, the earlier prose becomes work narration and answer clears.
    const [backToWork] = groupTurns(
      items([
        ...base,
        ev('tool_call', { turn_id: 't1', tool_call: { id: 'c2', name: 'Bash', kind: 'execute', status: 'running' } }),
      ]),
    );
    expect(backToWork.answer).toBeUndefined();
    expect(backToWork.answerStarted).toBe(false);
    expect(backToWork.work.map((i) => i.type)).toEqual(['tool', 'assistant', 'tool']);
  });

  it('gives turns and prompts that share a turn id unique keys, the first keeping the plain one (SYR-7V5JW)', () => {
    const its = items(
      [1, 2, 3].flatMap((n) => [
        ev('user_message', { turn_id: 'same', text: `q${n}` }),
        ev('message', { turn_id: 'same', message_id: `m${n}`, text: `a${n}` }),
        ev('turn_end', { turn_id: 'same' }),
      ]),
    );
    const users = its.filter((i) => i.type === 'user').map((i) => i.key);
    expect(new Set(users).size).toBe(3);
    expect(users[0]).toBe('u:same');
    const turns = groupTurns(its);
    expect(turns).toHaveLength(3);
    expect(new Set(turns.map((t) => t.key)).size).toBe(3);
    expect(turns[0].key).toBe('turn:same');
    expect(new Set(its.map((i) => i.key)).size).toBe(its.length);
  });

  it('a page that starts mid-turn groups by turn id, and a turn that ended on work has no answer', () => {
    const turns = groupTurns(
      items([
        ev('message', { turn_id: 'x', message_id: 'm1', text: 'tail of x' }),
        ev('user_message', { turn_id: 'y', text: 'next' }),
        ev('tool_call', { turn_id: 'y', tool_call: { id: 'c', name: 'Bash', status: 'completed' } }),
        ev('turn_end', { turn_id: 'y', stop_reason: 'canceled' }),
      ]),
    );
    expect(turns.map((t) => t.turnId)).toEqual(['x', 'y']);
    expect(turns[0].done).toBe(true);
    expect(turns[1].answer).toBeUndefined();
    expect(turns[1].foldByDefault).toBe(false);
  });

  it('copies the assistant markdown of the turn, cleaned, without tools', () => {
    const [t] = groupTurns(items());
    expect(turnMarkdown(t)).toBe(t.answer!.text);
    expect(workSummary(t)).toBe('1 tool call · 11s');
    expect(duration('2026-01-01T00:00:00Z', '2026-01-01T01:02:03Z')).toBe('1h 2m');
    expect(duration('2026-01-01T00:00:00Z', '2026-01-01T00:00:00.5Z')).toBe('');
  });

  it('prefers worker duration_ms and splits working vs waiting time on turns', () => {
    const [t] = groupTurns(
      items([
        ev('user_message', { turn_id: 'tw', text: 'run', at: '2026-12-08T18:00:00Z' }),
        ev('tool_call', {
          turn_id: 'tw',
          at: '2026-12-08T18:00:01Z',
          tool_call: {
            id: 'tc1',
            name: 'Bash',
            status: 'completed',
            started_at: '2026-12-08T18:00:01Z',
            ended_at: '2026-12-08T18:00:06Z',
            duration_ms: 5000,
          },
        }),
        ev('message', { turn_id: 'tw', message_id: 'm1', text: 'done', at: '2026-12-08T18:01:00Z' }),
        ev('turn_end', {
          turn_id: 'tw',
          at: '2026-12-08T18:01:00Z',
          duration_ms: 60_000,
          wait_duration_ms: 20_000,
        }),
      ]),
    );
    expect(t.durationMs).toBe(60_000);
    expect(t.waitDurationMs).toBe(20_000);
    expect(workSummary(t)).toBe('1 tool call · 40s working · 20s waiting');
  });

  it('groups a pulse-initiated turn with leading notes and no user prompt, and keeps prepended notes out of tool work', () => {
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
      triggers: [{ kind: 'exec_finished' as const, summary: 'x-1 on box → completed' }],
    };
    const turns = groupTurns(
      items([
        ev('user_message', { turn_id: 't1', text: 'fix icon' }),
        ev('syre_note', { turn_id: 't1', text: '[Syre] Since your last turn:\n- paused box' }),
        ev('message', { turn_id: 't1', message_id: 'm1', text: 'fixed' }),
        ev('turn_end', { turn_id: 't1' }),
        ev('syre_note', { turn_id: 't2', text: '[SYRE PULSE | autopilot off | 18:48]', pulse }),
        ev('message', { turn_id: 't2', message_id: 'm2', text: 'No action needed.' }),
        ev('turn_end', { turn_id: 't2' }),
      ]),
    );
    expect(turns).toHaveLength(2);
    expect(turns[0].prompt?.text).toBe('fix icon');
    expect(turns[0].notes).toHaveLength(1);
    expect(turns[0].work).toHaveLength(0);

    expect(turns[1].prompt).toBeUndefined();
    expect(turns[1].notes).toHaveLength(1);
    expect(turns[1].notes[0].pulse).toEqual(pulse);
    expect(turns[1].work).toHaveLength(0);
    expect(turns[1].answer?.text).toBe('No action needed.');
  });

  it('groups consecutive Syre-started turns as turns of their own, each led by its note', () => {
    const turns = groupTurns(
      items([
        // A page that begins with a line of no turn: the note after it still starts a turn.
        ev('notice', { turn_id: '', text: 'Syre restarted box to update.' }),
        ev('syre_note', { turn_id: 'p1', text: '[SYRE PULSE | autopilot on | 14:32]', starts_turn: true }),
        ev('tool_call', { turn_id: 'p1', tool_call: { id: 'tc1', name: 'backlog', status: 'completed' } }),
        ev('message', { turn_id: 'p1', message_id: 'm1', text: 'Dispatched SYR-1.' }),
        // No turn_end (the turn was cut off): the next note alone closes it.
        ev('syre_note', { turn_id: 'p2', text: '[Syre] Since your last turn:\n- 14:40 User paused box', starts_turn: true }),
        // A note that goes with the running turn starts nothing.
        ev('syre_note', { turn_id: 'p2', text: '[Syre] wait_for: tests met at 14:41' }),
        ev('message', { turn_id: 'p2', message_id: 'm2', text: 'Paused work is waiting on you.' }),
        ev('turn_end', { turn_id: 'p2' }),
        ev('syre_note', { turn_id: 'p3', text: '[SYRE PULSE | autopilot on | 14:50]', starts_turn: true }),
      ]),
    );
    expect(turns.map((t) => t.turnId)).toEqual(['', 'p1', 'p2', 'p3']);
    expect(turns[0].notes).toHaveLength(0);
    expect(turns[0].work.map((i) => i.type)).toEqual(['notice']);

    expect(turns[1].prompt).toBeUndefined();
    expect(turns[1].notes.map((n) => n.text)).toEqual(['[SYRE PULSE | autopilot on | 14:32]']);
    expect(turns[1].work.map((i) => i.type)).toEqual(['tool']);
    expect(turns[1].answer?.text).toBe('Dispatched SYR-1.');
    expect(turns[1].done).toBe(true);

    expect(turns[2].prompt).toBeUndefined();
    expect(turns[2].notes).toHaveLength(2);
    expect(turns[2].notes[0].startsTurn).toBe(true);
    expect(turns[2].notes[1].startsTurn).toBeUndefined();
    expect(turns[2].work).toHaveLength(0);
    expect(turns[2].answer?.text).toBe('Paused work is waiting on you.');
    expect(turns[2].end).toBeDefined();

    expect(turns[3].notes).toHaveLength(1);
    expect(turns[3].done).toBe(false);
    expect(new Set(turns.map((t) => t.key)).size).toBe(4);
  });
});
