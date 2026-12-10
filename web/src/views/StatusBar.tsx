import { createMemo } from 'solid-js';
import { useApp } from '../core/app-context';
import { FooterUsage } from '../layout/FooterUsage';
import { Contained } from '../shared/Contained';
import { Icon } from '../shared/Icon';
import { Tooltip } from '../shared/Tooltip';

/**
 * The status bar along the bottom of every mode: the connection to the hub at the left
 * and the agents' usage at the right. Machines and their load are the Work Pipeline's
 * and the Fleet view's to show.
 */
export function StatusBar() {
  const app = useApp();

  /**
   * The connection to the hub: a joined link when the socket is up (dim while no machine
   * is online), a broken one in amber when it is not.
   */
  const connection = createMemo(() => {
    const s = app.socket.state();
    if (s !== 'connected') {
      return {
        linked: false,
        tone: 'text-[var(--sy-amber)]',
        label: s === 'connecting' ? 'Connecting to the hub…' : 'Not connected to the hub',
      };
    }
    const n = app.ui.onlineCount();
    if (n === 0) {
      return {
        linked: true,
        tone: 'text-[var(--sy-text-muted)]',
        label: 'Connected to the hub; no machine online',
      };
    }
    return {
      linked: true,
      tone: 'text-[var(--sy-text-secondary)]',
      label: `Connected to the hub; ${n} machine${n === 1 ? '' : 's'} online`,
    };
  });

  return (
    <div class="hidden md:block shrink-0">
      <footer
        class="relative flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-1 fs-12 text-[var(--sy-text-secondary)] bg-[var(--sy-bg-chrome)] border-t border-[var(--sy-hairline)]"
        aria-label="Connection and usage"
        data-testid="status-bar"
      >
        <Tooltip text={connection().label}>
          <span
            class={['inline-flex items-center justify-center w-4 h-4', connection().tone]}
            role="img"
            aria-label={connection().label}
            data-testid="connection-mark"
            data-linked={connection().linked ? 'true' : 'false'}
          >
            <Icon name={connection().linked ? 'connected' : 'disconnected'} size={14} />
          </span>
        </Tooltip>

        <span class="flex-1" />
        <Contained name="Usage" inline>
          <FooterUsage />
        </Contained>
      </footer>
    </div>
  );
}

export default StatusBar;
