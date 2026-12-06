import { createEffect, createRoot, flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { createAgentChatStore } from './chat.store';

describe('createAgentChatStore (Solid 2.0 fine-grained streaming)', () => {
  it('isolates streaming token deltas so sibling chats do not re-evaluate', () => {
    const store = createAgentChatStore();
    store.ensure('chat-a', 'working');
    store.ensure('chat-b', 'working');
    store.appendTextDelta('chat-a', 'turn-1', 'Hello');
    store.appendTextDelta('chat-b', 'turn-1', 'Sibling');
    flush();

    let runsA = 0;
    let runsB = 0;
    let lastA = '';
    let lastB = '';

    const dispose = createRoot((d) => {
      createEffect(
        () => {
          const items = store.state.transcripts['chat-a']?.items;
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
          const items = store.state.transcripts['chat-b']?.items;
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

    // Stream 20 token deltas exclusively into chat-a (outside owned scope, as WebSocket events arrive).
    for (let i = 0; i < 20; i++) {
      store.appendTextDelta('chat-a', 'turn-1', ` ${i}`);
      flush();
    }

    expect(lastA).toContain('Hello 0 1');
    expect(runsA).toBe(21);
    // Critical invariant: chat-b subscriber NEVER re-ran.
    expect(runsB).toBe(1);
    expect(lastB).toBe('Sibling');

    dispose();
  });
});
