import { For, Show, createMemo, createSignal } from 'solid-js';
import { VETO_REASONS, type VetoReason } from '../../core/models/control.models';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { SyPopover } from '../../shared/Popover';
import { onRadioGroupKey, radioTabIndex } from '../../shared/SegmentedRadio';
import { Tooltip } from '../../shared/Tooltip';

export type SessionKindForControls = 'task' | 'chat';

const TASK_SUSPENDABLE = new Set(['running', 'waiting_input', 'idle', 'assigned']);
const TASK_ACTIVE = new Set([
  'queued',
  'assigned',
  'running',
  'waiting_input',
  'idle',
  'suspended',
]);
const CHAT_SUSPENDABLE = new Set(['working', 'awaiting_decision', 'starting']);
const CHAT_VETOABLE = new Set(['working', 'awaiting_decision', 'starting', 'suspended']);

/** Which intervention controls apply to a session in a given status. */
export function sessionActions(
  kind: SessionKindForControls,
  status: string,
): {
  suspend: boolean;
  resume: boolean;
  cancel: boolean;
  veto: boolean;
} {
  if (kind === 'task') {
    return {
      suspend: TASK_SUSPENDABLE.has(status),
      resume: status === 'suspended',
      cancel: TASK_ACTIVE.has(status),
      veto: TASK_ACTIVE.has(status),
    };
  }
  return {
    suspend: CHAT_SUSPENDABLE.has(status),
    resume: status === 'suspended',
    cancel: false,
    veto: CHAT_VETOABLE.has(status),
  };
}

let vetoNoteSeq = 0;

export interface SessionControlsProps {
  kind: SessionKindForControls;
  sessionId: string;
  status?: string;
  /** Icon-only buttons on narrow headers. */
  compact?: boolean;
  /** Also offer Hold / Release hold. */
  showHold?: boolean;
  /** Offer Veto even once the session finished (reviews: "don't do it this way again"). */
  vetoAlways?: boolean;
  /** Leave out Cancel (where the host already offers Stop). */
  hideCancel?: boolean;
  class?: string;
}

/**
 * Intervention controls shown on every task and chat header (PRD §5.8a): Suspend/Resume,
 * Cancel (tasks; chats keep their own Stop), and Veto with a reason. Flat until hovered.
 */
export function SessionControls(props: SessionControlsProps) {
  const app = useApp();
  const noteId = `sy-veto-note-${++vetoNoteSeq}`;

  const [vetoOpen, setVetoOpen] = createSignal(false);
  const [reason, setReason] = createSignal<VetoReason | ''>('');
  const [note, setNote] = createSignal('');

  const hold = createMemo(() => app.control.sessionHold(props.sessionId));
  const actions = createMemo(() => sessionActions(props.kind, props.status ?? ''));
  const busy = createMemo(() => app.control.busy.has(props.sessionId));

  const suspend = () =>
    props.kind === 'task'
      ? app.control.suspendTask(props.sessionId)
      : app.control.suspendChat(props.sessionId);

  const resume = () =>
    props.kind === 'task'
      ? app.control.resumeTask(props.sessionId)
      : app.control.resumeChat(props.sessionId);

  const placeHold = async () => !!(await app.control.holdSession(props.kind, props.sessionId));

  const cancel = () => app.control.cancelTask(props.sessionId);

  const veto = async () => {
    const r = reason();
    if (!r) return false;
    const trimmedNote = note().trim() || undefined;
    const ok =
      props.kind === 'task'
        ? await app.control.vetoTask(props.sessionId, r, trimmedNote)
        : await app.control.vetoChat(props.sessionId, r, trimmedNote);
    if (ok) {
      setVetoOpen(false);
      setReason('');
      setNote('');
    }
    return ok;
  };

  return (
    <span class={['inline-flex items-center gap-1 shrink-0', props.class]}>
      <Show when={actions().suspend}>
        <Tooltip text="Freeze its processes without losing work">
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="session-suspend"
            disabled={busy()}
            onClick={() => void suspend()}
            aria-label="Suspend"
          >
            <Icon name="pause" size={14} />
            <Show when={!props.compact}>
              <span>Suspend</span>
            </Show>
          </button>
        </Tooltip>
      </Show>

      <Show when={actions().resume}>
        <Tooltip text="Continue where it was frozen">
          <button
            type="button"
            class="sy-btn sy-btn-sm text-[var(--sy-violet)]"
            data-testid="session-resume"
            disabled={busy()}
            onClick={() => void resume()}
            aria-label="Resume"
          >
            <Icon name="play" size={14} />
            <Show when={!props.compact}>
              <span>Resume</span>
            </Show>
          </button>
        </Tooltip>
      </Show>

      <Show when={actions().cancel && !props.hideCancel}>
        <Tooltip text="Stop the remote process tree">
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-danger"
            data-testid="session-cancel"
            disabled={busy()}
            onClick={() => void cancel()}
            aria-label="Cancel"
          >
            <Icon name="stop" size={14} />
            <Show when={!props.compact}>
              <span>Cancel</span>
            </Show>
          </button>
        </Tooltip>
      </Show>

      <Show when={props.showHold}>
        <Show
          when={hold()}
          fallback={
            <Tooltip text="Nothing automatic touches it (retries, orchestrator steering) until you release it; it keeps running">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="session-hold-btn"
                disabled={busy()}
                onClick={() => void placeHold()}
                aria-label="Hold"
              >
                <Icon name="lock" size={14} />
                <Show when={!props.compact}>
                  <span>Hold</span>
                </Show>
              </button>
            </Tooltip>
          }
        >
          {(h) => (
            <Tooltip text="Let automatic actions (retries, orchestrator steering) touch it again">
              <button
                type="button"
                class="sy-btn sy-btn-sm text-[var(--sy-amber)]"
                data-testid="session-release-hold"
                disabled={app.control.busy.has(h().id)}
                onClick={() => void app.control.releaseHold(h())}
                aria-label="Release hold"
              >
                <Icon name="unlock" size={14} />
                <Show when={!props.compact}>
                  <span>Release hold</span>
                </Show>
              </button>
            </Tooltip>
          )}
        </Show>
      </Show>

      <Show when={actions().veto || props.vetoAlways}>
        <SyPopover
          open={vetoOpen()}
          onOpenChange={(next) => setVetoOpen(next)}
          placement="bottom-end"
          gutter={8}
        >
          <Tooltip text="Stop it and tell the orchestrator why, so it is not simply retried">
            <SyPopover.Trigger
              as="button"
              type="button"
              class="sy-btn sy-btn-sm sy-btn-danger"
              data-testid="session-veto"
              disabled={busy()}
              aria-label="Veto"
            >
              <Icon name="ban" size={14} />
              <Show when={!props.compact}>
                <span>Veto</span>
              </Show>
            </SyPopover.Trigger>
          </Tooltip>
          <SyPopover.Content
            role="dialog"
            aria-label="Veto"
            class="sy-menu z-50 outline-none w-[280px] p-3"
          >
            <form
              class="space-y-2.5"
              onSubmit={(ev) => {
                ev.preventDefault();
                void veto();
              }}
            >
              <div class="fs-12 font-semibold text-[var(--sy-text)]">Veto: why?</div>
              <div
                class="flex flex-wrap gap-1.5"
                role="radiogroup"
                aria-label="Veto reason"
                onKeyDown={(ev) =>
                  onRadioGroupKey(
                    ev,
                    VETO_REASONS.map((r) => r.id),
                    reason(),
                    setReason,
                  )
                }
              >
                <For each={VETO_REASONS}>
                  {(r, i) => (
                    <button
                      type="button"
                      role="radio"
                      tabindex={radioTabIndex(reason() === r.id, i(), reason() !== '')}
                      class={[
                        'sy-chip',
                        {
                          'bg-[var(--sy-red-soft)] text-[#f6b8b8]': reason() === r.id,
                        },
                      ]}
                      aria-checked={reason() === r.id ? 'true' : 'false'}
                      data-testid={`veto-reason-${r.id}`}
                      onClick={() => setReason(r.id)}
                    >
                      {r.label}
                    </button>
                  )}
                </For>
              </div>
              <label class="sy-sr-only" for={noteId}>
                Note for the orchestrator
              </label>
              <textarea
                id={noteId}
                rows={2}
                data-testid="veto-note"
                placeholder="Optional note for the orchestrator"
                class="sy-field w-full resize-none fs-12"
                value={note()}
                onInput={(ev) => setNote(ev.currentTarget.value)}
              />
              <div class="flex justify-end gap-1.5">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  onClick={() => setVetoOpen(false)}
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="veto-submit"
                  disabled={!reason() || busy()}
                >
                  Veto
                </button>
              </div>
            </form>
          </SyPopover.Content>
        </SyPopover>
      </Show>
    </span>
  );
}

export default SessionControls;
