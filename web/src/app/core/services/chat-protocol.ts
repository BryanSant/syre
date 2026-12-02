/**
 * Every browser <-> hub name the agent chat UI depends on, in one place, so integration
 * with the hub only has to adjust this file.
 */
export const CHAT_PROTOCOL = {
  // WebSocket, hub -> browser
  /** One AgentChatEvent (payload is the event itself, or {event}). */
  wsEvent: 'agent.chat.event',
  /** fleet.update payload kind carrying one worker's accounts: {kind, worker_id, accounts}. */
  fleetAccountsKind: 'agent_accounts',
  /** fleet.update kind carrying one chat session (same shape as GET /api/chats items): {kind, chat_session}. */
  fleetChatSessionKind: 'chat_session',
  /** fleet.update kind for a deleted chat session: {kind, deleted_id}. */
  fleetChatSessionDeletedKind: 'chat_session_deleted',

  // WebSocket, browser -> hub
  /** {session_id, chat_id, turn_id, content, attachments?} */
  wsSend: 'chat.send',
  /** {session_id, chat_id, elicitation_id, option_id?, text?} (the hub reads session_id) */
  wsRespond: 'chat.respond',
  /** {session_id, chat_id, cancel?, model?, effort?, approval_mode?} (the hub reads session_id) */
  wsControl: 'chat.control',
  /** {session_id, chat_id} — closes the chat's engine process on the worker (history stays resumable). */
  wsClose: 'chat.close',
  /** Existing per-session fan-out scoping. */
  wsSubscribe: 'chat.subscribe',
  wsUnsubscribe: 'chat.unsubscribe',

  // REST
  /** POST: create a chat ({title, worker_id, agent, account_id, model, effort, approval_mode, cwd, fleet_tools}). */
  restCreate: '/api/chat/sessions',
  restChat: (id: string) => `/api/chats/${encodeURIComponent(id)}`,
  /** One page: forward (after_seq), backward (before_seq; 0 = from the end) or by position (offset). */
  restEventsPage: (id: string, q: ChatEventsQuery) => {
    const p = new URLSearchParams();
    if (q.before !== undefined) p.set('before_seq', String(q.before));
    else if (q.offset !== undefined) p.set('offset', String(q.offset));
    else p.set('after_seq', String(q.after ?? 0));
    if (q.limit) p.set('limit', String(q.limit));
    return `/api/chats/${encodeURIComponent(id)}/events?${p.toString()}`;
  },
  /** Whole-conversation search over stored events (user text + agent prose; tools optional). */
  restEventsSearch: (id: string, q: string, includeTools = false) => {
    const p = new URLSearchParams({ q });
    if (includeTools) p.set('tools', '1');
    return `/api/chats/${encodeURIComponent(id)}/events?${p.toString()}`;
  },
  restAccounts: '/api/agents/accounts',
  restAccountsRefresh: '/api/agents/accounts/refresh',

  /**
   * Assumed event kind for the user's own prompt in the events log ({turn_id, text}), so the
   * transcript can be rebuilt from events alone. The UI also inserts it optimistically.
   */
  userMessageKind: 'user_message',
} as const;

/** Which page of a chat's events to fetch: after a seq, before a seq (0 = the end), or at a position. */
export interface ChatEventsQuery {
  after?: number;
  before?: number;
  offset?: number;
  limit?: number;
}

/** One search hit in a chat's stored events (SYR-FHWRV). */
export interface ChatEventMatch {
  seq: number;
  offset: number;
  kind: string;
  turn_id?: string;
}

/** Response from GET /api/chats/{id}/events?q=. */
export interface ChatEventSearchResult {
  matches: ChatEventMatch[];
  total: number;
  truncated?: boolean;
}
