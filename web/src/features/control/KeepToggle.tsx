import { Show, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';
import { errorText } from '../../shared/error-text';

export interface KeepToggleProps {
  kind: 'task' | 'chat';
  id: string;
  keep?: boolean;
  compact?: boolean;
  class?: string;
}

/**
 * Keep (pin) toggle of a task or chat (SYR-CSCWP): pinned work is never compacted by
 * history retention. The hub pushes the updated record to every browser; the response
 * is applied here too so the button flips at once.
 */
export function KeepToggle(props: KeepToggleProps) {
  const app = useApp();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');

  const keep = () => !!props.keep;

  const toggle = async () => {
    setBusy(true);
    setError('');
    try {
      const next = !keep();
      if (props.kind === 'task') {
        const res = await app.api.setKeep('task', props.id, next);
        if (res.task) app.fleet.upsertTask(res.task);
      } else {
        const res = await app.api.setKeep('chat', props.id, next);
        if (res.chat) app.orchestrator.upsertSession(res.chat);
      }
    } catch (e) {
      setError(errorText(e, 'Could not change Keep'));
    } finally {
      setBusy(false);
    }
  };

  return (
    <span class={['inline-flex items-center gap-1', props.class]}>
      <Tooltip
        text={
          keep()
            ? 'Kept in full: history retention never compacts it'
            : 'Keep in full: history retention never compacts it'
        }
      >
        <button
          type="button"
          class={[
            props.compact ? 'sy-icon-btn' : 'sy-btn sy-btn-sm',
            { 'text-[var(--sy-accent)]': keep() },
          ]}
          aria-pressed={keep() ? 'true' : 'false'}
          aria-label={
            keep()
              ? 'Kept: never compacted (click to stop keeping)'
              : `Keep: never compact this ${props.kind}`
          }
          data-testid="toggle-keep"
          disabled={busy()}
          onClick={() => void toggle()}
        >
          <Icon name="bookmark" size={props.compact ? 18 : 14} filled={keep()} />
          <Show when={!props.compact}>
            <span>{keep() ? 'Kept' : 'Keep'}</span>
          </Show>
        </button>
      </Tooltip>
      <Show when={error()}>
        {(err) => (
          <span class="fs-11 text-[var(--sy-danger)]" role="alert">
            {err()}
          </span>
        )}
      </Show>
    </span>
  );
}

export default KeepToggle;
