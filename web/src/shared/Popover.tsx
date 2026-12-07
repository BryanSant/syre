import {
  Popover as KPopover,
  usePopoverContext,
  type PopoverContentProps,
  type PopoverRootProps,
  type PopoverTriggerProps,
} from '@kobalte/core/popover';
import type { PolymorphicProps } from '@kobalte/core/polymorphic';
import { Show, omit, onSettled, untrack } from 'solid-js';
import type { JSX, ValidComponent } from '@solidjs/web';
import { fadeOutDetached } from './motion/motion';
import { usePhoneSignal } from '../views/media';

export type PopoverPlacement =
  | 'top-start'
  | 'top-end'
  | 'bottom-start'
  | 'bottom-end'
  | 'top'
  | 'bottom'
  | 'left'
  | 'right';

export type PopoverRole = 'menu' | 'listbox' | 'dialog';

const ITEM_SELECTOR = '[role="menuitem"],[role="menuitemradio"],[role="menuitemcheckbox"]';

/** Where focus starts in a panel: its [autofocus] or first field, else the checked or first item, else the panel. */
function focusInitial(panel: HTMLElement): void {
  const auto = panel.querySelector<HTMLElement>('[autofocus],input:not([type="hidden"]),textarea');
  if (auto) {
    auto.focus({ preventScroll: true });
    return;
  }
  const items = Array.from(panel.querySelectorAll<HTMLElement>(ITEM_SELECTOR)).filter(
    (el) => el.getAttribute('aria-disabled') !== 'true' && !(el as HTMLButtonElement).disabled,
  );
  const checked = items.find((i) => i.getAttribute('aria-checked') === 'true');
  (checked ?? items[0] ?? panel).focus({ preventScroll: true });
}

/**
 * Kobalte's popover root, modal on phone widths: there the panel is a bottom sheet over a
 * scrim (`.sy-popover-panel` in styles.css), so a tap outside closes it without reaching
 * the page under it, and focus stays in the sheet.
 */
function SheetRoot(props: PopoverRootProps) {
  const phone = usePhoneSignal();
  return <KPopover {...props} modal={props.modal ?? phone()} />;
}

/** Kobalte's trigger, which also opens the popover on ArrowDown or ArrowUp. */
function SheetTrigger<T extends ValidComponent = 'button'>(props: PolymorphicProps<T, PopoverTriggerProps<T>>) {
  const ctx = usePopoverContext();
  const others = omit(props as PolymorphicProps<'button', PopoverTriggerProps<'button'>>, 'onKeyDown');
  const onKeyDown = (ev: KeyboardEvent) => {
    const own = (props as { onKeyDown?: unknown }).onKeyDown;
    if (typeof own === 'function') (own as (ev: KeyboardEvent) => void)(ev);
    if (ev.defaultPrevented || ctx.isOpen()) return;
    if (ev.key === 'ArrowDown' || ev.key === 'ArrowUp') {
      ev.preventDefault();
      ctx.toggle();
    }
  };
  return <KPopover.Trigger {...others} onKeyDown={onKeyDown} />;
}

/**
 * Kobalte's content in a portal, as Syre's popover panel: anchored on wider screens, a
 * bottom sheet on phones, and it fades out when it closes.
 */
function SheetContent<T extends ValidComponent = 'div'>(props: PolymorphicProps<T, PopoverContentProps<T>>) {
  return (
    <KPopover.Portal>
      <SheetPanel {...(props as PolymorphicProps<'div', PopoverContentProps<'div'>>)} />
    </KPopover.Portal>
  );
}

/** The open panel: created when the popover opens, disposed (and faded out) when it closes. */
function SheetPanel(props: PolymorphicProps<'div', PopoverContentProps<'div'>>) {
  const ctx = usePopoverContext();
  let panel: HTMLElement | undefined;
  // A click or focus elsewhere closed it: focus stays where the user put it.
  let interactedOutside = false;
  const others = omit(props, 'class', 'ref', 'onInteractOutside');
  onSettled(() => {
    // Kobalte's positioner wraps the panel; on phones it is the sheet's frame and scrim.
    const frame = panel?.parentElement?.hasAttribute('data-popper-positioner') ? panel.parentElement : panel;
    // A modal popover (phones) has Kobalte's focus trap, which moves focus in and back out.
    // A non-modal one has none: focus goes into the panel here, and back to the trigger
    // when the panel closes with focus still in it (Escape, choosing an item).
    const modal = untrack(() => ctx.isModal());
    if (!modal && panel && !panel.contains(document.activeElement)) {
      const ev = new CustomEvent('focusScope.autoFocusOnMount', { cancelable: true });
      const own = untrack(() => props.onOpenAutoFocus);
      if (typeof own === 'function') own(ev);
      if (!ev.defaultPrevented) focusInitial(panel);
    }
    return () => {
      const active = document.activeElement;
      const focusWasInside =
        !!panel && !interactedOutside && (panel.contains(active) || active === document.body || active === null);
      fadeOutDetached([frame]);
      if (!modal && focusWasInside) {
        const trigger = untrack(() => ctx.triggerRef());
        queueMicrotask(() => {
          const now = document.activeElement;
          if (trigger?.isConnected && (now === document.body || now === null)) trigger.focus({ preventScroll: true });
        });
      }
    };
  });
  return (
    <KPopover.Content
      data-kb-top-layer=""
      {...others}
      ref={[
        (el: HTMLElement) => {
          panel = el;
        },
        props.ref,
      ]}
      onInteractOutside={(ev: CustomEvent) => {
        interactedOutside = true;
        const own = props.onInteractOutside;
        if (typeof own === 'function') own(ev as Parameters<typeof own>[0]);
      }}
      class={['sy-popover-panel', props.class]}
    />
  );
}

/**
 * The parts of an anchored popover, for a trigger or panel the `Popover` component below
 * doesn't fit: Kobalte's parts with Syre's phone sheet, trigger keys and closing fade.
 * `Content` brings its own portal.
 */
export const SyPopover = Object.assign(SheetRoot, {
  Anchor: KPopover.Anchor,
  Trigger: SheetTrigger,
  Content: SheetContent,
});

export interface PopoverProps {
  /** Controlled open state. */
  open?: boolean;
  /** Default open state when uncontrolled. */
  defaultOpen?: boolean;
  /** Called when the open state changes. */
  onOpenChange?: (open: boolean) => void;
  /** Accessible name for the popover panel. */
  label: string;
  /** Trigger element or label rendered inside `Popover.Trigger`. */
  trigger?: JSX.Element;
  /** Polymorphic element/component for `Popover.Trigger` (e.g. `ChipTrigger`, `'button'`). */
  triggerAs?: ValidComponent;
  /** Extra classes for `Popover.Trigger`. */
  triggerClass?: string;
  /** Optional `data-testid` on `Popover.Trigger`. */
  triggerTestId?: string;
  /** Optional `aria-label` on `Popover.Trigger`. */
  triggerAriaLabel?: string;
  /** ARIA role on the panel. Default: 'dialog'. */
  role?: PopoverRole;
  /** Preferred placement relative to the trigger. Default: 'top-start'. */
  placement?: PopoverPlacement;
  /** Extra classes for the popover panel (`.sy-menu`). */
  panelClass?: string;
  /** Optional `data-testid` on the popover panel. */
  panelTestId?: string;
  /** Close automatically when a menuitem inside the panel is clicked. Default: true for `role="menu"`. */
  closeOnSelect?: boolean;
  /** Gap in px between anchor and panel. Default: 8. */
  gutter?: number;
  children?: JSX.Element;
}

function PopoverPanelInner(props: {
  label: string;
  role: PopoverRole;
  placement: PopoverPlacement;
  panelClass?: string;
  panelTestId?: string;
  closeOnSelect: boolean;
  children?: JSX.Element;
}) {
  const ctx = usePopoverContext();
  let panelEl: HTMLElement | undefined;

  const items = () => {
    if (!panelEl) return [];
    return Array.from(panelEl.querySelectorAll<HTMLElement>(ITEM_SELECTOR)).filter(
      (el) => el.getAttribute('aria-disabled') !== 'true' && !(el as HTMLButtonElement).disabled,
    );
  };

  const handleOpenAutoFocus = (event: Event) => {
    const panel = panelEl;
    if (!panel) return;
    const auto = panel.querySelector<HTMLElement>('[autofocus],input,textarea');
    if (auto) {
      event.preventDefault();
      auto.focus({ preventScroll: true });
      return;
    }
    if (props.role === 'menu') {
      const list = items();
      const checked = list.find((i) => i.getAttribute('aria-checked') === 'true');
      const target = checked ?? list[0];
      if (target) {
        event.preventDefault();
        target.focus({ preventScroll: true });
      }
    }
  };

  const handleKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === 'Tab' && props.role !== 'dialog') {
      ctx.close();
      return;
    }
    if (props.role !== 'menu') return;
    const list = items();
    if (list.length === 0) return;
    const idx = list.indexOf(document.activeElement as HTMLElement);
    let next: number;
    switch (ev.key) {
      case 'ArrowDown':
        next = idx < 0 ? 0 : (idx + 1) % list.length;
        break;
      case 'ArrowUp':
        next = idx < 0 ? list.length - 1 : (idx - 1 + list.length) % list.length;
        break;
      case 'Home':
        next = 0;
        break;
      case 'End':
        next = list.length - 1;
        break;
      default:
        return;
    }
    ev.preventDefault();
    list[next]?.focus();
  };

  const handleClick = (ev: MouseEvent) => {
    if (!props.closeOnSelect) return;
    const item = (ev.target as HTMLElement | null)?.closest<HTMLElement>(ITEM_SELECTOR);
    if (item && item.getAttribute('aria-disabled') !== 'true') {
      queueMicrotask(() => ctx.close());
    }
  };

  return (
    <SheetContent
      ref={(el: HTMLElement) => {
        panelEl = el;
      }}
      role={props.role}
      aria-label={props.label}
      aria-orientation={props.role === 'menu' ? 'vertical' : undefined}
      data-testid={props.panelTestId}
      onOpenAutoFocus={handleOpenAutoFocus}
      onKeyDown={handleKeyDown}
      onClick={handleClick}
      class={[
        'sy-menu z-50 outline-none max-w-[calc(100vw-16px)]',
        { 'sy-menu-up': props.placement.startsWith('top') },
        props.panelClass,
      ]}
    >
      {props.children}
    </SheetContent>
  );
}

/**
 * Anchored elevated popover built on `@kobalte/core/popover`, styled with Syre's `.sy-menu`
 * surface; a bottom sheet on phones. ArrowDown/ArrowUp on the trigger open it, and with
 * `role="menu"` the arrows, Home and End move between the items.
 */
export function Popover(props: PopoverProps) {
  const role = () => props.role ?? 'dialog';
  const placement = () => props.placement ?? 'top-start';
  const closeOnSelect = () => props.closeOnSelect ?? role() === 'menu';

  return (
    <SheetRoot
      open={props.open}
      defaultOpen={props.defaultOpen}
      onOpenChange={(next) => props.onOpenChange?.(next)}
      placement={placement()}
      gutter={props.gutter ?? 8}
    >
      <Show when={props.trigger !== undefined}>
        <SheetTrigger
          as={props.triggerAs ?? 'button'}
          class={props.triggerClass}
          data-testid={props.triggerTestId}
          aria-label={props.triggerAriaLabel}
        >
          {props.trigger}
        </SheetTrigger>
      </Show>
      <PopoverPanelInner
        label={props.label}
        role={role()}
        placement={placement()}
        panelClass={props.panelClass}
        panelTestId={props.panelTestId}
        closeOnSelect={closeOnSelect()}
      >
        {props.children}
      </PopoverPanelInner>
    </SheetRoot>
  );
}

export { usePopoverContext };
export default Popover;
