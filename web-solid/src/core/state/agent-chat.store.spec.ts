import { createEffect, createRoot, flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { createAppContainer } from '../app-context';
import { AGENT_EVENT } from '../models/agent-chat.models';

describe('AgentChatStore (Solid 2.0 fine-grained streaming)', () => {
  it('isolates message_delta streaming updates so sibling chats do not re-evaluate', () => {
    const app = createAppContainer({ hostWindow: null });
    const now = new Date().toISOString();

    app.agentChat.onEvent({
      chat_id: 'chat-a',
      turn_id: 'turn-1',
      seq: 1,
      kind: AGENT_EVENT.messageDelta,
      at: now,
      text: 'Hello',
    });
    app.agentChat.onEvent({
      chat_id: 'chat-b',
      turn_id: 'turn-1',
      seq: 1,
      kind: AGENT_EVENT.messageDelta,
      at: now,
      text: 'Sibling',
    });
    flush();

    let runsA = 0;
    let runsB = 0;
    let lastA = '';
    let lastB = '';

    const dispose = createRoot((d) => {
      createEffect(
        () => {
          const items = app.agentChat.transcripts()['chat-a']?.items;
          const last = items?.[items.length - 1];
          return last && last.type === 'assistant' ? last.text : '';
        },
        (val) => {
          runsA++;
          lastA = val;
        },
      );

      createEffect(
        () => {
          const items = app.agentChat.transcripts()['chat-b']?.items;
          const last = items?.[items.length - 1];
          return last && last.type === 'assistant' ? last.text : '';
        },
        (val) => {
          runsB++;
          lastB = val;
        },
      );

      return d;
    });

    flush();
    expect(runsA).toBe(1);
    expect(runsB).toBe(1);
    expect(lastA).toBe('Hello');
    expect(lastB).toBe('Sibling');

    for (let i = 0; i < 20; i++) {
      app.agentChat.onEvent({
        chat_id: 'chat-a',
        turn_id: 'turn-1',
        seq: i + 2,
        kind: AGENT_EVENT.messageDelta,
        at: now,
        text: ` ${i}`,
      });
      flush();
    }

    expect(lastA).toContain('Hello 0 1');
    expect(runsA).toBe(21);
    // Sibling chat subscriber NEVER re-ran across 20 streaming token deltas!
    expect(runsB).toBe(1);
    expect(lastB).toBe('Sibling');

    dispose();
    app.dispose();
  });
});
