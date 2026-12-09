import { Show, createMemo, createSignal } from 'solid-js';
import type { ChatSession, Task } from '../../core/models/syre.models';
import { isDirectChatSession } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';
import { errorText } from '../../shared/error-text';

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
export function openIssueSession(
  chat: ChatSession | undefined | null,
  task: Task | undefined | null,
): Task | null {
  if (!chat || chat.backend !== 'agent' || !chat.issue_id || !chat.task_id || !task) return null;
  if (task.id !== chat.task_id || task.parent_chat_id !== chat.id || task.issue_id !== chat.issue_id) {
    return null;
  }
  if (!isDirectChatSession(task) || TASK_ENDED.has(task.status)) return null;
  return task;
}

/** Whether ending the session would stop a turn in progress (so it asks first). */
export function sessionTurnRunning(chat: ChatSession, task: Task): boolean {
  return task.status === 'running' || CHAT_TURN_RUNNING.has(chat.status ?? '');
}

export interface EndSessionButtonProps {
  chatId: string;
  /** Icon-only on narrow headers. */
  compact?: boolean;
  class?: string;
}

/**
 * End session: ends the session a chat holds on an issue, not the chat. A turn in
 * progress is stopped first (with Stop everything's grace, after the user confirms); the
 * hub ends the backing task and the issue moves on by the usual rules, and writes where it
 * went into the chat's transcript. The chat stays usable: its next message starts a new
 * session. Shown only while the chat holds an open session on an issue.
 */
export function EndSessionButton(props: EndSessionButtonProps) {
  const app = useApp();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');

  const chat = createMemo(() => app.orchestrator.sessions().find((s) => s.id === props.chatId));
  const session = createMemo(() => {
    const c = chat();
    return openIssueSession(c, c?.task_id ? app.fleet.tasksById()[c.task_id] : null);
  });

  const end = async (): Promise<boolean> => {
    const c = chat();
    const task = session();
    if (!c || !task) return false;
    if (sessionTurnRunning(c, task)) {
      const ok = await app.confirmDialog.confirm({
        title: 'End session?',
        message: 'Stop the current turn and end the session?',
        confirmLabel: 'End session',
        danger: true,
      });
      if (!ok) return false;
    }
    setBusy(true);
    setError('');
    try {
      await app.api.endChatSession(c.id, END_SESSION_GRACE_S);
      return true;
    } catch (e) {
      setError(errorText(e, 'Could not end the session'));
      return false;
    } finally {
      setBusy(false);
    }
  };

  return (
    <span class={['inline-flex items-center gap-1 shrink-0', props.class]}>
      <Show when={session()}>
        <Tooltip text="End the session on this issue: the issue moves on (Review if it left changes). The chat stays; your next message starts a new session">
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="end-session"
            disabled={busy()}
            aria-label="End session"
            onClick={() => void end()}
          >
            <Icon name="stop" size={12} />
            <Show when={!props.compact}>
              <span>End session</span>
            </Show>
          </button>
        </Tooltip>
      </Show>
      <Show when={error()}>
        {(err) => (
          <span class="fs-11 text-[var(--sy-red)]" role="alert" data-testid="end-session-error">
            {err()}
          </span>
        )}
      </Show>
    </span>
  );
}

export default EndSessionButton;
