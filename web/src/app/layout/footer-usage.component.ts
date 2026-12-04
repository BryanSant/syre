import { ChangeDetectionStrategy, Component, computed, effect, inject, signal, untracked } from '@angular/core';
import { AgentAccount, AgentRateLimit } from '../core/models/agent-chat.models';
import {
  accountHealth,
  bindingWindow,
  formatCountdown,
  formatResetTime,
  isExhausted,
  usedPercent,
  windowName,
  usageAsOf,
  billingLabel,
  spendText,
  windowDisplayName,
  windowResetText,
} from '../core/models/agent-usage';
import { ApiClientService } from '../core/services/api-client.service';
import { AgentAccountsStore } from '../core/state/agent-accounts.store';
import { AgentUseStore, agentRanks } from '../core/state/agent-use.store';
import { FleetStore } from '../core/state/fleet.store';
import { ReloginService } from '../features/chat/relogin.service';
import { IconComponent } from '../shared/icon.component';
import { PopoverComponent, PopoverTriggerDirective } from '../shared/popover.component';
import { TooltipDirective } from '../shared/tooltip.directive';
import { UsageRingComponent } from '../shared/usage-ring.component';
import {
  accountProviderDirective,
  accountProviderNote,
  agentProviderDirective,
  providerAgentLabel,
  providerDirectiveLines,
  providerDirectiveTooltip,
} from '../views/fleet/fleet-logic';
import { PolicyDirective } from '../core/models/syre.models';

/**
 * One entry in the footer: an account with its usage, or a muted one that says why it has
 * no number ("no usage data", "not signed in").
 */
export interface FooterEntry {
  key: string;
  agent: string;
  label: string;
  row?: FooterAccountRow;
  /** Why there is no usage number ("" when there is one). */
  reason: string;
  /**
   * For an account with no subscription window: what it spent this month as Syre counted
   * ("$12.40", API-key accounts) or its credit balance ("12.40 cr"). Shown as text, never
   * as a ring, so a percent always means a subscription window (SYR-RA3CW).
   */
  value?: string;
}

/** A dollar balance (xAI prepaid, SYR-WKC7A) such as "12.34", or '' (pure). */
export function usdBalance(a: AgentAccount): string {
  return a.credits?.currency === 'USD' ? (a.credits.balance?.trim() ?? '') : '';
}

/** "$12.40" this month, or a credit balance, for an account with no window (pure). */
export function accountValue(a: AgentAccount): string {
  if (usdBalance(a)) return `$${usdBalance(a)} left`;
  if (a.spend) return a.spend.month_usd >= 100 ? `$${a.spend.month_usd.toFixed(0)}` : `$${a.spend.month_usd.toFixed(2)}`;
  if (a.credits?.unlimited) return 'unlimited';
  const b = a.credits?.balance?.trim();
  if (b) return `${b} cr`;
  return '';
}

/**
 * The footer's entries (pure, for tests), most used agent first (SYR-EJN4F): agents
 * ordered by how often they ran through Syre lately (use), ties and unused agents in a
 * stable fallback order. Within an agent, accounts with a usage number come first (most
 * used first), then those with no usage data. Only agents discovered on a machine or
 * configured with an account are listed; installed agents with no account are listed
 * muted ("not signed in"). Signed-out accounts have their own alert beside the footer,
 * so they are not repeated here. installed: the agents any machine has installed.
 */
export function footerEntries(rows: FooterAccountRow[], installed: ReadonlySet<string>, use: Record<string, number> = {}): FooterEntry[] {
  const signedIn = rows.filter((r) => r.health !== 'logged_out');
  const accounts: FooterEntry[] = signedIn.map((r) => {
    const value = r.percent === null ? accountValue(r.account) : '';
    return {
      key: r.workerId + '/' + r.account.id,
      agent: r.account.agent,
      label: r.account.label,
      row: r,
      reason: r.percent === null && !value ? 'no usage data' : '',
      ...(value ? { value } : {}),
    };
  });
  const withAccounts = new Set(rows.map((r) => r.account.agent));
  const missing: FooterEntry[] = [...installed]
    .filter((a) => a && a !== 'shell' && !withAccounts.has(a))
    .map((a) => ({
      key: 'agent/' + a,
      agent: a,
      label: providerAgentLabel(a),
      reason: 'not signed in',
    }));
  const all = [...accounts, ...missing];
  const rank = agentRanks(
    all.map((e) => e.agent),
    use,
  );
  const pct = (e: FooterEntry) => (e.row && e.row.percent !== null ? e.row.percent : -1);
  return all
    .map((e, i) => ({ e, i }))
    .sort((a, b) => rank.get(a.e.agent)! - rank.get(b.e.agent)! || pct(b.e) - pct(a.e) || a.i - b.i)
    .map(({ e }) => e);
}

/**
 * How many entries fit the footer at each width: 2 on a phone, then 4, 6 and 8 from the
 * md, lg and xl breakpoints; the rest collapse into "+N", which opens the popover.
 */
export const FOOTER_FITS = [2, 4, 6, 8] as const;

/**
 * An entry's tooltip (pure, for tests): a provider disable that applies, with its
 * fallback and reason (SYR-H7Z9S); else the account's state line; else why it has none.
 */
export function entryTooltip(e: FooterEntry, directives: readonly PolicyDirective[] | undefined, now = new Date()): string {
  const d = e.row
    ? accountProviderDirective(e.row.account.id, e.agent, directives, now.getTime())
    : agentProviderDirective(e.agent, directives, now.getTime());
  if (d) return providerDirectiveTooltip(d, now.getTime());
  if (e.row && e.value) {
    const a = e.row.account;
    if (usdBalance(a)) return `${e.label} · $${usdBalance(a)} prepaid balance left`;
    if (a.spend) return `${e.label} · ${spendText(a)} (API billing, as Syre counted it)`;
    return a.credits?.unlimited ? `${e.label} · unlimited credits` : `${e.label} · ${a.credits?.balance} credits left`;
  }
  if (e.row) return `${e.label}: ${footerStateLine(e.row.account, now)}`;
  return `${e.label}: ${e.reason}`;
}
const FIT_CLASSES = ['inline-flex', 'hidden md:inline-flex', 'hidden lg:inline-flex', 'hidden xl:inline-flex', 'hidden 2xl:inline-flex'];
const MORE_CLASSES = ['inline md:hidden', 'hidden md:inline lg:hidden', 'hidden lg:inline xl:hidden', 'hidden xl:inline 2xl:hidden'];

/** The breakpoint classes that show entry i (pure, for tests). */
export function entryFitClass(i: number): string {
  const tier = FOOTER_FITS.findIndex((n) => i < n);
  return FIT_CLASSES[tier === -1 ? FIT_CLASSES.length - 1 : tier];
}

/** The "+N" counts per breakpoint, with the classes that show each (pure, for tests). */
export function overflowChips(total: number): { more: number; cls: string }[] {
  return FOOTER_FITS.map((fit, i) => ({ more: total - fit, cls: MORE_CLASSES[i] })).filter((c) => c.more > 0);
}

export interface FooterAccountRow {
  workerId: string;
  host: string;
  account: AgentAccount;
  health: ReturnType<typeof accountHealth>;
  percent: number | null;
  /** One line: "42% of 5-hour · resets 3:40 PM", "Exhausted until Tue 3:40 PM", ... */
  state: string;
  windows: AgentRateLimit[];
}

/** An exhausted account in words, for screen readers (pure, for tests; SYR-8EGC1). */
export function exhaustedLabel(a: AgentAccount, now = new Date()): string {
  const w = bindingWindow(a.usage);
  const reset = w ? formatResetTime(w.resets_at, now) : '';
  return `${a.label}, usage exhausted${reset ? `, resets ${reset}` : ''}`;
}

/** The account state line for the footer (pure, for tests). */
export function footerStateLine(a: AgentAccount, now = new Date()): string {
  const health = accountHealth(a);
  if (health === 'logged_out') return 'Signed out';
  const w = bindingWindow(a.usage);
  if (!w) return a.usage_note ? `Not available: ${a.usage_note}` : 'No usage reported';
  const name = w.label || windowName(w.window);
  const reset = formatResetTime(w.resets_at, now);
  if (isExhausted(w)) return `Exhausted until ${reset || 'reset'}${name ? ` (${name})` : ''}`;
  return `${usedPercent(a)}% of ${name || 'usage'}${reset ? ` · resets ${reset}` : ''}`;
}

/** Footer: per-account usage (subscriptions and API keys), plus an alert for signed-out accounts. */
@Component({
  selector: 'sy-footer-usage',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PopoverComponent, PopoverTriggerDirective, IconComponent, UsageRingComponent, TooltipDirective],
  host: { class: 'flex items-center gap-1 min-w-0' },
  template: `
    <sy-popover label="Usage" role="dialog" placement="top-start" panelClass="w-[360px] max-w-[92vw] !p-0" [closeOnSelect]="false" [(open)]="open">
      <button
        type="button"
        syPopoverTrigger
        class="sy-btn sy-btn-sm !h-[max(1.5rem,var(--sy-hit))] !px-2 gap-2 min-w-0"
        data-testid="footer-usage"
      >
        <span class="sy-sr-only">Usage:</span>
        @for (e of entries(); track e.key; let i = $index) {
          <span
            class="items-center gap-1 shrink-0"
            [class]="fitClass(i)"
            [attr.data-usage-account]="e.row ? e.row.account.id : null"
            [attr.data-usage-agent]="e.agent"
            [attr.data-muted]="e.reason ? 'true' : null"
            [syTooltip]="tooltip(e)"
          >
            <app-icon [name]="e.agent" [size]="11" [class.opacity-50]="!!e.reason" />
            <span
              [class.text-[var(--sy-text-secondary)]]="!e.reason && e.row?.health !== 'exhausted'"
              [class.text-[var(--sy-text-muted)]]="!!e.reason"
              [class.text-[var(--sy-red)]]="e.row?.health === 'exhausted'"
              [class.line-through]="e.row?.health === 'exhausted'"
              [attr.data-exhausted]="e.row?.health === 'exhausted' ? 'true' : null"
              >{{ e.label }}</span
            >
            @if (e.value) {
              <span class="font-mono-ide rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] px-1 text-[var(--sy-text-secondary)]" data-testid="usage-value">{{ e.value }}</span>
            } @else if (e.row && !e.reason) {
              <sy-usage-ring [percent]="e.row.percent ?? 0" [tone]="e.row.health" [size]="11" />
              @if (e.row.health === 'exhausted') {
                <!-- SYR-8EGC1: the struck-through red name says it; screen readers get words. -->
                <span class="sy-sr-only">{{ exhaustedText(e.row) }}</span>
              } @else {
                <span class="font-mono-ide" [class.text-[var(--sy-amber)]]="e.row.health === 'warning'">{{ e.row.percent }}%</span>
              }
            } @else {
              <span class="text-[var(--sy-text-muted)]" data-testid="usage-muted-reason">{{ e.reason }}</span>
            }
          </span>
        } @empty {
          @if (rows().length === 0) {
            <span class="text-[var(--sy-text-muted)]" data-testid="footer-no-agents">No agents yet</span>
          } @else {
            <span class="text-[var(--sy-text-muted)]">Usage</span>
          }
        }
        @for (c of overflow(); track c.cls) {
          <span class="shrink-0 font-mono-ide text-[var(--sy-text-muted)]" [class]="c.cls" data-testid="usage-more">+{{ c.more }}</span>
        }
      </button>

      <div class="flex items-center justify-between px-3.5 pt-3 pb-2">
        <span class="fs-12.5 font-semibold text-[var(--sy-text)]">Usage</span>
        <button type="button" class="sy-btn sy-btn-sm" [disabled]="accounts.refreshing()" (click)="accounts.refresh()">
          <app-icon name="refresh" [size]="12" />
          {{ accounts.refreshing() ? 'Checking…' : 'Refresh' }}
        </button>
      </div>
      @if (providerLines().length) {
        <div class="px-3.5 pb-2 space-y-1" data-testid="usage-provider-directives">
          @for (line of providerLines(); track line) {
            <p class="m-0 fs-11.5 text-[var(--sy-amber)]" data-testid="provider-directive-line">{{ line }}</p>
          }
        </div>
      }
      <div class="max-h-[340px] overflow-y-auto px-2 pb-2 space-y-0.5" data-testid="usage-list">
        @for (r of rows(); track r.workerId + r.account.id) {
          <div class="rounded-[var(--sy-radius-md)] px-2 py-2 hover:bg-[var(--sy-raised)]" [attr.data-account-row]="r.account.id" [attr.data-health]="r.health">
            <div class="flex items-center gap-2">
              <app-icon [name]="r.account.agent" [size]="14" />
              <span class="flex-1 min-w-0">
                <span class="block truncate fs-12.5 font-medium text-[var(--sy-text)]">
                  <span [class.line-through]="r.health === 'exhausted'" [class.text-[var(--sy-red)]]="r.health === 'exhausted'" data-testid="usage-account-name">{{ r.account.label }}</span>
                  @if (billing(r.account); as b) {
                    <span class="font-normal text-[var(--sy-text-muted)]" data-testid="usage-plan">· {{ b }}</span>
                  }
                  @if (multiHost()) {
                    <span class="font-normal text-[var(--sy-text-muted)]">· {{ r.host }}</span>
                  }
                </span>
                <span
                  class="block truncate fs-11.5"
                  [class.text-[var(--sy-red)]]="r.health === 'exhausted' || r.health === 'logged_out'"
                  [class.text-[var(--sy-amber)]]="r.health === 'warning'"
                  [class.text-[var(--sy-text-muted)]]="r.health === 'ok' || r.health === 'unknown'"
                  data-testid="usage-state"
                >
                  {{ r.state }}
                </span>
                @if (providerNote(r); as note) {
                  <span class="block truncate fs-11 text-[var(--sy-amber)]" data-testid="provider-directive">{{ note }}</span>
                }
                @if (r.health === 'unknown' && r.account.auth?.detail) {
                  <!-- Why the state is unknown and how to fix it (e.g. a Keychain login Syre backs off from, SYR-SXR52). -->
                  <span class="block whitespace-normal fs-11 text-[var(--sy-text-muted)]" data-testid="usage-auth-detail">{{ r.account.auth?.detail }}</span>
                }
              </span>
              @if (r.health === 'logged_out') {
                <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="relogin(r)">Sign in</button>
              } @else if (r.health === 'unknown') {
                <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="usage-check-again" [disabled]="accounts.refreshing()" (click)="accounts.refresh(r.workerId, r.account.id)">Check again</button>
              } @else if (r.percent !== null) {
                <sy-usage-ring [percent]="r.percent" [tone]="r.health" [size]="16" />
              }
            </div>
            @if (r.windows.length) {
              <div class="mt-1.5 ml-[22px] space-y-1" data-testid="usage-windows">
                @for (w of r.windows; track w.window) {
                  <div class="flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]" data-testid="usage-window" [attr.data-window]="w.window" [syTooltip]="resetText(w)">
                    <span class="w-[110px] shrink-0 truncate" [class.line-through]="windowExhausted(w)" [class.text-[var(--sy-red)]]="windowExhausted(w)">{{ displayName(w) }}</span>
                    <span class="h-1 flex-1 rounded-full bg-[var(--sy-raised-strong)] overflow-hidden">
                      <span
                        class="block h-full rounded-full"
                        [style.width.%]="windowPct(w)"
                        [class.bg-[var(--sy-red)]]="windowExhausted(w)"
                        [class.bg-[var(--sy-amber)]]="!windowExhausted(w) && windowPct(w) >= 80"
                        [class.bg-[var(--sy-blue)]]="!windowExhausted(w) && windowPct(w) < 80"
                      ></span>
                    </span>
                    <span class="w-[92px] shrink-0 text-right font-mono-ide" [class.text-[var(--sy-red)]]="windowExhausted(w)">
                      @if (windowExhausted(w)) {
                        <span class="sy-sr-only">exhausted, resets </span>{{ countdown(w.resets_at) || 'exhausted' }}
                      } @else {
                        {{ windowPct(w) }}%
                      }
                    </span>
                  </div>
                }
                @if (asOf(r.account); as ao) {
                  <div class="fs-10.5 text-[var(--sy-text-muted)]" data-testid="usage-as-of">{{ ao }}{{ r.account.usage_note ? ' · ' + r.account.usage_note : '' }}</div>
                } @else if (r.account.usage_note) {
                  <div class="fs-10.5 text-[var(--sy-text-muted)]" data-testid="usage-note">{{ r.account.usage_note }}</div>
                }
              </div>
            }
            @if (isTokenAccount(r)) {
              <!-- A long-lived token reads only the 5-hour and weekly windows; Refresh usage asks the CLI (SYR-SC0PQ). -->
              <div class="mt-1.5 ml-[22px] flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                <span class="flex-1 min-w-0" data-testid="usage-token-note">{{ tokenNote }}</span>
                <button type="button" class="sy-btn sy-btn-sm sy-btn-soft shrink-0" data-testid="usage-refresh-usage" [disabled]="accounts.refreshing()" (click)="refreshUsage(r)">Refresh usage</button>
              </div>
            }
            @if (spend(r.account); as sp) {
              <div class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]" data-testid="usage-spend">Spent {{ sp }}</div>
            }
            @if (r.account.credits; as c) {
              <div class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]" data-testid="usage-credits">
                @if (c.currency === 'USD') {
                  Prepaid balance: &#36;{{ c.balance ?? '0.00' }}
                } @else {
                  Credits: {{ c.unlimited ? 'unlimited' : (c.balance ?? '0') }}
                }
              </div>
            }
            @if (r.account.agent === 'grok') {
              @if (r.account.balance_note) {
                <div class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]" data-testid="usage-balance-note">{{ r.account.balance_note }}</div>
              }
              <div class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]">
                @if (xaiForm()?.id === r.account.id + '@' + r.workerId) {
                  <div class="flex flex-col gap-1" data-testid="xai-key-form">
                    <input type="text" class="sy-input" placeholder="xAI team ID" aria-label="xAI team ID" data-testid="xai-team-id" autocomplete="off"
                      [value]="xaiForm()!.team" (input)="xaiDraft('team', $any($event.target).value)" />
                    <input type="password" class="sy-input" placeholder="xAI management key" aria-label="xAI management key" data-testid="xai-key-input" autocomplete="off"
                      [value]="xaiForm()!.key" (input)="xaiDraft('key', $any($event.target).value)" />
                    @if (xaiForm()!.error) {
                      <span class="text-[var(--sy-red)]" data-testid="xai-key-error">{{ xaiForm()!.error }}</span>
                    }
                    <span class="flex gap-2">
                      <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="xai-key-save" [disabled]="xaiForm()!.saving || !xaiForm()!.team.trim() || !xaiForm()!.key.trim()" (click)="saveXaiKey(r)">Save</button>
                      <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="xaiForm.set(null)">Cancel</button>
                    </span>
                  </div>
                } @else if (r.account.xai_management_key) {
                  <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="xai-key-remove" (click)="removeXaiKey(r)">Remove xAI management key</button>
                } @else {
                  <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="xai-key-add" (click)="openXaiForm(r)">Show prepaid balance</button>
                }
              </div>
            }
          </div>
        } @empty {
          <div class="px-2 py-3 fs-12 text-[var(--sy-text-muted)]">
            No agent accounts reported yet. Connected machines report their signed-in agent CLIs here.
          </div>
        }
        @for (e of agentsWithoutAccounts(); track e.key) {
          <div class="rounded-[var(--sy-radius-md)] px-2 py-2 flex items-center gap-2" [attr.data-agent-row]="e.agent">
            <app-icon [name]="e.agent" [size]="14" class="opacity-50" />
            <span class="flex-1 min-w-0">
              <span class="block truncate fs-12.5 font-medium text-[var(--sy-text-muted)]">{{ e.label }}</span>
              <span class="block truncate fs-11.5 text-[var(--sy-text-muted)]" data-testid="usage-state">
                Installed; no signed-in account reported
              </span>
            </span>
          </div>
        }
      </div>
      @if (fleet.usage().total_requests > 0) {
        <div class="flex items-center justify-between border-t border-[var(--sy-hairline)] px-3.5 py-2 fs-11 text-[var(--sy-text-muted)]">
          <span>API-key orchestrator</span>
          <span class="font-mono-ide">{{ apiTokens() }} tokens · {{ fleet.usage().total_requests }} calls</span>
        </div>
      }
    </sy-popover>

    @for (r of loggedOut(); track r.workerId + r.account.id) {
      <button
        type="button"
        class="sy-btn sy-btn-sm sy-chip-red !h-[max(1.5rem,var(--sy-hit))] !px-2 gap-1.5 shrink-0"
        data-testid="footer-auth-alert"
        [attr.aria-label]="r.account.label + ' signed out on ' + r.host + ', show how to sign in'"
        [syTooltip]="r.account.label + ' needs you to sign in again'"
        (click)="relogin(r)"
      >
        <app-icon name="key" [size]="11" />
        <span class="hidden sm:inline">{{ r.account.label }} signed out</span>
      </button>
    }
  `,
})
export class FooterUsageComponent {
  readonly accounts = inject(AgentAccountsStore);
  readonly fleet = inject(FleetStore);
  private readonly reloginSvc = inject(ReloginService);
  readonly open = signal(false);
  private readonly api = inject(ApiClientService);
  /** The open xAI management key form (one at a time); the key is dropped once saved. */
  readonly xaiForm = signal<{ id: string; team: string; key: string; saving: boolean; error: string } | null>(null);

  constructor() {
    this.use.start();
    // Opening the pane reads each setup-token account's usage once, unless it reported in
    // the last 30 minutes (the worker decides; SYR-SC0PQ).
    effect(() => {
      if (!this.open()) return;
      untracked(() => {
        for (const r of this.rows()) if (this.isTokenAccount(r)) void this.accounts.refreshUsage(r.workerId, r.account.id, 'auto');
      });
    });
  }

  readonly tokenNote = '5-hour and weekly only (long-lived token)';

  /** A signed-in Claude account that uses a long-lived setup token. */
  isTokenAccount(r: FooterAccountRow): boolean {
    return r.account.agent === 'claude' && r.account.auth?.method === 'setup_token' && r.health !== 'logged_out';
  }

  openXaiForm(r: FooterAccountRow): void {
    this.xaiForm.set({ id: r.account.id + '@' + r.workerId, team: '', key: '', saving: false, error: '' });
  }

  xaiDraft(field: 'team' | 'key', value: string): void {
    this.xaiForm.update((f) => (f ? { ...f, [field]: value } : f));
  }

  async saveXaiKey(r: FooterAccountRow): Promise<void> {
    const f = this.xaiForm();
    if (!f || f.saving) return;
    this.xaiForm.set({ ...f, saving: true, error: '' });
    try {
      await this.api.putXaiManagementKey(r.workerId, r.account.id, f.team.trim(), f.key.trim());
      this.xaiForm.set(null);
    } catch (e) {
      this.xaiForm.set({ ...f, saving: false, error: e instanceof Error ? e.message : 'Could not save the key' });
    }
  }

  async removeXaiKey(r: FooterAccountRow): Promise<void> {
    try {
      await this.api.deleteXaiManagementKey(r.workerId, r.account.id);
    } catch {
      /* the account list stays as it was */
    }
  }

  refreshUsage(r: FooterAccountRow): void {
    void this.accounts.refreshUsage(r.workerId, r.account.id, 'now');
  }

  /** Every account, its agent most used first (SYR-EJN4F); the popover lists them so. */
  readonly rows = computed<FooterAccountRow[]>(() => {
    const list = this.accounts.all();
    const rank = agentRanks(
      list.map((a) => a.account.agent),
      this.use.counts(),
    );
    return [...list]
      .map((a, i) => ({ a, i }))
      .sort((x, y) => rank.get(x.a.account.agent)! - rank.get(y.a.account.agent)! || x.i - y.i)
      .map(({ a }) => a)
      .map(({ workerId, account }) => ({
      workerId,
      host: this.fleet.workersById()[workerId]?.name || this.fleet.workersById()[workerId]?.sid || workerId,
      account,
      health: accountHealth(account),
      percent: usedPercent(account),
      state: footerStateLine(account),
      windows: account.usage ?? [],
      }));
  });
  readonly multiHost = computed(() => new Set(this.rows().map((r) => r.workerId)).size > 1);
  /** The agents any machine has installed (excluding the plain shell driver). */
  private readonly installed = computed(
    () => new Set(this.fleet.workers().flatMap((w) => w.agents ?? []).filter((a) => a && a !== 'shell')),
  );
  /** Every configured account and every discovered agent across the fleet, inline in the footer. */
  private readonly use = inject(AgentUseStore);
  readonly entries = computed(() => footerEntries(this.rows(), this.installed(), this.use.counts()));
  readonly overflow = computed(() => overflowChips(this.entries().length));
  readonly agentsWithoutAccounts = computed(() => this.entries().filter((e) => !e.row));
  readonly loggedOut = computed(() => this.rows().filter((r) => r.health === 'logged_out'));
  readonly providerLines = computed(() => providerDirectiveLines(this.fleet.directives()));
  readonly apiTokens = computed(() => {
    const u = this.fleet.usage();
    return (u.total_input_tokens + u.total_output_tokens).toLocaleString();
  });

  /** "Grok, usage exhausted, resets Mon 4:07 AM": what the strikethrough means, as words. */
  exhaustedText(r: FooterAccountRow): string {
    return exhaustedLabel(r.account);
  }

  tooltip(e: FooterEntry): string {
    return entryTooltip(e, this.fleet.directives());
  }

  fitClass(i: number): string {
    return entryFitClass(i);
  }

  providerNote(r: FooterAccountRow): string {
    return accountProviderNote(r.account.id, r.account.agent, this.fleet.directives());
  }

  relogin(r: FooterAccountRow): void {
    this.open.set(false);
    this.reloginSvc.show({ workerId: r.workerId, accountId: r.account.id, label: r.account.label, relogin: r.account.auth?.relogin });
  }

  planLabel(plan: string): string {
    return plan ? plan[0].toUpperCase() + plan.slice(1) : '';
  }

  billing(a: AgentAccount): string {
    return billingLabel(a);
  }

  spend(a: AgentAccount): string {
    return spendText(a);
  }

  displayName(w: AgentRateLimit): string {
    return windowDisplayName(w);
  }
  resetText(w: AgentRateLimit): string {
    return windowResetText(w);
  }
  asOf(a: AgentAccount): string {
    return usageAsOf(a);
  }

  windowLabel(w: string): string {
    const n = windowName(w);
    return n ? n[0].toUpperCase() + n.slice(1) : w;
  }
  windowPct(w: AgentRateLimit): number {
    return isExhausted(w) ? 100 : Math.round(Math.max(0, Math.min(100, w.used_percent ?? 0)));
  }
  windowExhausted(w: AgentRateLimit): boolean {
    return isExhausted(w);
  }
  countdown(iso?: string): string {
    return formatCountdown(iso);
  }
}
