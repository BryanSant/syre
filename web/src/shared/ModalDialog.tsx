import { Dialog } from '@kobalte/core/dialog';
import { Show, createEffect, onSettled, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Icon } from './Icon';
import { fadeOutDetached } from './motion/motion';

export type ModalAlign = 'center' | 'top' | 'sheet';

const FOCUSABLE =
  'button, [href], input:not([type="hidden"]), select, textarea, [tabindex]:not([tabindex="-1"]), [contenteditable="true"]';

export interface ModalDialogProps {
  /** Controlled open state. */
  open: boolean;
  /** Called when the dialog opens or closes (Escape, backdrop click, or close button). */
  onOpenChange: (open: boolean) => void;
  /** Optional visible heading rendered inside a standard header with a close button. */
  title?: string;
  /** Accessible name when there is no visible `title` or `labelledBy`. */
  label?: string;
  /** id of a heading element inside `children` that names the dialog. */
  labelledBy?: string;
  /** id of an element inside `children` that describes the dialog. */
  describedBy?: string;
  /** Extra classes for the visible modal panel (width, padding, colors). */
  panelClass?: string;
  /** Layout alignment: centered modal, top-offset palette, or mobile bottom sheet. Default: 'center'. */
  align?: ModalAlign;
  /** Optional `data-testid` on the modal content surface. */
  testId?: string;
  /**
   * Leave focus where the caller puts it when the dialog closes (no return to the opener):
   * read at close, e.g. a confirm whose action focuses something else.
   */
  noRestoreFocus?: boolean;
  children?: JSX.Element;
}

/**
 * The panel leaving: a dialog lifts a little, a sheet sinks toward the bottom edge. On
 * `transform`, which composes with the centering `translate` of the panel's classes.
 */
const PANEL_OUT: Keyframe[] = [
  { opacity: 1, transform: 'none' },
  { opacity: 0, transform: 'translateY(-4px) scale(0.98)' },
];
const SHEET_OUT: Keyframe[] = [
  { opacity: 1, transform: 'none' },
  { opacity: 0, transform: 'translateY(24px)' },
];

/**
 * Lives inside the dialog's portal, so it is disposed whenever the dialog goes, whether it
 * closed or its owner unmounted it, and the backdrop and panel then fade out.
 */
function FadeOnClose(props: { surfaces: () => Array<HTMLElement | undefined>; sheet: boolean }) {
  onSettled(() => () => {
    const [overlay, panel] = props.surfaces();
    const sheet = untrack(() => props.sheet);
    fadeOutDetached([overlay, panel], [undefined, sheet ? SHEET_OUT : PANEL_OUT]);
  });
  return null;
}

/**
 * Accessible modal / bottom-sheet shell built on `@kobalte/core/dialog`.
 * Provides inert background, focus trap, Escape & backdrop dismissal, focus restoration,
 * and `[data-dialog-focus]` / `[autofocus]` initial focus preference.
 */
export function ModalDialog(props: ModalDialogProps) {
  let contentEl: HTMLElement | undefined;
  let overlayEl: HTMLElement | undefined;
  let previouslyFocused: HTMLElement | null = null;

  const capturePreviouslyFocused = () => {
    if (typeof document === 'undefined') return;
    const active = document.activeElement;
    if (
      active instanceof HTMLElement &&
      active !== document.body &&
      active !== document.documentElement &&
      (!contentEl || !contentEl.contains(active))
    ) {
      previouslyFocused = active;
    }
  };

  // Capture the opener synchronously on setup for dialogs mounted inside `<Show when={open()}>`.
  capturePreviouslyFocused();

  const restoreFocus = () => {
    const target = previouslyFocused;
    previouslyFocused = null;
    if (untrack(() => props.noRestoreFocus)) return;
    if (!target || !target.isConnected || typeof document === 'undefined') return;
    const focusIfSafe = () => {
      if (!target.isConnected) return;
      const active = document.activeElement;
      if (active === target) return;
      if (
        active instanceof HTMLElement &&
        active !== document.body &&
        active !== document.documentElement &&
        (!contentEl || !contentEl.contains(active))
      ) {
        return;
      }
      target.focus({ preventScroll: true });
    };
    focusIfSafe();
    queueMicrotask(focusIfSafe);
    if (typeof requestAnimationFrame !== 'undefined') {
      requestAnimationFrame(focusIfSafe);
    }
  };

  createEffect(
    () => props.open,
    (isOpen) => {
      if (!isOpen) {
        previouslyFocused = null;
        return;
      }
      if (!previouslyFocused) capturePreviouslyFocused();
      return () => {
        restoreFocus();
      };
    },
  );

  const align = () => props.align ?? 'center';

  const handleOpenAutoFocus = (event: Event) => {
    const panel = contentEl;
    if (!panel) return;
    const explicit = panel.querySelector<HTMLElement>('[data-dialog-focus], [autofocus]');
    if (explicit && !explicit.matches(':disabled')) {
      event.preventDefault();
      explicit.focus({ preventScroll: true });
      return;
    }
    // Else the first control outside the dialog's own header (its Close button is never
    // where focus starts).
    const first = [...panel.querySelectorAll<HTMLElement>(FOCUSABLE)].find(
      (el) => !el.closest('[data-dialog-header], [hidden], [inert]') && !el.matches(':disabled'),
    );
    if (first) {
      event.preventDefault();
      first.focus({ preventScroll: true });
    }
  };

  const handleCloseAutoFocus = (event: Event) => {
    if (untrack(() => props.noRestoreFocus)) event.preventDefault();
  };

  return (
    <Dialog open={props.open} onOpenChange={(next) => props.onOpenChange(next)} modal={true}>
      <Dialog.Portal>
        <FadeOnClose surfaces={() => [overlayEl, contentEl]} sheet={align() === 'sheet'} />
        <Dialog.Overlay
          ref={(el) => {
            overlayEl = el;
          }}
          class="sy-backdrop fixed inset-0 z-40"
        />
        <Dialog.Content
          ref={(el) => {
            contentEl = el;
          }}
          aria-label={!props.title ? props.label || undefined : undefined}
          aria-labelledby={!props.title ? props.labelledBy || undefined : undefined}
          aria-describedby={props.describedBy || undefined}
          data-testid={props.testId}
          onOpenAutoFocus={handleOpenAutoFocus}
          onCloseAutoFocus={handleCloseAutoFocus}
          class={[
            'fixed z-50 outline-none',
            {
              'sy-modal sy-modal-fit top-1/2 left-1/2 -translate-x-1/2 -translate-y-1/2 overflow-y-auto':
                align() === 'center',
              'sy-modal sy-modal-fit-top top-[12vh] left-1/2 -translate-x-1/2 overflow-y-auto':
                align() === 'top',
              'sy-modal-fit-sheet inset-x-0 bottom-0 flex flex-col rounded-t-[22px] bg-[var(--sy-surface-2)] shadow-[var(--sy-modal-shadow)] sy-drawer-bottom sm:inset-auto sm:top-1/2 sm:left-1/2 sm:-translate-x-1/2 sm:-translate-y-1/2 sm:rounded-[var(--sy-radius-xl)] sm:sy-modal':
                align() === 'sheet',
            },
            props.panelClass,
          ]}
        >
          <Show when={align() === 'sheet'}>
            <div
              class="mx-auto mt-2.5 h-1 w-10 shrink-0 rounded-full bg-[var(--sy-raised-strong)] sm:hidden"
              aria-hidden="true"
            />
          </Show>
          <Show when={props.title}>
            {(title) => (
              <header
                class="flex items-center justify-between gap-3 border-b border-[var(--sy-hairline)] px-4 py-3"
                data-dialog-header=""
              >
                <Dialog.Title class="m-0 truncate fs-14 font-semibold text-[var(--sy-text)]">
                  {title()}
                </Dialog.Title>
                <Dialog.CloseButton class="sy-icon-btn sy-icon-btn-sm" aria-label="Close">
                  <Icon name="close" size={14} />
                </Dialog.CloseButton>
              </header>
            )}
          </Show>
          {props.children}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog>
  );
}

export { Dialog };
export default ModalDialog;
