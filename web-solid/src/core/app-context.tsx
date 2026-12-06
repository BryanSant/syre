import { createContext, useContext } from 'solid-js';
import type { AgentChatEvent } from './models/agent-chat.models';
import { hostInfo, type SyreHostInfo } from './services/host';
import { createSyreSocket, type SyreSocketClient } from './services/syre-socket';
import { createAgentChatStore, type AgentChatStore } from './stores/chat.store';
import { createInboxStore, type InboxStore } from './stores/inbox.store';

export interface AppStores {
  readonly host: SyreHostInfo | null;
  readonly socket: SyreSocketClient;
  readonly chat: AgentChatStore;
  readonly inbox: InboxStore;
  dispose(): void;
}

/**
 * Default-less Solid 2.0 context: throws `ContextNotFoundError` automatically if read
 * outside `<AppContext value={...}>` and returns typed `AppStores` (never `undefined`).
 */
export const AppContext = createContext<AppStores>();

export function useApp(): AppStores {
  return useContext(AppContext);
}

export interface AppStoreOptions {
  host?: SyreHostInfo | null;
  socket?: SyreSocketClient;
}

export function createAppStores(opts: AppStoreOptions = {}): AppStores {
  const host = opts.host !== undefined ? opts.host : hostInfo();
  const socket = opts.socket ?? createSyreSocket();
  const chat = createAgentChatStore();
  const inbox = createInboxStore();

  const unsubscribe = socket.onEnvelope((env) => {
    inbox.applyEnvelope(env);
    if (env.type === 'agent.chat.event' && env.payload) {
      chat.pushEvent(env.payload as unknown as AgentChatEvent);
    }
  });

  return {
    host,
    socket,
    chat,
    inbox,
    dispose() {
      unsubscribe();
      socket.disconnect();
    },
  };
}
