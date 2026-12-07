import { For, Show, createMemo, createSignal } from 'solid-js';
import type { AgentAccount } from '../../../core/models/agent-chat.models';
import {
  accountHealth,
  billingLabel,
  bindingWindow,
  formatResetTime,
  outOfUsageText,
  spendText,
  usedPercent,
  windowName,
} from '../../../core/models/agent-usage';
import { ChipTrigger } from '../../../shared/ChipTrigger';
import { Icon } from '../../../shared/Icon';
import { KPopover } from '../../../shared/Popover';
import { Tooltip } from '../../../shared/Tooltip';
import { UsageRing } from '../../../shared/UsageRing';

function capitalize(s: string): string {
  return s ? s[0].toUpperCase() + s.slice(1) : s;
}

/** One line describing an account's state (usage, login, exhausted until X). */
export function accountStateLine(a: AgentAccount, now = new Date()): string {
  const health = accountHealth(a);
  if (health === 'logged_out') return 'Signed out · re-login needed';
  if (a.chat_supported === false) return 'Chat not supported by this CLI';
  const w = bindingWindow(a.usage);
  if (health === 'exhausted' && w) return outOfUsageText(w.window, w.resets_at, now);
  if (w) {
    const pct = usedPercent(a) ?? 0;
    const name = windowName(w.window);
    const reset = formatResetTime(w.resets_at, now);
    return `${pct}% of ${name || 'usage'} used${reset ? ` · resets ${reset}` : ''}`;
  }
  if (a.spend) return `API billing · ${spendText(a)}`;
  if (a.usage_note) return `Usage not available: ${a.usage_note}`;
  if (a.plan) return `${capitalize(a.plan)} plan`;
  return billingLabel(a) || 'Signed in';
}

const ITEM_SELECTOR = '[role="menuitem"],[role="menuitemradio"],[role="menuitemcheckbox"]';

export interface AccountPickerProps {
  accounts?: readonly AgentAccount[];
  selectedId?: string;
  disabled?: boolean;
  onSelect?: (account: AgentAccount) => void;
  onRefresh?: () => void;
}

/** Account chip ("Claude 2" + usage ring) and its picker menu. */
export function AccountPicker(props: AccountPickerProps) {
  const [open, setOpen] = createSignal(false);
  let panelEl: HTMLElement | undefined;

  const accounts = () => props.accounts ?? [];
  const selectedId = () => props.selectedId ?? '';

  const current = createMemo(
    () => accounts().find((a) => a.id === selectedId()) ?? null,
  );
  const health = createMemo(() => {
    const c = current();
    return c ? accountHealth(c) : 'unknown';
  });
  const percent = createMemo(() => {
    const c = current();
    return c ? usedPercent(c) : null;
  });
  const chipTone = createMemo(() => {
    const h = health();
    if (h === 'logged_out') return 'red' as const;
    if (h === 'warning') return 'amber' as const;
    return 'default' as const;
  });
  const srState = createMemo(() => {
    const a = current();
    return a ? `, agent account: ${accountStateLine(a)}` : ', choose an agent account';
  });
  const chipTooltip = createMemo(() => {
    const a = current();
    return a ? `${a.label} · ${accountStateLine(a)}` : 'Choose an agent account';
  });

  const choose = (a: AgentAccount) => {
    if (a.chat_supported === false) return;
    props.onSelect?.(a);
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
    <KPopover
      open={open()}
      onOpenChange={(next) => setOpen(next)}
      placement="top-start"
      gutter={8}
    >
      <Tooltip text={chipTooltip()}>
        <KPopover.Trigger
          as={ChipTrigger}
          data-testid="account-chip"
          tone={chipTone()}
          disabled={props.disabled}
        >
          <Show
            when={current()}
            fallback={
              <>
                <Icon name="orchestrator" size={13} />
                <span>No agent</span>
              </>
            }
          >
            {(a) => (
              <>
                <Icon name={a().agent} size={13} />
                <span class="max-w-[120px] truncate">{a().label}</span>
                <Show
                  when={health() === 'logged_out'}
                  fallback={
                    <Show when={percent() !== null}>
                      <UsageRing percent={percent() ?? 0} tone={health()} size={13} />
                      <Show when={health() === 'exhausted'}>
                        <span class="text-[var(--sy-red)] font-medium">Out</span>
                      </Show>
                      <Show when={health() === 'warning'}>
                        <span class="font-mono-ide fs-11">{percent()}%</span>
                      </Show>
                    </Show>
                  }
                >
                  <span class="font-semibold">Re-login</span>
                </Show>
              </>
            )}
          </Show>
          <span class="sy-sr-only">{srState()}</span>
        </KPopover.Trigger>
      </Tooltip>

      <KPopover.Portal>
        <KPopover.Content
          data-kb-top-layer=""
          ref={(el) => {
            panelEl = el;
          }}
          role="menu"
          aria-label="Agent account"
          aria-orientation="vertical"
          class="sy-menu sy-menu-up z-50 outline-none w-[320px] max-w-[calc(100vw-16px)] max-h-[360px] overflow-y-auto"
          onOpenAutoFocus={(ev) => {
            const list = menuItems();
            const checked = list.find((i) => i.getAttribute('aria-checked') === 'true');
            const target = checked ?? list[0];
            if (target) {
              ev.preventDefault();
              target.focus({ preventScroll: true });
            }
          }}
          onKeyDown={onMenuKeyDown}
        >
          <Show when={accounts().length === 0}>
            <div class="px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
              No agent accounts reported by this machine yet. Install and sign in to an agent CLI,
              then refresh.
            </div>
          </Show>

          <For each={accounts()} keyed={(a) => a.id}>
            {(a) => {
              const h = createMemo(() => accountHealth(a()));
              const pct = createMemo(() => usedPercent(a()));
              return (
                <button
                  type="button"
                  role="menuitemradio"
                  class="sy-menu-item items-center"
                  aria-checked={a().id === selectedId() ? 'true' : 'false'}
                  aria-disabled={a().chat_supported === false ? 'true' : undefined}
                  data-account={a().id}
                  onClick={() => choose(a())}
                >
                  <Icon name={a().agent} size={15} />
                  <span class="flex-1 min-w-0">
                    <span class="sy-menu-label flex items-center gap-1.5">
                      <span class="truncate">{a().label}</span>
                      <Show when={a().plan}>
                        {(plan) => (
                          <span class="fs-10.5 font-normal text-[var(--sy-text-muted)]">
                            {plan()}
                          </span>
                        )}
                      </Show>
                    </span>
                    <span
                      class={[
                        'sy-menu-desc block truncate',
                        {
                          '!text-[var(--sy-red)]': h() === 'logged_out' || h() === 'exhausted',
                          '!text-[var(--sy-amber)]': h() === 'warning',
                        },
                      ]}
                    >
                      {accountStateLine(a())}
                    </span>
                  </span>
                  <Show when={pct() !== null && h() !== 'logged_out'}>
                    <UsageRing percent={pct() ?? 0} tone={h()} size={15} />
                  </Show>
                  <span class="w-3.5 shrink-0 text-[var(--sy-text)]">
                    <Show when={a().id === selectedId()}>
                      <Icon name="check" size={14} />
                    </Show>
                  </span>
                </button>
              );
            }}
          </For>

          <div class="sy-menu-sep" />
          <button
            type="button"
            role="menuitem"
            class="sy-menu-item items-center"
            onClick={() => {
              props.onRefresh?.();
              setOpen(false);
            }}
          >
            <Icon name="refresh" size={14} />
            <span class="sy-menu-desc !text-[var(--sy-text-secondary)]">
              Refresh login and usage
            </span>
          </button>
        </KPopover.Content>
      </KPopover.Portal>
    </KPopover>
  );
}

export default AccountPicker;
