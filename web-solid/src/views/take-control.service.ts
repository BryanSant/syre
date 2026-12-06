import type { ApiClientService } from '../core/services/api-client.service';
import type { ControlStore } from '../core/state/control.store';
import type { TakenControlStore } from '../core/state/taken-control.store';
import { isTakeControlHold } from '../core/state/work-logic';

/**
 * Take Control / Hand back for a task terminal or managed agent chat.
 * Taking control enables interactive input (PTY or chat composer) and has the hub hold
 * the session (nothing automatic touches it); handing back releases the hold and the
 * agents are told.
 */
export class TakeControlService {
  constructor(
    private readonly tabs: TakenControlStore,
    private readonly api: ApiClientService,
    private readonly control: ControlStore,
  ) {}

  has(sessionId: string): boolean {
    if (this.tabs.isInteractive(sessionId)) return true;
    return this.control.holds().some(
      (h) => isTakeControlHold(h) && (h.chat_id === sessionId || h.task_id === sessionId),
    );
  }

  async set(sessionId: string, on: boolean, kind: 'task' | 'chat' = 'task'): Promise<void> {
    this.tabs.setInteractiveMode(sessionId, on);
    try {
      if (kind === 'chat') {
        await this.api.setChatControl(sessionId, on);
      } else {
        await this.api.setTaskControl(sessionId, on);
      }
      await this.control.loadHolds();
    } catch {
      // The local toggle still applies; the hub's hold is best effort.
    }
  }

  toggle(sessionId: string, kind: 'task' | 'chat' = 'task'): Promise<void> {
    return this.set(sessionId, !this.has(sessionId), kind);
  }
}
