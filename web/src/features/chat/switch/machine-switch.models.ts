/**
 * Switching an idle chat to another machine (docs/design/agent-chat.md "Switching
 * machines"): the TypeScript mirror of internal/controller/chat_switch.go.
 */
import type { SwitchSession } from '../../../core/models/agent-chat.models';
import type { RepoState, RestoredRepo } from '../../snapshot/snapshot.models';

/** POST /api/chats/{id}/switch-machine. */
export interface SwitchRequest {
  /** A machine id, sid or name. */
  worker_id: string;
  /** A subscription id; '' keeps the chat's subscription while it is usable there. */
  account_id?: string;
  model?: string;
}

/** POST /api/chats/{id}/switch-machine, 200 (controller.SwitchResult). */
export interface SwitchResult {
  chat_id: string;
  chat_sid: string;
  from: string;
  to: string;
  cwd: string;
  account_id?: string;
  model?: string;
  session: SwitchSession;
  repos: RestoredRepo[];
  states: RepoState[];
  from_offline?: boolean;
  session_note?: string;
  replay_turns?: number;
  replay_omitted?: number;
  replay_tokens?: number;
  attempt?: number;
  attempt_id?: string;
}
