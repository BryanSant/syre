import { Loading, createMemo, lazy } from 'solid-js';
import type { WorkItem } from '../../core/state/work-logic';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';

const XtermPane = lazy(() => import('../../features/terminal/XtermPane'));

export interface TerminalTabProps {
  item: WorkItem;
  onCloseTab: () => void;
  class?: string;
}

/**
 * Lightweight utility chrome for a manual shell tab (SYR-82KQ8): shows the target
 * machine, working folder, and a close action—no agent-session controls (GOAL/NOW,
 * Take control / Hand back, Hold, Placement why, Keep, Pin to Observe).
 */
export function TerminalTab(props: TerminalTabProps) {
  const cwd = createMemo(() => props.item.task?.workdir?.trim() || '~');

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]}>
      <div
        class="flex items-center gap-2.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5"
        data-testid="terminal-strip"
      >
        <Icon name="shell" size={14} class="text-[var(--sy-text-secondary)] shrink-0" />
        <span class="font-medium text-[var(--sy-text)] truncate" data-testid="terminal-machine">
          {props.item.machine || 'Terminal'}
        </span>
        <Tooltip text={cwd()} triggerClass="flex-1 min-w-0">
          <span
            class="font-mono-ide fs-11.5 text-[var(--sy-text-muted)] truncate block w-full"
            data-testid="terminal-cwd"
          >
            {cwd()}
          </span>
        </Tooltip>
        <Tooltip text="Close terminal and end its shell">
          <button
            type="button"
            class="sy-btn sy-btn-sm shrink-0"
            data-testid="terminal-close"
            onClick={() => props.onCloseTab()}
          >
            Close
          </button>
        </Tooltip>
      </div>
      <div class="flex-1 min-h-0">
        <Loading
          fallback={
            <div
              class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
              role="status"
            >
              Loading terminal…
            </div>
          }
        >
          <XtermPane class="block h-full" taskId={props.item.id} visible={true} bare={true} />
        </Loading>
      </div>
    </div>
  );
}

export default TerminalTab;
