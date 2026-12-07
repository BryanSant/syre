import { Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import { busyLine, clock } from '../../core/state/update.store';
import { Icon } from '../../shared/Icon';

/**
 * The one-line update banner (SYR-JT1GV): shown while the hub restarts on a new version,
 * and while machines are closed to new work for an update, with the countdown to the
 * deadline and Update now.
 */
export function UpdateBanner() {
  const app = useApp();

  const canForce = createMemo(() => app.updates.closed().some((m) => m.state === 'waiting'));

  const line = createMemo(() => {
    const st = app.updates.status();
    if (!st) return '';
    if (st.phase === 'restarting') {
      return `Syre is restarting on ${st.latest || 'the new version'}; this page reconnects by itself.`;
    }
    const closed = app.updates.closed();
    if (!closed.length) return '';
    const version = st.current;
    if (closed.length === 1) {
      const m = closed[0];
      if (m.state !== 'waiting') {
        return `Updating Syre on ${m.name} to ${version}. New work for it waits until it is back.`;
      }
      const busy = busyLine(m);
      const when = app.updates.secondsLeft() > 0 ? ` in ${clock(app.updates.secondsLeft())}` : ' now';
      return busy
        ? `Syre ${version} updates ${m.name}${when} (${busy}).`
        : `Updating Syre on ${m.name} to ${version}.`;
    }
    const waiting = closed.filter((m) => m.state === 'waiting').length;
    const when =
      waiting && app.updates.secondsLeft() > 0
        ? `; busy ones at the latest in ${clock(app.updates.secondsLeft())}`
        : '';
    return `Updating Syre on ${closed.length} machines to ${version}${when}. New work for them waits until they are back.`;
  });

  return (
    <Show when={line()}>
      {(text) => (
        <div
          role="status"
          data-testid="update-banner"
          class="flex items-center gap-2 px-3.5 py-1.5 bg-[var(--sy-blue-soft)] fs-12 text-[var(--sy-blue)] shrink-0"
        >
          <Icon name="release" size={12} />
          <span class="flex-1 min-w-0 truncate">{text()}</span>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="update-banner-details"
            onClick={() => app.ui.updatesOpen.set(true)}
          >
            Details
          </button>
          <Show when={canForce()}>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              data-testid="update-banner-now"
              disabled={app.updates.busy()}
              onClick={() => void app.updates.updateNow()}
            >
              Update now
            </button>
          </Show>
        </div>
      )}
    </Show>
  );
}

export default UpdateBanner;
