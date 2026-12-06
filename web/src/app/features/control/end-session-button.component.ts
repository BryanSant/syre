import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { ChatSession, Task } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { isDirectChatSession } from '../../core/state/work-logic';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { IconComponent } from '../../shared/icon.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

const TASK_ENDED = new Set(['completed', 'failed', 'canceled']);
const CHAT_TURN_RUNNING = new Set(['working', 'starting', 'awaiting_decision']);

/** The grace a turn in progress gets to stop before the session ends (Stop everything's). */
export const END_SESSION_GRACE_S = 10;

/**
 * The open session a chat holds on an issue, if any: the chat was started on the issue
 * (New session on an issue or a new task), and the task that backs it is the chat's own
 * direct session and has not ended. Plain chats, autopilot's issue chats and Orchestrator
 * chats hold none (docs/design/work-context.md).
 */
export function openIssueSession(chat: ChatSession | undefined | null, task: Task | undefined | null): Task | null {
  if (!chat || chat.backend !== 'agent' || !chat.issue_id || !chat.task_id || !task) return null;
  if (task.id !== chat.task_id || task.parent_chat_id !== chat.id || task.issue_id !== chat.issue_id) return null;
  if (!isDirectChatSession(task) || TASK_ENDED.has(task.status)) return null;
  return task;
}

/** Whether ending the session would stop a turn in progress (so it asks first). */
export function sessionTurnRunning(chat: ChatSession, task: Task): boolean {
  return task.status === 'running' || CHAT_TURN_RUNNING.has(chat.status ?? '');
}

/**
 * End session: ends the session a chat holds on an issue, not the chat. A turn in
 * progress is stopped first (with Stop everything's grace, after the user confirms); the
 * hub ends the backing task and the issue moves on by the usual rules, and writes where it
 * went into the chat's transcript. The chat stays usable: its next message starts a new
 * session. Shown only while the chat holds an open session on an issue.
 */
@Component({
  selector: 'sy-end-session-button',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective],
  host: { class: 'inline-flex items-center gap-1 shrink-0' },
  template: `
    @if (session()) {
      <button
        type="button"
        class="sy-btn sy-btn-sm"
        data-testid="end-session"
        [disabled]="busy()"
        aria-label="End session"
        syTooltip="End the session on this issue: the issue moves on (Review if it left changes). The chat stays; your next message starts a new session"
        (click)="end()"
      >
        <app-icon name="stop" [size]="12" />
        @if (!compact()) {
          <span>End session</span>
        }
      </button>
    }
    @if (error()) {
      <span class="fs-11 text-[var(--sy-red)]" role="alert" data-testid="end-session-error">{{ error() }}</span>
    }
  `,
})
export class EndSessionButtonComponent {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly orch = inject(OrchestratorStore);
  private readonly confirmDialog = inject(ConfirmDialogService);

  readonly chatId = input.required<string>();
  /** Icon-only on narrow headers. */
  readonly compact = input(false);

  readonly busy = signal(false);
  readonly error = signal('');

  readonly chat = computed(() => this.orch.sessions().find((s) => s.id === this.chatId()));
  readonly session = computed(() => {
    const chat = this.chat();
    return openIssueSession(chat, chat?.task_id ? this.fleet.tasksById()[chat.task_id] : null);
  });

  async end(): Promise<boolean> {
    const chat = this.chat();
    const task = this.session();
    if (!chat || !task) return false;
    if (sessionTurnRunning(chat, task)) {
      const ok = await this.confirmDialog.confirm({
        title: 'End session?',
        message: 'Stop the current turn and end the session?',
        confirmLabel: 'End session',
        danger: true,
      });
      if (!ok) return false;
    }
    this.busy.set(true);
    this.error.set('');
    try {
      await this.api.endChatSession(chat.id, END_SESSION_GRACE_S);
      return true;
    } catch (e) {
      this.error.set(e instanceof Error && e.message ? e.message : 'Could not end the session');
      return false;
    } finally {
      this.busy.set(false);
    }
  }
}
