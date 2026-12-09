import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { AgentAccount, AgentRateLimit } from '../core/models/agent-chat.models';
import {
  accountHealth,
  billingLabel,
  bindingWindow,
  formatCountdown,
  formatResetTime,
  isExhausted,
  spendText,
  usageAsOf,
  usedPercent,
  windowDisplayName,
  windowName,
  windowResetText,
} from '../core/models/agent-usage';
import {
  isSubscriptionProvider,
  providerBillingUrl,
  providerSupportsSignIn,
  type SubscriptionProviderId,
} from '../core/models/subscription.models';
import type { PolicyDirective } from '../core/models/syre.models';
import { agentRanks } from '../core/state/agent-use.store';
import { reloginRequest } from '../features/chat/relogin.service';
import { Icon } from '../shared/Icon';
import { Popover } from '../shared/Popover';
import { Tooltip } from '../shared/Tooltip';
import { UsageRing } from '../shared/UsageRing';
import {
  accountProviderDirective,
  accountProviderNote,
  agentProviderDirective,
  providerAgentLabel,
  providerDirectiveLines,
  providerDirectiveTooltip,
} from '../views/fleet/fleet-logic';

/**
 * One entry in the footer: an account with its usage, or a muted one that says why it has
 * no number ("no usage data", "click to sign in").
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

export interface FooterAccountRow {
  account: AgentAccount;
  health: ReturnType<typeof accountHealth>;
  percent: number | null;
  /** One line: "42% of 5-hour · resets 3:40 PM", "Exhausted until Tue 3:40 PM", ... */
  state: string;
  windows: AgentRateLimit[];
}

/** A dollar balance (xAI prepaid, SYR-WKC7A) such as "12.34", or '' (pure). */
export function usdBalance(a: AgentAccount): string {
  return a.credits?.currency === 'USD' ? (a.credits.balance?.trim() ?? '') : '';
}

/** "$12.40" this month, or a credit balance, for an account with no window (pure). */
export function accountValue(a: AgentAccount): string {
  if (usdBalance(a)) return `$${usdBalance(a)} left`;
  if (a.spend) {
    return a.spend.month_usd >= 100
      ? `$${a.spend.month_usd.toFixed(0)}`
      : `$${a.spend.month_usd.toFixed(2)}`;
  }
  if (a.credits?.unlimited) return 'unlimited';
  const b = a.credits?.balance?.trim();
  if (b) return `${b} cr`;
  return '';
}

/**
 * The footer's entries (pure, for tests), most used agent first (SYR-EJN4F).
 */
export function footerEntries(
  rows: FooterAccountRow[],
  installed: ReadonlySet<string>,
  use: Record<string, number> = {},
): FooterEntry[] {
  const signedIn = rows.filter((r) => r.health !== 'logged_out');
  const accounts: FooterEntry[] = signedIn.map((r) => {
    const value = r.percent === null ? accountValue(r.account) : '';
    return {
      key: 'account/' + r.account.id,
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
      reason: 'click to sign in',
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
export function entryTooltip(
  e: FooterEntry,
  directives: readonly PolicyDirective[] | undefined,
  now = new Date(),
): string {
  const d = e.row
    ? accountProviderDirective(e.row.account.id, e.agent, directives, now.getTime())
    : agentProviderDirective(e.agent, directives, now.getTime());
  if (d) return providerDirectiveTooltip(d, now.getTime());
  if (e.row && e.value) {
    const a = e.row.account;
    if (usdBalance(a)) return `${e.label} · $${usdBalance(a)} prepaid balance left`;
    if (a.spend) return `${e.label} · ${spendText(a)} (API billing, as Syre counted it)`;
    return a.credits?.unlimited
      ? `${e.label} · unlimited credits`
      : `${e.label} · ${a.credits?.balance} credits left`;
  }
  if (e.row) return `${e.label}: ${footerStateLine(e.row.account, now)}`;
  return 'Click to sign in';
}

const FIT_CLASSES = [
  'inline-flex',
  'hidden md:inline-flex',
  'hidden lg:inline-flex',
  'hidden xl:inline-flex',
  'hidden 2xl:inline-flex',
];
const MORE_CLASSES = [
  'inline md:hidden',
  'hidden md:inline lg:hidden',
  'hidden lg:inline xl:hidden',
  'hidden xl:inline 2xl:hidden',
];

/** The breakpoint classes that show entry i (pure, for tests). */
export function entryFitClass(i: number): string {
  const tier = FOOTER_FITS.findIndex((n) => i < n);
  return FIT_CLASSES[tier === -1 ? FIT_CLASSES.length - 1 : tier];
}

/** The "+N" counts per breakpoint, with the classes that show each (pure, for tests). */
export function overflowChips(total: number): { more: number; cls: string }[] {
  return FOOTER_FITS.map((fit, i) => ({ more: total - fit, cls: MORE_CLASSES[i] })).filter(
    (c) => c.more > 0,
  );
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

const TOKEN_NOTE = '5-hour and weekly only (long-lived token)';

function isTokenAccount(r: FooterAccountRow): boolean {
  return (
    r.account.agent === 'claude' &&
    r.account.auth?.method === 'setup_token' &&
    r.health !== 'logged_out'
  );
}

function windowPct(w: AgentRateLimit): number {
  return isExhausted(w) ? 100 : Math.round(Math.max(0, Math.min(100, w.used_percent ?? 0)));
}

function isCreditsExhausted(a: AgentAccount): boolean {
  if (a.credits && !a.credits.unlimited && a.credits.balance !== undefined) {
    const num = Number.parseFloat(a.credits.balance.trim());
    if (Number.isFinite(num) && num <= 0) return true;
  }
  return a.auth?.method === 'api_key' && accountHealth(a) === 'exhausted';
}

export interface FooterUsageProps {
  class?: string;
}

/** Footer: per-account usage (subscriptions and API keys), plus an alert for signed-out accounts. */
export function FooterUsage(props: FooterUsageProps) {
  const app = useApp();

  const [open, setOpen] = createSignal(false);
  /** The open xAI management key form (one at a time); the key is dropped once saved. */
  const [xaiForm, setXaiForm] = createSignal<{
    id: string;
    team: string;
    key: string;
    saving: boolean;
    error: string;
  } | null>(null);
  /** The open inline API-key form for an installed agent with no subscription yet. */
  const [apiKeyForm, setApiKeyForm] = createSignal<{
    agent: SubscriptionProviderId;
    name: string;
    key: string;
    saving: boolean;
    error: string;
  } | null>(null);

  /** Every subscription, its agent most used first (SYR-EJN4F); the popover lists them so. */
  const rows = createMemo<FooterAccountRow[]>(() => {
    const list = app.agentAccounts.accounts();
    const rank = agentRanks(
      list.map((a) => a.agent),
      app.agentUse.counts(),
    );
    return [...list]
      .map((a, i) => ({ a, i }))
      .sort((x, y) => rank.get(x.a.agent)! - rank.get(y.a.agent)! || x.i - y.i)
      .map(({ a: account }) => ({
        account,
        health: accountHealth(account),
        percent: usedPercent(account),
        state: footerStateLine(account),
        windows: account.usage ?? [],
      }));
  });

  /** The agents any machine has installed (excluding the plain shell driver). */
  const installed = createMemo(
    () =>
      new Set(
        app.fleet
          .workers()
          .flatMap((w) => w.agents ?? [])
          .filter((a) => a && a !== 'shell'),
      ),
  );

  const entries = createMemo(() => footerEntries(rows(), installed(), app.agentUse.counts()));
  const overflow = createMemo(() => overflowChips(entries().length));
  const agentsWithoutAccounts = createMemo(() => entries().filter((e) => !e.row));
  const loggedOut = createMemo(() => rows().filter((r) => r.health === 'logged_out'));
  const providerLines = createMemo(() => providerDirectiveLines(app.fleet.directives()));
  const apiTokens = createMemo(() => {
    const u = app.fleet.usage();
    return (u.total_input_tokens + u.total_output_tokens).toLocaleString();
  });

  onSettled(() => {
    app.agentUse.start();
  });

  // Opening the pane reads each setup-token account's usage once, unless it reported in
  // the last 30 minutes (its keeper decides; SYR-SC0PQ).
  createEffect(
    () => open(),
    (isOpen) => {
      if (!isOpen) return;
      for (const r of rows()) {
        if (isTokenAccount(r)) void app.agentAccounts.refreshUsage(r.account.id, 'auto');
      }
    },
  );

  function openXaiForm(r: FooterAccountRow): void {
    setXaiForm({ id: r.account.id, team: '', key: '', saving: false, error: '' });
  }

  function xaiDraft(field: 'team' | 'key', value: string): void {
    setXaiForm((f) => (f ? { ...f, [field]: value } : f));
  }

  async function saveXaiKey(r: FooterAccountRow): Promise<void> {
    const f = xaiForm();
    if (!f || f.saving) return;
    setXaiForm({ ...f, saving: true, error: '' });
    try {
      await app.api.putXaiManagementKey(r.account.id, f.team.trim(), f.key.trim());
      setXaiForm(null);
    } catch (e) {
      setXaiForm({
        ...f,
        saving: false,
        error: e instanceof Error ? e.message : 'Could not save the key',
      });
    }
  }

  async function removeXaiKey(r: FooterAccountRow): Promise<void> {
    try {
      await app.api.deleteXaiManagementKey(r.account.id);
    } catch {
      /* the account list stays as it was */
    }
  }

  function refreshUsage(r: FooterAccountRow): void {
    void app.agentAccounts.refreshUsage(r.account.id, 'now');
  }

  function relogin(r: FooterAccountRow): void {
    setOpen(false);
    app.relogin.show(reloginRequest(r.account));
  }

  function signInNewAgent(agent: string, label: string): void {
    setOpen(false);
    setApiKeyForm(null);
    app.relogin.show({
      accountId: '',
      provider: agent,
      subscriptionName: label,
      label,
      mode: 'add',
      onDone: () => {
        void app.subscriptions.refresh();
        void app.agentAccounts.refresh();
      },
    });
  }

  function openApiKeyForm(agent: SubscriptionProviderId, label: string): void {
    setApiKeyForm({ agent, name: label, key: '', saving: false, error: '' });
  }

  function apiKeyDraft(field: 'name' | 'key', value: string): void {
    setApiKeyForm((f) => (f ? { ...f, [field]: value } : f));
  }

  async function saveApiKey(): Promise<void> {
    const f = apiKeyForm();
    if (!f || f.saving) return;
    const name = f.name.trim();
    const key = f.key.trim();
    if (!name || !key) return;
    setApiKeyForm({ ...f, saving: true, error: '' });
    try {
      await app.subscriptions.create({
        name,
        provider: f.agent,
        auth_type: 'api_key',
        api_key: key,
      });
      setApiKeyForm(null);
      void app.agentAccounts.refresh();
    } catch (e) {
      setApiKeyForm({
        ...f,
        saving: false,
        error: e instanceof Error ? e.message : 'Could not save the key',
      });
    }
  }

  return (
    <div class={['flex items-center gap-1 min-w-0', props.class]}>
      <Popover
        label="Usage"
        role="dialog"
        placement="top-start"
        panelClass="w-[360px] max-w-[92vw] !p-0"
        closeOnSelect={false}
        open={open()}
        onOpenChange={setOpen}
        triggerClass="sy-btn sy-btn-sm !h-[max(1.5rem,var(--sy-hit))] !px-2 gap-2 min-w-0"
        triggerTestId="footer-usage"
        trigger={
          <>
            <span class="sy-sr-only">Usage:</span>
            <For
              each={entries()}
              fallback={
                <Show
                  when={rows().length === 0}
                  fallback={<span class="text-[var(--sy-text-muted)]">Usage</span>}
                >
                  <span class="text-[var(--sy-text-muted)]" data-testid="footer-no-agents">
                    No agents yet
                  </span>
                </Show>
              }
            >
              {(e, i) => (
                <Tooltip text={entryTooltip(e, app.fleet.directives())} triggerClass={entryFitClass(i())}>
                  <span
                    class="inline-flex items-center gap-1 shrink-0"
                    data-usage-account={e.row ? e.row.account.id : undefined}
                    data-usage-agent={e.agent}
                    data-muted={e.reason ? 'true' : undefined}
                  >
                    <Icon name={e.agent} size={11} class={e.reason ? 'opacity-50' : undefined} />
                    <span
                      class={{
                        'text-[var(--sy-text-secondary)]':
                          !e.reason && e.row?.health !== 'exhausted',
                        'text-[var(--sy-text-muted)]': !!e.reason,
                        'text-[var(--sy-red)] line-through': e.row?.health === 'exhausted',
                      }}
                      data-exhausted={e.row?.health === 'exhausted' ? 'true' : undefined}
                    >
                      {e.label}
                    </span>
                    <Switch>
                      <Match when={e.value}>
                        {(val) => (
                          <span
                            class="font-mono-ide rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] px-1 text-[var(--sy-text-secondary)]"
                            data-testid="usage-value"
                          >
                            {val()}
                          </span>
                        )}
                      </Match>
                      <Match when={e.row && !e.reason ? e.row : null}>
                        {(row) => (
                          <>
                            <UsageRing percent={row().percent ?? 0} tone={row().health} size={11} />
                            <Show
                              when={row().health === 'exhausted'}
                              fallback={
                                <span
                                  class={[
                                    'font-mono-ide',
                                    { 'text-[var(--sy-amber)]': row().health === 'warning' },
                                  ]}
                                >
                                  {row().percent}%
                                </span>
                              }
                            >
                              {/* SYR-8EGC1: the struck-through red name says it; screen readers get words. */}
                              <span class="sy-sr-only">{exhaustedLabel(row().account)}</span>
                            </Show>
                          </>
                        )}
                      </Match>
                      <Match when={true}>
                        <span class="text-[var(--sy-text-muted)]" data-testid="usage-muted-reason">
                          {e.reason}
                        </span>
                      </Match>
                    </Switch>
                  </span>
                </Tooltip>
              )}
            </For>
            <For each={overflow()}>
              {(c) => (
                <span
                  class={['shrink-0 font-mono-ide text-[var(--sy-text-muted)]', c.cls]}
                  data-testid="usage-more"
                >
                  +{c.more}
                </span>
              )}
            </For>
          </>
        }
      >
        <div class="flex items-center justify-between px-3.5 pt-3 pb-2">
          <span class="fs-12.5 font-semibold text-[var(--sy-text)]">Usage</span>
          <span class="flex items-center gap-1">
            <a
              href="/subscriptions"
              class="sy-btn sy-btn-sm"
              data-testid="footer-usage-subscriptions"
              onClick={() => setOpen(false)}
            >
              Subscriptions
            </a>
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              disabled={app.agentAccounts.refreshing()}
              onClick={() => void app.agentAccounts.refresh()}
            >
              <Icon name="refresh" size={12} />
              {app.agentAccounts.refreshing() ? 'Checking…' : 'Refresh'}
            </button>
          </span>
        </div>

        <Show when={providerLines().length > 0}>
          <div class="px-3.5 pb-2 space-y-1" data-testid="usage-provider-directives">
            <For each={providerLines()}>
              {(line) => (
                <p class="m-0 fs-11.5 text-[var(--sy-amber)]" data-testid="provider-directive-line">
                  {line}
                </p>
              )}
            </For>
          </div>
        </Show>

        <div class="max-h-[340px] overflow-y-auto px-2 pb-2 space-y-0.5" data-testid="usage-list">
          <For
            each={rows()}
            fallback={
              <div class="px-2 py-3 fs-12 text-[var(--sy-text-muted)]">
                No agent is signed in on any machine yet. Syre adds each one it finds there.
              </div>
            }
          >
            {(r) => {
              const b = () => billingLabel(r.account);
              const note = () =>
                accountProviderNote(r.account.id, r.account.agent, app.fleet.directives());
              const sp = () => spendText(r.account);
              const ao = () => usageAsOf(r.account);
              const activeXai = () => {
                const f = xaiForm();
                return f && f.id === r.account.id ? f : null;
              };
              return (
                <div
                  class="rounded-[var(--sy-radius-md)] px-2 py-2 hover:bg-[var(--sy-raised)]"
                  data-account-row={r.account.id}
                  data-health={r.health}
                >
                  <div class="flex items-center gap-2">
                    <Icon name={r.account.agent} size={14} />
                    <span class="flex-1 min-w-0">
                      <span class="block truncate fs-12.5 font-medium text-[var(--sy-text)]">
                        <span
                          class={{
                            'line-through text-[var(--sy-red)]': r.health === 'exhausted',
                          }}
                          data-testid="usage-account-name"
                        >
                          {r.account.label}
                        </span>
                        <Show when={b()}>
                          {(plan) => (
                            <span
                              class="font-normal text-[var(--sy-text-muted)]"
                              data-testid="usage-plan"
                            >
                              {' '}
                              · {plan()}
                            </span>
                          )}
                        </Show>
                      </span>
                      <span
                        class={[
                          'block truncate fs-11.5',
                          {
                            'text-[var(--sy-red)]':
                              r.health === 'exhausted' || r.health === 'logged_out',
                            'text-[var(--sy-amber)]': r.health === 'warning',
                            'text-[var(--sy-text-muted)]':
                              r.health === 'ok' || r.health === 'unknown',
                          },
                        ]}
                        data-testid="usage-state"
                      >
                        {r.state}
                      </span>
                      <Show when={note()}>
                        {(n) => (
                          <span
                            class="block truncate fs-11 text-[var(--sy-amber)]"
                            data-testid="provider-directive"
                          >
                            {n()}
                          </span>
                        )}
                      </Show>
                      <Show when={r.health === 'unknown' && r.account.auth?.detail}>
                        {(detail) => (
                          <span
                            class="block whitespace-normal fs-11 text-[var(--sy-text-muted)]"
                            data-testid="usage-auth-detail"
                          >
                            {detail()}
                          </span>
                        )}
                      </Show>
                    </span>
                    <Switch>
                      <Match when={r.health === 'logged_out'}>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          onClick={() => relogin(r)}
                        >
                          Sign in
                        </button>
                      </Match>
                      <Match when={r.health === 'unknown'}>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          data-testid="usage-check-again"
                          disabled={app.agentAccounts.refreshing()}
                          onClick={() => void app.agentAccounts.refresh(r.account.id)}
                        >
                          Check again
                        </button>
                      </Match>
                      <Match when={r.percent !== null}>
                        <UsageRing percent={r.percent ?? 0} tone={r.health} size={16} />
                      </Match>
                    </Switch>
                    <Show when={isCreditsExhausted(r.account) ? providerBillingUrl(r.account.agent) : undefined}>
                      {(billingUrl) => (
                        <a
                          href={billingUrl()}
                          target="_blank"
                          rel="noopener noreferrer"
                          class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
                          data-testid="usage-top-up"
                        >
                          Top up
                        </a>
                      )}
                    </Show>
                  </div>

                  <Show when={r.windows.length > 0}>
                    <div class="mt-1.5 ml-[22px] space-y-1" data-testid="usage-windows">
                      <For each={r.windows}>
                        {(w) => {
                          const exhausted = () => isExhausted(w);
                          const pct = () => windowPct(w);
                          return (
                            <Tooltip text={windowResetText(w)} triggerClass="block">
                              <div
                                class="flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]"
                                data-testid="usage-window"
                                data-window={w.window}
                              >
                                <span
                                  class={[
                                    'w-[110px] shrink-0 truncate',
                                    { 'line-through text-[var(--sy-red)]': exhausted() },
                                  ]}
                                >
                                  {windowDisplayName(w)}
                                </span>
                                <span class="h-1 flex-1 rounded-full bg-[var(--sy-raised-strong)] overflow-hidden">
                                  <span
                                    class={[
                                      'block h-full rounded-full',
                                      {
                                        'bg-[var(--sy-red)]': exhausted(),
                                        'bg-[var(--sy-amber)]': !exhausted() && pct() >= 80,
                                        'bg-[var(--sy-blue)]': !exhausted() && pct() < 80,
                                      },
                                    ]}
                                    style={{ width: `${pct()}%` }}
                                  />
                                </span>
                                <span
                                  class={[
                                    'w-[92px] shrink-0 text-right font-mono-ide',
                                    { 'text-[var(--sy-red)]': exhausted() },
                                  ]}
                                >
                                  <Show when={exhausted()} fallback={<>{pct()}%</>}>
                                    <span class="sy-sr-only">exhausted, resets </span>
                                    {formatCountdown(w.resets_at) || 'exhausted'}
                                  </Show>
                                </span>
                              </div>
                            </Tooltip>
                          );
                        }}
                      </For>
                      <Switch>
                        <Match when={ao()}>
                          {(asOfText) => (
                            <div
                              class="fs-10.5 text-[var(--sy-text-muted)]"
                              data-testid="usage-as-of"
                            >
                              {asOfText()}
                              {r.account.usage_note ? ` · ${r.account.usage_note}` : ''}
                            </div>
                          )}
                        </Match>
                        <Match when={r.account.usage_note}>
                          {(usageNote) => (
                            <div
                              class="fs-10.5 text-[var(--sy-text-muted)]"
                              data-testid="usage-note"
                            >
                              {usageNote()}
                            </div>
                          )}
                        </Match>
                      </Switch>
                    </div>
                  </Show>

                  <Show when={isTokenAccount(r)}>
                    <div class="mt-1.5 ml-[22px] flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                      <span class="flex-1 min-w-0" data-testid="usage-token-note">
                        {TOKEN_NOTE}
                      </span>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
                        data-testid="usage-refresh-usage"
                        disabled={app.agentAccounts.refreshing()}
                        onClick={() => refreshUsage(r)}
                      >
                        Refresh usage
                      </button>
                    </div>
                  </Show>

                  <Show when={sp()}>
                    {(spent) => (
                      <div
                        class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]"
                        data-testid="usage-spend"
                      >
                        Spent {spent()}
                      </div>
                    )}
                  </Show>

                  <Show when={r.account.credits}>
                    {(c) => (
                      <div
                        class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]"
                        data-testid="usage-credits"
                      >
                        <Show
                          when={c().currency === 'USD'}
                          fallback={
                            <>Credits: {c().unlimited ? 'unlimited' : (c().balance ?? '0')}</>
                          }
                        >
                          Prepaid balance: ${c().balance ?? '0.00'}
                        </Show>
                      </div>
                    )}
                  </Show>

                  <Show when={r.account.agent === 'grok'}>
                    <Show when={r.account.balance_note}>
                      {(bn) => (
                        <div
                          class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]"
                          data-testid="usage-balance-note"
                        >
                          {bn()}
                        </div>
                      )}
                    </Show>
                    <div class="mt-1 ml-[22px] fs-11 text-[var(--sy-text-muted)]">
                      <Switch>
                        <Match when={activeXai()}>
                          {(form) => (
                            <div class="flex flex-col gap-1" data-testid="xai-key-form">
                              <input
                                type="text"
                                class="sy-field sy-field-sm"
                                placeholder="xAI team ID"
                                aria-label="xAI team ID"
                                data-testid="xai-team-id"
                                autocomplete="off"
                                value={form().team}
                                onInput={(e) => xaiDraft('team', e.currentTarget.value)}
                              />
                              <input
                                type="password"
                                class="sy-field sy-field-sm"
                                placeholder="xAI management key"
                                aria-label="xAI management key"
                                data-testid="xai-key-input"
                                autocomplete="off"
                                value={form().key}
                                onInput={(e) => xaiDraft('key', e.currentTarget.value)}
                              />
                              <Show when={form().error}>
                                {(err) => (
                                  <span class="text-[var(--sy-red)]" data-testid="xai-key-error">
                                    {err()}
                                  </span>
                                )}
                              </Show>
                              <span class="flex gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-soft"
                                  data-testid="xai-key-save"
                                  disabled={
                                    form().saving || !form().team.trim() || !form().key.trim()
                                  }
                                  onClick={() => void saveXaiKey(r)}
                                >
                                  Save
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-soft"
                                  onClick={() => setXaiForm(null)}
                                >
                                  Cancel
                                </button>
                              </span>
                            </div>
                          )}
                        </Match>
                        <Match when={r.account.xai_management_key}>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            data-testid="xai-key-remove"
                            onClick={() => void removeXaiKey(r)}
                          >
                            Remove xAI management key
                          </button>
                        </Match>
                        <Match when={true}>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            data-testid="xai-key-add"
                            onClick={() => openXaiForm(r)}
                          >
                            Show prepaid balance
                          </button>
                        </Match>
                      </Switch>
                    </div>
                  </Show>
                </div>
              );
            }}
          </For>

          <For each={agentsWithoutAccounts()} keyed={(e) => e.agent}>
            {(e) => {
              const canSignIn = () => providerSupportsSignIn(e().agent);
              const canApiKey = () => isSubscriptionProvider(e().agent);
              const activeKeyForm = () => {
                const f = apiKeyForm();
                return f && f.agent === e().agent ? f : null;
              };
              return (
                <div
                  class="rounded-[var(--sy-radius-md)] px-2 py-2 hover:bg-[var(--sy-raised)]"
                  data-agent-row={e().agent}
                >
                  <div class="flex items-center gap-2">
                    <Icon name={e().agent} size={14} class="opacity-60" />
                    <span class="flex-1 min-w-0 truncate fs-12.5 font-medium text-[var(--sy-text-secondary)]">
                      {e().label}
                    </span>
                    <span class="flex items-center gap-1 shrink-0">
                      <Show when={canSignIn()}>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          data-testid="usage-agent-signin"
                          onClick={() => signInNewAgent(e().agent, e().label)}
                        >
                          Sign in
                        </button>
                      </Show>
                      <Show when={canApiKey()}>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          data-testid="usage-agent-apikey"
                          onClick={() => {
                            const agent = e().agent;
                            if (isSubscriptionProvider(agent)) {
                              openApiKeyForm(agent, e().label);
                            }
                          }}
                        >
                          API key
                        </button>
                      </Show>
                    </span>
                  </div>
                  <Show when={activeKeyForm()}>
                    {(form) => (
                      <div class="mt-2 ml-[22px] flex flex-col gap-1" data-testid="agent-apikey-form">
                        <input
                          type="text"
                          class="sy-field sy-field-sm"
                          placeholder="Subscription name"
                          aria-label="Subscription name"
                          data-testid="agent-apikey-name"
                          autocomplete="off"
                          value={form().name}
                          onInput={(ev) => apiKeyDraft('name', ev.currentTarget.value)}
                        />
                        <input
                          type="password"
                          class="sy-field sy-field-sm"
                          placeholder="API key"
                          aria-label="API key"
                          data-testid="agent-apikey-input"
                          autocomplete="off"
                          value={form().key}
                          onInput={(ev) => apiKeyDraft('key', ev.currentTarget.value)}
                        />
                        <Show when={form().error}>
                          {(err) => (
                            <span class="fs-11 text-[var(--sy-red)]" data-testid="agent-apikey-error">
                              {err()}
                            </span>
                          )}
                        </Show>
                        <span class="flex gap-2">
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            data-testid="agent-apikey-save"
                            disabled={form().saving || !form().name.trim() || !form().key.trim()}
                            onClick={() => void saveApiKey()}
                          >
                            Save
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            onClick={() => setApiKeyForm(null)}
                          >
                            Cancel
                          </button>
                        </span>
                      </div>
                    )}
                  </Show>
                </div>
              );
            }}
          </For>
        </div>

        <Show when={app.fleet.usage().total_requests > 0}>
          <div class="flex items-center justify-between border-t border-[var(--sy-hairline)] px-3.5 py-2 fs-11 text-[var(--sy-text-muted)]">
            <span>API-key orchestrator</span>
            <span class="font-mono-ide">
              {apiTokens()} tokens · {app.fleet.usage().total_requests} calls
            </span>
          </div>
        </Show>
      </Popover>

      <For each={loggedOut()} keyed={(r) => r.account.id}>
        {(r) => (
          <Tooltip text={`${r().account.label} needs you to sign in again`}>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-chip-red !h-[max(1.5rem,var(--sy-hit))] !px-2 gap-1.5 shrink-0"
              data-testid="footer-auth-alert"
              aria-label={`${r().account.label} signed out, sign in again`}
              onClick={() => relogin(r())}
            >
              <Icon name="key" size={11} />
              <span class="hidden sm:inline">{r().account.label} signed out</span>
            </button>
          </Tooltip>
        )}
      </For>
    </div>
  );
}

export default FooterUsage;
