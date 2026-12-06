import type { ChatSession, Task } from '../models/syre.models';

export interface SessionNavOrchestrator {
  sessions(): readonly Pick<ChatSession, 'id' | 'sid' | 'fleet_tools'>[];
  selectSession(chatId: string): void | Promise<void>;
}

/**
 * Opening a session from anywhere (a notification, the audit log, Actions, a dialog):
 * every session is a tab in Work at /work/<sid>; orchestrator conversations open in
 * Command's pinned orchestrator tab.
 */
export class SessionNavService {
  constructor(
    private readonly navigate: (path: string) => void = () => {},
    private readonly getUrl: () => string = () =>
      typeof window === 'undefined'
        ? ''
        : `${window.location.pathname}${window.location.search}${window.location.hash}`,
    private orch?: SessionNavOrchestrator,
  ) {}

  setOrchestrator(orch: SessionNavOrchestrator): void {
    this.orch = orch;
  }

  openTask(task: Pick<Task, 'sid'>): void {
    if (task.sid) this.navigate(`/work/${encodeURIComponent(task.sid)}`);
  }

  openChat(chatId: string): void {
    const chat = this.orch?.sessions().find((s) => s.id === chatId);
    if (chat && !chat.fleet_tools && chat.sid) {
      this.navigate(`/work/${encodeURIComponent(chat.sid)}`);
      return;
    }
    this.navigate('/work');
    void this.orch?.selectSession(chatId);
  }

  /** The session is on screen (its Command tab is the current route). */
  isOpen(sid: string): boolean {
    return !!sid && this.getUrl().split(/[?#]/)[0].endsWith(`/${sid}`);
  }
}
