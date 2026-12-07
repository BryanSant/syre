import { For, Show, createMemo, createSignal, createUniqueId } from 'solid-js';
import type { AgentApprovalMode } from '../../../core/models/agent-chat.models';
import { ChipTrigger } from '../../../shared/ChipTrigger';
import { Icon } from '../../../shared/Icon';
import { KPopover } from '../../../shared/Popover';
import { Tooltip } from '../../../shared/Tooltip';
import { approvalIcon, approvalTone } from './composer-logic';

const ITEM_SELECTOR = '[role="menuitem"],[role="menuitemradio"],[role="menuitemcheckbox"]';

export interface ApprovalPickerProps {
  modes?: readonly AgentApprovalMode[];
  selectedId?: string;
  disabled?: boolean;
  /** e.g. "Applies from the next turn". */
  note?: string;
  onSelect?: (mode: AgentApprovalMode) => void;
}

/** Shield chip + menu of the account's own approval modes (icon, label, description). */
export function ApprovalPicker(props: ApprovalPickerProps) {
  const [open, setOpen] = createSignal(false);
  const uid = createUniqueId();
  let panelEl: HTMLElement | undefined;

  const modes = () => props.modes ?? [];
  const selectedId = () => props.selectedId ?? '';

  const current = createMemo(
    () =>
      modes().find((m) => m.id === selectedId()) ??
      modes().find((m) => m.id === 'auto' && !m.disabled) ??
      modes().find((m) => !m.disabled) ??
      null,
  );
  const tone = createMemo(() => approvalTone(current()));
  const icon = createMemo(() => approvalIcon(current()));

  const reasonId = (m: AgentApprovalMode) => `sy-approval-${uid}-${m.id}-reason`;

  const choose = (m: AgentApprovalMode) => {
    if (m.disabled) return;
    props.onSelect?.(m);
    setOpen(false);
  };

  const menuItems = () => {
    if (!panelEl) return [];
    return Array.from(panelEl.querySelectorAll<HTMLElement>(ITEM_SELECTOR)).filter(
      (el) => el.getAttribute('aria-disabled') !== 'true' && !(el as HTMLButtonElement).disabled,
    );
  };

  const onMenuKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === 'Tab') {
      setOpen(false);
      return;
    }
    const list = menuItems();
    if (!list.length) return;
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

  return (
    <Show when={modes().length > 0}>
      <KPopover
        open={open()}
        onOpenChange={(next) => setOpen(next)}
        placement="top-start"
        gutter={8}
      >
        <Tooltip text={current()?.label ?? 'Approval mode'}>
          <KPopover.Trigger
            as={ChipTrigger}
            data-testid="approval-chip"
            tone={tone()}
            disabled={props.disabled}
            aria-label={`Approval mode: ${current()?.label ?? 'default'}`}
          >
            <Icon name={icon()} size={14} />
            <span class="hidden sm:inline max-w-[130px] truncate">{current()?.label}</span>
          </KPopover.Trigger>
        </Tooltip>

        <KPopover.Portal>
          <KPopover.Content
            data-kb-top-layer=""
            ref={(el) => {
              panelEl = el;
            }}
            role="menu"
            aria-label="Approval mode"
            aria-orientation="vertical"
            class="sy-menu sy-menu-up z-50 outline-none w-[330px] max-w-[calc(100vw-16px)]"
            onKeyDown={onMenuKeyDown}
          >
            <For each={modes()} keyed={(m) => m.id}>
              {(m) => {
                const off = createMemo(() => !!m().disabled);
                const amber = createMemo(() => approvalTone(m()) === 'amber' && !off());
                return (
                  <button
                    type="button"
                    role="menuitemradio"
                    class="sy-menu-item"
                    aria-checked={m().id === selectedId() ? 'true' : 'false'}
                    aria-disabled={off() ? 'true' : undefined}
                    aria-describedby={off() ? reasonId(m()) : undefined}
                    data-mode={m().id}
                    data-disabled={off() ? 'true' : undefined}
                    onClick={() => choose(m())}
                  >
                    <span
                      class={[
                        'mt-0.5 shrink-0',
                        amber()
                          ? 'text-[var(--sy-amber)]'
                          : 'text-[var(--sy-text-secondary)]',
                      ]}
                    >
                      <Icon name={approvalIcon(m())} size={15} />
                    </span>
                    <span class="flex-1 min-w-0">
                      <span
                        class={['sy-menu-label block', { 'text-[var(--sy-amber)]': amber() }]}
                      >
                        {m().label}
                      </span>
                      <Show when={m().description}>
                        {(desc) => <span class="sy-menu-desc block">{desc()}</span>}
                      </Show>
                      <Show when={off()}>
                        <span
                          class="sy-menu-reason"
                          id={reasonId(m())}
                          data-testid="approval-disabled-reason"
                        >
                          <Icon name="lock" size={11} />
                          <span>{m().disabled}</span>
                        </span>
                      </Show>
                    </span>
                    <span class="w-3 shrink-0 self-center flex justify-center">
                      <Show when={m().id === selectedId()}>
                        <span
                          class="h-1.5 w-1.5 rounded-full bg-[var(--sy-text)]"
                          aria-hidden="true"
                        />
                      </Show>
                    </span>
                  </button>
                );
              }}
            </For>

            <Show when={props.note}>
              {(note) => (
                <div class="px-2.5 pt-1.5 pb-1 fs-11 text-[var(--sy-text-muted)]">{note()}</div>
              )}
            </Show>
          </KPopover.Content>
        </KPopover.Portal>
      </KPopover>
    </Show>
  );
}

export default ApprovalPicker;
