import { Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Icon } from '../../shared/Icon';
import { usePhoneSignal } from '../../views/media';
import { FileRail, type RailFile } from './FileRail';
import './Changes.css';

export interface ChangesShellProps {
  title: string;
  subtitle?: JSX.Element;
  onClose: () => void;
  /** Scope picker and toggles. */
  toolbar?: JSX.Element;
  /** Shown instead of the files while the diff loads or when it failed. */
  status?: { kind: 'loading' | 'error' | 'empty'; text: string } | null;
  files: readonly RailFile[];
  selected: string | null;
  onSelect: (key: string | null) => void;
  onToggleSeen?: (key: string, seen: boolean) => void;
  multiRepo?: boolean;
  /** Above the file list (seen progress). */
  railHeader?: JSX.Element;
  /** The selected file. */
  pane?: JSX.Element;
  /** A side panel (the Change Guide). */
  aside?: JSX.Element;
  /** The sticky bar at the bottom (the verdict). */
  footer?: JSX.Element;
  onKeyDown?: (e: KeyboardEvent) => void;
  testId?: string;
}

/**
 * The changes drawer's frame: header, toolbar, the file rail beside the selected file
 * (on a phone the rail is a full-width list and a file opens over it with a back button),
 * an optional side panel and a sticky footer.
 */
export function ChangesShell(props: ChangesShellProps) {
  const phone = usePhoneSignal();
  const showRail = () => !phone() || !props.selected;
  const showPane = () => !phone() || !!props.selected;
  return (
    <div class="flex h-full min-h-0 flex-col bg-[var(--sy-surface-1)]" data-testid={props.testId ?? 'changes-drawer'} onKeyDown={(e) => props.onKeyDown?.(e)}>
      <header class="flex items-center gap-2 border-b border-[var(--sy-hairline)] px-3 py-2 shrink-0" data-dialog-header="">
        <Icon name="file-edit" size={14} class="shrink-0 text-[var(--sy-text-secondary)]" />
        <div class="min-w-0 flex-1">
          <h2 class="m-0 truncate fs-13.5 font-semibold text-[var(--sy-text)]" data-testid="changes-title">
            {props.title}
          </h2>
          <Show when={props.subtitle}>
            <div class="truncate fs-11.5 text-[var(--sy-text-muted)]">{props.subtitle}</div>
          </Show>
        </div>
        <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Close" data-testid="changes-close" onClick={() => props.onClose()}>
          <Icon name="close" size={14} />
        </button>
      </header>
      <Show when={props.toolbar}>
        <div class="flex flex-wrap items-center gap-x-2 gap-y-1.5 border-b border-[var(--sy-hairline)] px-3 py-1.5 fs-12 shrink-0" role="toolbar" aria-label="Changes" data-testid="changes-toolbar">
          {props.toolbar}
        </div>
      </Show>
      <div class="flex min-h-0 flex-1">
        <Show when={showRail()}>
          <aside class={['flex min-h-0 flex-col border-r border-[var(--sy-hairline)]', phone() ? 'w-full' : 'w-[min(320px,32%)] shrink-0']}>
            <Show when={props.railHeader}>
              <div class="border-b border-[var(--sy-hairline)] px-3 py-1.5 fs-11.5 text-[var(--sy-text-secondary)]">{props.railHeader}</div>
            </Show>
            <Show
              when={!props.status}
              fallback={
                <p
                  class={['m-0 px-3 py-4 fs-12', props.status?.kind === 'error' ? 'text-[var(--sy-red)]' : 'text-[var(--sy-text-muted)]']}
                  role={props.status?.kind === 'error' ? 'alert' : 'status'}
                  data-testid="changes-status"
                >
                  {props.status?.text}
                </p>
              }
            >
              <FileRail
                class="flex-1"
                files={props.files}
                selected={props.selected}
                onSelect={(k) => props.onSelect(k)}
                onToggleSeen={props.onToggleSeen}
                multiRepo={props.multiRepo}
              />
            </Show>
          </aside>
        </Show>
        <Show when={showPane()}>
          <main class="min-h-0 min-w-0 flex-1">
            <Show
              when={props.selected && props.pane}
              fallback={
                <div class="flex h-full items-center justify-center p-6 fs-12.5 text-[var(--sy-text-muted)]" role="status">
                  Pick a file to see its changes.
                </div>
              }
            >
              {props.pane}
            </Show>
          </main>
        </Show>
        <Show when={props.aside && !phone()}>
          <aside class="flex w-[min(340px,30%)] min-h-0 shrink-0 flex-col border-l border-[var(--sy-hairline)]">{props.aside}</aside>
        </Show>
      </div>
      <Show when={props.aside && phone() && !props.selected}>
        <div class="max-h-[40%] min-h-0 overflow-y-auto border-t border-[var(--sy-hairline)]">{props.aside}</div>
      </Show>
      <Show when={props.footer}>
        <footer class="border-t border-[var(--sy-hairline)] bg-[var(--sy-bg-chrome)] px-3 py-2 shrink-0" data-testid="changes-footer">
          {props.footer}
        </footer>
      </Show>
    </div>
  );
}
