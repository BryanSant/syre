import type { ApprovalMode } from '../models/agent-chat.models';
import { CHAT_PROTOCOL } from './chat-protocol';

export interface ChatSendFrame {
  session_id: string;
  turn_id: string;
  content: string;
  attachments?: string[];
}

export interface ChatRespondFrame {
  session_id: string;
  elicitation_id: string;
  option_id?: string;
  text?: string;
}

export interface ChatControlFrame {
  session_id: string;
  cancel?: boolean;
  model?: string;
  effort?: string;
  approval_mode?: ApprovalMode;
}

/** Minimal socket contract needed by ChatTransportService (avoids circular deps with SyreSocketService). */
export interface ChatSocketSender {
  readonly isOpen: boolean;
  sendFrame(type: string, payload: unknown): boolean;
}

/**
 * The only place that writes agent chat frames to the hub socket. Frame names come from
 * CHAT_PROTOCOL. Every method returns false when the socket is not open (nothing sent).
 */
export class ChatTransportService {
  private readonly getSocket: () => ChatSocketSender | null;

  constructor(socket: ChatSocketSender | (() => ChatSocketSender | null)) {
    this.getSocket = typeof socket === 'function' ? socket : () => socket;
  }

  get isOpen(): boolean {
    return this.getSocket()?.isOpen ?? false;
  }

  send(frame: ChatSendFrame): boolean {
    return this.getSocket()?.sendFrame(CHAT_PROTOCOL.wsSend, frame) ?? false;
  }

  respond(frame: ChatRespondFrame): boolean {
    return this.getSocket()?.sendFrame(CHAT_PROTOCOL.wsRespond, frame) ?? false;
  }

  control(frame: ChatControlFrame): boolean {
    return this.getSocket()?.sendFrame(CHAT_PROTOCOL.wsControl, frame) ?? false;
  }

  /** Closes the chat's engine process on the worker without deleting its history. */
  close(chatId: string): boolean {
    return this.getSocket()?.sendFrame(CHAT_PROTOCOL.wsClose, { session_id: chatId }) ?? false;
  }
}
