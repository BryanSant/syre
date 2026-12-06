import { createStore } from 'solid-js';
import { AGENT_EVENT, type AgentChatEvent, type ChatStatus } from '../models/agent-chat.models';
import {
  applyEvent,
  emptyTranscript,
  type AssistantItem,
  type TranscriptItem,
  type TranscriptState,
} from '../logic/chat-transcript';

export interface ChatStoreState {
  transcripts: Record<string, TranscriptState>;
}

export interface AgentChatStore {
  readonly state: ChatStoreState;
  ensure(chatId: string, status?: ChatStatus): void;
  pushEvent(ev: AgentChatEvent): void;
  appendTextDelta(chatId: string, turnId: string, delta: string): void;
  reset(): void;
}

/**
 * Fine-grained Solid 2.0 chat store using draft-first `createStore`.
 *
 * Unlike Angular's top-level map signal clone (`{ ...m, [chatId]: next }`), streaming
 * deltas mutate only the targeted chat/item inside the draft so sibling chats and
 * Observe tiles never re-evaluate.
 */
export function createAgentChatStore(): AgentChatStore {
  const [state, setState] = createStore<ChatStoreState>({
    transcripts: {},
  });

  function ensureDraft(draft: ChatStoreState, chatId: string, status: ChatStatus = 'idle'): TranscriptState {
    let existing = draft.transcripts[chatId];
    if (!existing) {
      existing = emptyTranscript(chatId, status);
      draft.transcripts[chatId] = existing;
    }
    return existing;
  }

  return {
    state,

    ensure(chatId: string, status: ChatStatus = 'idle') {
      setState((draft) => {
        ensureDraft(draft, chatId, status);
      });
    },

    /**
     * Applies a full protocol `AgentChatEvent`. Fast-paths `message_delta` directly on the
     * active draft item so streaming tokens mutate a single leaf property (`item.text`)
     * without cloning the items array or touching sibling chats.
     */
    pushEvent(ev: AgentChatEvent) {
      if (ev.kind === AGENT_EVENT.messageDelta && typeof ev.text === 'string' && ev.text.length > 0 && !ev.parent_tool_call_id) {
        this.appendTextDelta(ev.chat_id, ev.turn_id ?? '', ev.text);
        return;
      }
      setState((draft) => {
        const current = ensureDraft(draft, ev.chat_id);
        const next = applyEvent(current, ev);
        current.status = next.status;
        current.subtitle = next.subtitle;
        current.lastSeq = next.lastSeq;
        current.items = next.items;
      });
    },

    appendTextDelta(chatId: string, turnId: string, delta: string) {
      setState((draft) => {
        const current = ensureDraft(draft, chatId, 'working');
        current.status = 'working';
        const last = current.items[current.items.length - 1] as TranscriptItem | undefined;
        if (last && last.type === 'assistant' && last.streaming && (!turnId || last.turnId === turnId)) {
          last.text += delta;
          return;
        }
        const item: AssistantItem = {
          type: 'assistant',
          key: `stream-${turnId || current.items.length}`,
          turnId,
          messageId: '',
          text: delta,
          streaming: true,
          at: new Date().toISOString(),
        };
        current.items.push(item);
      });
    },

    reset() {
      setState((draft) => {
        draft.transcripts = {};
      });
    },
  };
}
