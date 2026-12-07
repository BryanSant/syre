import { Tooltip as KTooltip } from '@kobalte/core/tooltip';
import { Show, createMemo } from 'solid-js';
import type { JSX } from '@solidjs/web';

export type TooltipPlacement = 'top' | 'bottom' | 'left' | 'right';

export interface TooltipProps {
  /** Body text of the tooltip. When both text and title are empty, children render unwrapped. */
  text?: string | null;
  /** Optional bold header line rendered above the tooltip text. */
  title?: string | null;
  /** Preferred side; flips automatically when it would leave the viewport. Default: 'top'. */
  placement?: TooltipPlacement;
  /** Wrap long single-line text across multiple lines instead of truncating at 280px. */
  wrap?: boolean;
  /** Disable tooltip opening without unmounting children. */
  disabled?: boolean;
  /** Delay before opening on hover (ms). Default: 450. */
  openDelay?: number;
  /** Delay before closing after leave (ms). Default: 120. */
  closeDelay?: number;
  /** Extra classes on the trigger wrapper span. */
  triggerClass?: string;
  /** Extra classes on the tooltip content pill. */
  contentClass?: string;
  children: JSX.Element;
}

/**
 * Lightweight `@kobalte/core/tooltip` wrapper styled with Syre's `--sy-tip-*` pill tokens.
 * Uses `as="span"` on `Tooltip.Trigger` so wrapping `<button>` or interactive elements never
 * produces invalid nested buttons.
 */
export function Tooltip(props: TooltipProps) {
  const trimmedTitle = createMemo(() => (props.title ?? '').trim());
  const trimmedText = createMemo(() => (props.text ?? '').trim());
  const hasContent = createMemo(() => !props.disabled && (trimmedTitle().length > 0 || trimmedText().length > 0));
  const isMultiline = createMemo(
    () => !!props.wrap || trimmedText().includes('\n') || (trimmedTitle().length > 0 && trimmedText().length > 0),
  );

  return (
    <Show when={hasContent()} fallback={props.children}>
      <KTooltip
        openDelay={props.openDelay ?? 450}
        closeDelay={props.closeDelay ?? 120}
        skipDelayDuration={600}
        placement={props.placement ?? 'top'}
        gutter={6}
      >
        <KTooltip.Trigger as="span" class={['inline-flex items-center', props.triggerClass]}>
          {props.children}
        </KTooltip.Trigger>
        <KTooltip.Portal>
          <KTooltip.Content
            data-kb-top-layer=""
            class={[
              'z-[1000] pointer-events-none! bg-[var(--sy-tip-bg)] text-[var(--sy-tip-fg)] fs-11.5 font-medium leading-[1.3] [filter:drop-shadow(0_4px_10px_rgba(0,0,0,0.38))]',
              {
                'max-w-[280px] rounded-[var(--sy-radius-pill)] px-[10px] py-[5px]': !isMultiline() && !props.wrap,
                'max-w-[360px] rounded-[var(--sy-radius-md)] px-[11px] py-[7px]': isMultiline() && !props.wrap,
                'max-w-[min(520px,calc(100vw-24px))] rounded-[var(--sy-radius-md)] px-[11px] py-[7px]': !!props.wrap,
              },
              props.contentClass,
            ]}
          >
            <KTooltip.Arrow size={12} />
            <Show when={trimmedTitle()}>
              {(title) => <span class="block fs-12.5 font-bold leading-[1.3] mb-[3px]">{title()}</span>}
            </Show>
            <Show when={trimmedText()}>
              {(text) => (
                <span
                  class={[
                    'block',
                    {
                      'whitespace-pre-wrap break-words': !!props.wrap,
                      'whitespace-pre-line break-words': isMultiline() && !props.wrap,
                      'whitespace-nowrap overflow-hidden text-ellipsis': !isMultiline() && !props.wrap,
                    },
                  ]}
                >
                  {text()}
                </span>
              )}
            </Show>
          </KTooltip.Content>
        </KTooltip.Portal>
      </KTooltip>
    </Show>
  );
}

export default Tooltip;
