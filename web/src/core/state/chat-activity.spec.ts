import { beforeEach, describe, expect, it } from 'vitest';
import { FIXTURE_CHAT_ID, ev, resetSeq } from '../../testing/agent-chat.fixtures';
import { applyEvents, emptyTranscript } from './chat-transcript';
import { groupTurns } from './chat-turns';
import {
  activityCountLabel,
  activitySteps,
  clampThinkingLines,
  humanizeToolCall,
  humanizeToolName,
  isPromotedItem,
  summarizeTurnActivity,
} from './chat-activity';

const items = (events: ReturnType<typeof ev>[]) => applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events).items;

describe('chat-activity', () => {
  beforeEach(() => resetSeq());

  it('humanizes raw tool names and MCP identifiers', () => {
    expect(humanizeToolName('mcp__syre__fleet_status')).toBe('Fleet status');
    expect(humanizeToolName('mcp_syre_manage_work')).toBe('Manage work');
    expect(humanizeToolName('github.list_pull_requests')).toBe('List pull requests');
    expect(humanizeToolName('readFile')).toBe('Read file');
  });

  it('humanizes tool calls by shape and running vs completed tense', () => {
    expect(
      humanizeToolCall({
        id: '1',
        name: 'Read',
        kind: 'read',
        status: 'running',
        input: JSON.stringify({ file_path: '/src/app/chat-transcript.component.ts' }),
      }),
    ).toMatchObject({
      label: 'Reading chat-transcript.component.ts',
      category: 'read',
      icon: 'file',
      status: 'running',
    });

    expect(
      humanizeToolCall({
        id: '2',
        name: 'Bash',
        kind: 'execute',
        status: 'completed',
        input: JSON.stringify({ command: 'cd web && npx vitest run' }),
        output: 'ok',
        exit_code: 0,
      }),
    ).toMatchObject({
      label: 'Ran npx vitest run',
      category: 'shell',
      icon: 'shell',
      status: 'completed',
    });

    expect(
      humanizeToolCall({
        id: '3',
        name: 'Edit',
        kind: 'edit',
        status: 'completed',
        input: JSON.stringify({ file_path: '/src/foo.ts', old_string: 'a', new_string: 'b' }),
      }),
    ).toMatchObject({
      label: 'Edited foo.ts',
      category: 'edit',
      icon: 'file-edit',
      units: 1,
    });

    expect(
      humanizeToolCall({
        id: '4',
        name: 'Grep',
        kind: 'search',
        status: 'running',
        input: JSON.stringify({ pattern: 'turn-work-toggle' }),
      }),
    ).toMatchObject({
      label: 'Searching “turn-work-toggle”',
      category: 'search',
      icon: 'search',
      status: 'running',
    });
  });

  it('clamps thinking prose to the latest 1-2 clean lines', () => {
    const raw = '\x1b[32m## First line\x1b[0m\n\n- Second reasoning line\n- Third latest thought';
    expect(clampThinkingLines(raw, 2)).toEqual(['Second reasoning line', 'Third latest thought']);
    expect(clampThinkingLines(raw, 1)).toEqual(['Third latest thought']);
  });

  it('distinguishes waiting, thinking chatter, and tools, while excluding promoted errors/elicitations', () => {
    const list = items([
      ev('user_message', { turn_id: 't1', text: 'Check logs' }),
      ev('thought_delta', { turn_id: 't1', text: 'Line one\nChecking build output' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: {
          id: 'c1',
          name: 'Read',
          kind: 'read',
          status: 'completed',
          input: JSON.stringify({ file_path: '/repo/Makefile' }),
        },
      }),
      ev('error', { turn_id: 't1', error: { kind: 'timeout', message: 'Still waiting' } }),
    ]);
    const [turn] = groupTurns(list);
    expect(turn.work.some((i) => isPromotedItem(i))).toBe(true);

    const steps = activitySteps(turn.work, { active: true, isThinking: true });
    expect(steps.map((s) => s.kind)).toEqual(['thinking', 'tool', 'thinking']);
    expect(steps[0].label).toBe('Checking build output');
    expect(steps[1].label).toBe('Read Makefile');
    expect(steps[2].label).toBe('Thinking…');
    expect(steps[2].icon).toBe('brain');
    expect(activityCountLabel(turn.work)).toBe('2 steps');

    const workingSteps = activitySteps(turn.work, { active: true, isThinking: false });
    expect(workingSteps[2]).toMatchObject({
      kind: 'waiting',
      icon: 'wrench',
      label: 'Working…',
      status: 'running',
    });
  });

  it('coalesces tool categories into readable turn summaries', () => {
    const list = items([
      ev('user_message', { turn_id: 't1', text: 'Fix it', at: '2026-01-01T00:00:00Z' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'r1', name: 'Read', kind: 'read', status: 'completed', input: JSON.stringify({ file_path: '/a.ts' }) },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'r2', name: 'Read', kind: 'read', status: 'completed', input: JSON.stringify({ file_path: '/b.ts' }) },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'r3', name: 'Read', kind: 'read', status: 'completed', input: JSON.stringify({ file_path: '/c.ts' }) },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'e1', name: 'Edit', kind: 'edit', status: 'completed', input: JSON.stringify({ file_path: '/a.ts', old_string: '1', new_string: '2' }) },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 's1', name: 'Bash', kind: 'execute', status: 'completed', input: JSON.stringify({ command: 'npm test' }), exit_code: 0 },
      }),
      ev('message', { turn_id: 't1', message_id: 'm1', text: 'Done.' }),
      ev('turn_end', { turn_id: 't1', stop_reason: 'end_turn', at: '2026-01-01T00:00:14Z' }),
    ]);
    const [turn] = groupTurns(list);
    expect(summarizeTurnActivity(turn)).toBe('Read 3 files, edited 1 file +1 · 14s');
  });
});
