import { Tooltip as KTooltip } from '@kobalte/core/tooltip';
import { Show, createEffect, createMemo, createSignal, createUniqueId } from 'solid-js';
import type { JSX } from '@solidjs/web';

export type TooltipPlacement = 'top' | 'bottom' | 'left' | 'right';

export interface TooltipProps {
  /** Body text of the tooltip. When text, title, and content are all empty, no tooltip opens. */
  text?: string | null;
  /** Optional bold header line rendered above the tooltip text. */
  title?: string | null;
  /** Optional rich JSX body rendered lazily while the tooltip is open. */
  content?: () => JSX.Element;
  /** Plain-text accessible description when using `content` (defaults to title + text). */
  ariaText?: string | null;
  /** Preferred side; flips automatically when it would leave the viewport. Default: 'top'. */
  placement?: TooltipPlacement;
  /** Wrap long single-line text across multiple lines instead of truncating at 280px. */
  wrap?: boolean;
  /** Disable tooltip opening without unmounting children. */
  disabled?: boolean;
  /** Only open when the wrapped text is cut off (it repeats the visible text otherwise). */
  whenTruncated?: boolean;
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

/** Whether el (or a `.truncate` element in it) shows less than its text. */
function isTruncated(el: HTMLElement | undefined): boolean {
  if (!el) return false;
  const cut = (e: Element) => e.scrollWidth > e.clientWidth + 1 || e.scrollHeight > e.clientHeight + 1;
  if (cut(el)) return true;
  for (const t of el.querySelectorAll('.truncate, [data-truncate]')) {
    if (cut(t)) return true;
  }
  const first = el.firstElementChild;
  return !!first && cut(first);
}

const DISPLAY_CLASSES = new Set([
  'block',
  'inline',
  'inline-block',
  'flex',
  'inline-flex',
  'grid',
  'inline-grid',
  'contents',
  'hidden',
]);

/**
 * Whether a trigger class sets the wrapper's display itself (`block`, `flex`…), so the
 * default `inline-flex items-center` must not compete with it. Whole, unprefixed class
 * names only: `flex-1`, `flex-col` and `overflow-hidden` set no display.
 */
export function setsDisplay(cls: string | undefined): boolean {
  return (cls ?? '').split(/\s+/).some((c) => DISPLAY_CLASSES.has(c));
}

/** The control the tooltip describes: the wrapper's first element (not the sr-only text). */
function controlOf(trigger: HTMLElement | undefined): HTMLElement | null {
  const first = trigger?.firstElementChild;
  return first instanceof HTMLElement && !first.hasAttribute('data-tooltip-text') ? first : null;
}

/**
 * Lightweight `@kobalte/core/tooltip` wrapper styled with Syre's `--sy-tip-*` pill tokens.
 * Uses `as="span"` on `Tooltip.Trigger` so wrapping `<button>` or interactive elements never
 * produces invalid nested buttons.
 *
 * - The wrapper is always rendered, so the control inside never remounts when the text
 *   turns empty or back (focus and hover stay).
 * - Hover opens it after `openDelay`; keyboard focus on the control (`:focus-visible`)
 *   opens it at once; Escape, blur and pointer down close it.
 * - The text is linked to the control itself with `aria-describedby` (an sr-only copy),
 *   skipped when it repeats the control's aria-label.
 */
export function Tooltip(props: TooltipProps) {
  const textId = `sy-tip-${createUniqueId()}`;
  let trigger: HTMLSpanElement | undefined;
  const [open, setOpen] = createSignal(false);

  const trimmedTitle = createMemo(() => (props.title ?? '').trim());
  const trimmedText = createMemo(() => (props.text ?? '').trim());
  const hasRichContent = createMemo(() => typeof props.content === 'function');
  const hasContent = createMemo(
    () => !props.disabled && (trimmedTitle().length > 0 || trimmedText().length > 0 || hasRichContent()),
  );
  const description = createMemo(() => {
    const explicit = (props.ariaText ?? '').trim();
    if (explicit) return explicit;
    return [trimmedTitle(), trimmedText()].filter(Boolean).join('\n');
  });
  const isMultiline = createMemo(
    () =>
      !!props.wrap ||
      hasRichContent() ||
      trimmedText().includes('\n') ||
      (trimmedTitle().length > 0 && trimmedText().length > 0),
  );

  const allowed = () => hasContent() && (!props.whenTruncated || isTruncated(trigger));

  // aria-describedby on the control, unless the tooltip only repeats its label.
  createEffect(
    () => ({ desc: description(), on: hasContent() }),
    ({ desc, on }) => {
      const el = controlOf(trigger);
      if (!el) return;
      const label = (el.getAttribute('aria-label') ?? '').trim().toLowerCase();
      const ids = (el.getAttribute('aria-describedby') ?? '').split(/\s+/).filter((x) => x && x !== textId);
      if (on && desc && label !== desc.toLowerCase()) ids.push(textId);
      if (ids.length) el.setAttribute('aria-describedby', ids.join(' '));
      else el.removeAttribute('aria-describedby');
    },
  );

  const hasDisplayClass = createMemo(() => setsDisplay(props.triggerClass));

  return (
    <KTooltip
      open={open() && hasContent()}
      onOpenChange={(next) => setOpen(next && allowed())}
      disabled={!hasContent()}
      openDelay={props.openDelay ?? 450}
      closeDelay={props.closeDelay ?? 120}
      skipDelayDuration={600}
      placement={props.placement ?? 'top'}
      gutter={6}
    >
      <KTooltip.Trigger
        as="span"
        ref={(el: HTMLSpanElement) => {
          trigger = el;
        }}
        class={[{ 'inline-flex items-center': !hasDisplayClass() }, 'min-w-0 max-w-full', props.triggerClass]}
        onFocusIn={(e: FocusEvent) => {
          const t = e.target as HTMLElement | null;
          if (t?.matches?.(':focus-visible') && allowed()) setOpen(true);
        }}
        onFocusOut={() => setOpen(false)}
        onKeyDown={(e: KeyboardEvent) => {
          if (e.key === 'Escape') setOpen(false);
        }}
      >
        {props.children}
        <Show when={hasContent() && description()}>
          <span id={textId} class="sy-sr-only" data-tooltip-text="">
            {description()}
          </span>
        </Show>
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
          <Show when={props.content}>
            {(render) => (
              <div
                class="sy-tip-rich"
                style={{
                  '--sy-text': 'var(--sy-tip-fg)',
                  '--sy-text-secondary': 'color-mix(in srgb, var(--sy-tip-fg) 78%, transparent)',
                  '--sy-text-muted': 'color-mix(in srgb, var(--sy-tip-fg) 62%, transparent)',
                  '--sy-text-code': 'var(--sy-tip-fg)',
                  '--sy-bg-canvas': 'var(--sy-tip-bg)',
                }}
              >
                {render()()}
              </div>
            )}
          </Show>
        </KTooltip.Content>
      </KTooltip.Portal>
    </KTooltip>
  );
}

export default Tooltip;
