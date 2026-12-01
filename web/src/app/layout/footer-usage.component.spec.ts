import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FIXTURE_WORKER_ID, claude2Account, claudeAccount, codexLoggedOut, grokAccount } from '../../testing/agent-chat.fixtures';
import { ApiClientService } from '../core/services/api-client.service';
import { AgentAccountsStore, normalizeAccountsPayload } from '../core/state/agent-accounts.store';
import { AgentUseStore, agentRanks } from '../core/state/agent-use.store';
import { FleetStore } from '../core/state/fleet.store';
import { Worker } from '../core/models/syre.models';
import { ReloginService } from '../features/chat/relogin.service';
import {
  FooterAccountRow,
  FooterUsageComponent,
  accountValue,
  entryFitClass,
  entryTooltip,
  footerEntries,
  footerStateLine,
  overflowChips,
} from './footer-usage.component';

describe('footer usage', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            listAgentAccounts: vi.fn(),
            refreshAgentAccounts: vi.fn(),
            putXaiManagementKey: vi.fn(async () => ({})),
            deleteXaiManagementKey: vi.fn(async () => ({})),
            // Cursor ran most through Syre lately, then Claude (SYR-EJN4F).
            getAgentUse: vi.fn(async () => ({ days: 14, since: '', counts: { grok: 9, claude: 5 } })),
          },
        },
      ],
    });
  });
  afterEach(() => TestBed.resetTestingModule());

  it('describes each account state', () => {
    const now = new Date(2026, 10, 23, 12, 0);
    expect(footerStateLine(claudeAccount({ usage: [{ window: 'five_hour', used_percent: 42, resets_at: new Date(2026, 10, 23, 15, 40).toISOString() }] }), now)).toMatch(
      /^42% of 5-hour · resets 3:40/,
    );
    expect(
      footerStateLine(
        claude2Account({ usage: [{ window: 'seven_day', used_percent: 100, state: 'exhausted', resets_at: new Date(2026, 10, 24, 15, 40).toISOString() }] }),
        now,
      ),
    ).toMatch(/^Exhausted until Tue 3:40.* \(weekly\)$/);
    expect(footerStateLine(grokAccount({ usage: undefined, usage_note: 'Not signed in to Grok' }), now)).toBe(
      'Not available: Not signed in to Grok',
    );
    expect(footerStateLine(grokAccount(), now)).toMatch(/^82% of Other Models · resets /);
    expect(footerStateLine(codexLoggedOut(), now)).toBe('Signed out');
  });

  async function setup(agents: string[] = ['claude', 'codex', 'grok', 'agy', 'copilot', 'shell']) {
    const fleet = TestBed.inject(FleetStore);
    fleet.workers.set([{ id: FIXTURE_WORKER_ID, sid: 'w-fix', name: 'box', status: 'online', agents } as Worker]);
    const store = TestBed.inject(AgentAccountsStore);
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [claudeAccount(), claude2Account(), codexLoggedOut(), grokAccount()]);
    const fixture = TestBed.createComponent(FooterUsageComponent);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    return { fixture, el, store, fleet };
  }

  it('shows "No agents yet" when no machines or agents are configured, then populates once discovered', async () => {
    const fixture = TestBed.createComponent(FooterUsageComponent);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const trigger = el.querySelector('[data-testid="footer-usage"]')!;
    expect(trigger.querySelector('[data-testid="footer-no-agents"]')?.textContent?.trim()).toBe('No agents yet');
    expect(trigger.querySelectorAll('[data-usage-agent]')).toHaveLength(0);
    // Opening the popover shows no phantom "not installed" agent rows.
    (trigger as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(el.querySelectorAll('[data-agent-row]')).toHaveLength(0);

    // Once a machine connects and reports discovered agents, only those appear (not shell or undiscovered agents).
    const fleet = TestBed.inject(FleetStore);
    fleet.workers.set([{ id: FIXTURE_WORKER_ID, sid: 'w-fix', name: 'box', status: 'online', agents: ['claude', 'shell'] } as Worker]);
    fixture.detectChanges();
    expect(trigger.querySelector('[data-testid="footer-no-agents"]')).toBeNull();
    const inline = Array.from(trigger.querySelectorAll('[data-usage-agent]')).map((n) => n.getAttribute('data-usage-agent'));
    expect(inline).toEqual(['claude']);
    expect(trigger.querySelector('[data-usage-agent="claude"]')?.textContent).toContain('not signed in');
  });

  it('does not show "No agents yet" when the only account is signed out', async () => {
    const store = TestBed.inject(AgentAccountsStore);
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [codexLoggedOut()]);
    const fixture = TestBed.createComponent(FooterUsageComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="footer-no-agents"]')).toBeNull();
    expect(el.querySelector('[data-testid="footer-auth-alert"]')).not.toBeNull();
  });

  it('shows configured accounts and discovered agents inline, most used first', async () => {
    const { el, fixture } = await setup();
    await TestBed.inject(AgentUseStore).load();
    fixture.detectChanges();
    const trigger = el.querySelector('[data-testid="footer-usage"]')!;
    const inline = Array.from(trigger.querySelectorAll('[data-usage-agent]')).map(
      (n) => n.getAttribute('data-usage-account') ?? 'agent:' + n.getAttribute('data-usage-agent'),
    );
    // Most used agent first: Grok, then Claude (Claude 2 is out at 100%, Claude at 42%);
    // discovered agents without accounts follow in the stable fallback order. Signed-out
    // Codex has its own alert. Undiscovered agents (e.g. Muse) and shell are omitted.
    expect(inline).toEqual(['grok', 'claude2', 'claude', 'agent:agy', 'agent:copilot']);
    // Exhausted: the name is red and struck through, no "out"; screen readers get words (SYR-8EGC1).
    const c2 = trigger.querySelector('[data-usage-account="claude2"]')!;
    expect(c2.querySelector('[data-exhausted="true"]')!.className).toContain('line-through');
    expect(c2.textContent).not.toMatch(/\bout\b/);
    expect(c2.querySelector('.sy-sr-only')!.textContent).toMatch(/^Claude 2, usage exhausted, resets /);
    expect(trigger.querySelector('[data-usage-account="claude"]')!.textContent).toContain('42%');
    const copilot = trigger.querySelector('[data-usage-agent="copilot"]')!;
    expect(copilot.getAttribute('data-muted')).toBe('true');
    expect(copilot.textContent).toContain('Copilot');
    expect(copilot.textContent).toContain('not signed in');
    expect(trigger.querySelector('[data-usage-agent="agy"]')!.textContent).toContain('Antigravity');
    expect(trigger.querySelector('[data-usage-agent="muse"]')).toBeNull();
    expect(trigger.querySelector('[data-usage-agent="shell"]')).toBeNull();
    const alert = el.querySelector('[data-testid="footer-auth-alert"]')!;
    expect(alert.getAttribute('aria-label')).toContain('Codex');
    // Five entries: "+3" on a phone, "+1" from md, none from lg.
    expect(Array.from(trigger.querySelectorAll('[data-testid="usage-more"]')).map((n) => n.textContent!.trim())).toEqual(['+3', '+1']);
  });

  it('says why a discovered agent has no number and omits undiscovered agents', () => {
    const row = (agent: string, id: string, percent: number | null, health: FooterAccountRow['health'] = 'ok'): FooterAccountRow => ({
      workerId: 'w1',
      host: 'h',
      account: { id, agent, label: id } as FooterAccountRow['account'],
      health,
      percent,
      state: '',
      windows: [],
    });
    expect(footerEntries([], new Set())).toEqual([]);
    expect(footerEntries([], new Set(['shell']))).toEqual([]);
    const rows = [row('claude', 'claude', 23), row('agy', 'agy', null), row('codex', 'codex', 10, 'logged_out')];
    const e = footerEntries(rows, new Set(['grok', 'shell']), { claude: 3 });
    expect(e.map((x) => [x.label, x.reason])).toEqual([
      ['claude', ''],
      ['agy', 'no usage data'],
      ['Grok', 'not signed in'],
    ]);
    // Nothing used yet: the stable fallback order, and the same input gives the same order.
    const fallback = footerEntries(rows, new Set(['grok', 'copilot'])).map((x) => x.agent);
    expect(fallback).toEqual(['agy', 'claude', 'grok', 'copilot']);
    expect(footerEntries(rows, new Set(['grok', 'copilot'])).map((x) => x.agent)).toEqual(fallback);
  });

  it('tells a disabled agent or account in its tooltip, with the fallback and reason (SYR-H7Z9S)', () => {
    const now = new Date(2026, 10, 28, 12, 0);
    const until = new Date(2026, 10, 30, 4, 7).toISOString();
    const grokOff = { id: 'g', sid: 'dr-g', kind: 'provider.disable', target: 'grok', until, reason: 'seven-day usage window exhausted', params: { scope: 'account' as const, fallback: 'claude' }, created_at: now.toISOString() };
    const codexOff = { id: 'c', sid: 'dr-c', kind: 'provider.disable', target: 'codex', until, params: { scope: 'agent' as const }, created_at: now.toISOString() };
    const rows: FooterAccountRow[] = [
      { workerId: 'w', host: 'h', account: { id: 'grok', agent: 'grok', label: 'Grok' } as FooterAccountRow['account'], health: 'exhausted', percent: 100, state: '', windows: [] },
    ];
    const all = footerEntries(rows, new Set(['codex']));
    const grok = all.find((e) => e.agent === 'grok')!;
    const rest = all.filter((e) => e !== grok);
    expect(entryTooltip(grok, [grokOff], now)).toMatch(/^Account grok disabled until Mon 4:07.* → fallback Claude · seven-day usage window exhausted$/);
    const codex = rest.find((e) => e.agent === 'codex')!;
    expect(entryTooltip(codex, [codexOff], now)).toMatch(/^Codex disabled until Mon 4:07/);
    expect(entryTooltip(codex, [], now)).toBe('Codex: not signed in');
  });

  it('shows spend or credits as text for accounts with no window, never as a percent (SYR-RA3CW)', () => {
    type A = FooterAccountRow['account'];
    const api = { id: 'claude-api', agent: 'claude', label: 'Claude (API)', auth: { method: 'api_key' }, spend: { today_usd: 0.75, month_usd: 12.4 } } as A;
    const credits = { id: 'codex', agent: 'codex', label: 'Codex', credits: { balance: '42.50' } } as A;
    const unlimited = { id: 'codex2', agent: 'codex', label: 'Codex 2', credits: { unlimited: true } } as A;
    const nothing = { id: 'agy', agent: 'agy', label: 'Antigravity' } as A;
    expect([api, credits, unlimited, nothing].map(accountValue)).toEqual(['$12.40', '42.50 cr', 'unlimited', '']);
    expect(accountValue({ ...api, spend: { today_usd: 1, month_usd: 140.2 } } as A)).toBe('$140');
    const row = (account: A): FooterAccountRow => ({ workerId: 'w', host: 'h', account, health: 'ok', percent: null, state: '', windows: [] });
    const e = footerEntries([row(api), row(credits), row(nothing)], new Set());
    const byId = (id: string) => e.find((x) => x.row?.account.id === id)!;
    expect(byId('claude-api')).toMatchObject({ value: '$12.40', reason: '' });
    expect(byId('codex')).toMatchObject({ value: '42.50 cr', reason: '' });
    expect(byId('agy')).toMatchObject({ reason: 'no usage data' });
    expect(byId('agy').value).toBeUndefined();
    expect(entryTooltip(byId('claude-api'), [])).toBe('Claude (API) · $0.75 today · $12.40 this month (API billing, as Syre counted it)');
    expect(entryTooltip(byId('codex'), [])).toBe('Codex · 42.50 credits left');
  });

  it('ranks agents by use, ties in the fallback order', () => {
    const r = agentRanks(['copilot', 'claude', 'agy', 'zeta', 'codex'], { codex: 4, copilot: 4, claude: 1 });
    expect([...r.entries()].sort((a, b) => a[1] - b[1]).map(([a]) => a)).toEqual(['codex', 'copilot', 'claude', 'agy', 'zeta']);
  });

  it('collapses what does not fit into +N per breakpoint', () => {
    expect([0, 1, 2, 3, 4, 5, 6, 7, 8].map(entryFitClass)).toEqual([
      'inline-flex',
      'inline-flex',
      'hidden md:inline-flex',
      'hidden md:inline-flex',
      'hidden lg:inline-flex',
      'hidden lg:inline-flex',
      'hidden xl:inline-flex',
      'hidden xl:inline-flex',
      'hidden 2xl:inline-flex',
    ]);
    expect(overflowChips(2)).toEqual([]);
    expect(overflowChips(9).map((c) => c.more)).toEqual([7, 5, 3, 1]);
  });

  it('lists every account with its state in the popover', async () => {
    const { el, fixture } = await setup();
    (el.querySelector('[data-testid="footer-usage"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    await fixture.whenStable();
    const rows = Array.from(el.querySelectorAll('[data-account-row]'));
    // The popover lists accounts in the footer's order: most used agent first (SYR-EJN4F).
    expect(rows.map((r) => r.getAttribute('data-account-row'))).toEqual(['grok', 'claude', 'claude2', 'codex']);
    const c2 = el.querySelector('[data-account-row="claude2"]')!;
    expect(c2.getAttribute('data-health')).toBe('exhausted');
    expect(c2.querySelector('[data-testid="usage-state"]')!.textContent).toMatch(/Exhausted until .* \(weekly\)/);
    // Both windows are listed for Claude 2.
    expect(c2.textContent).toContain('5-hour');
    expect(c2.textContent).toContain('Weekly');
    // Grok (a Cursor plan) lists each pool by its vendor name, with the billing-cycle reset as a date.
    const grokRow = el.querySelector('[data-account-row="grok"]')!;
    const pools = Array.from(grokRow.querySelectorAll('[data-testid="usage-window"]')).map((w) => w.getAttribute('data-window'));
    expect(pools).toEqual(['monthly', 'monthly_cursor_models', 'monthly_other_models']);
    expect(grokRow.textContent).toContain('Other Models');
    expect(grokRow.textContent).toContain('· Premium');
    expect(grokRow.textContent).toMatch(/as of /); // the fixture's numbers are old
    expect(el.querySelector('[data-account-row="codex"]')!.textContent).toContain('Signed out');
    // Discovered agents with no account are listed too; undiscovered agents are not.
    expect(el.querySelector('[data-agent-row="copilot"]')!.textContent).toContain('Installed; no signed-in account reported');
    expect(el.querySelector('[data-agent-row="muse"]')).toBeNull();
  });

  it('says why a login could not be checked and offers to check that account again (SYR-SXR52)', async () => {
    const store = TestBed.inject(AgentAccountsStore);
    const detail = "Syre couldn't read Copilot's login from the macOS Keychain (access was refused or it isn't signed in), so it won't check again until 21:40.";
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [claudeAccount(), { ...grokAccount(), usage: [], auth: { state: 'unknown', detail } }]);
    const fixture = TestBed.createComponent(FooterUsageComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    (el.querySelector('[data-testid="footer-usage"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    const grokRow = el.querySelector('[data-account-row="grok"]')!;
    expect(grokRow.querySelector('[data-testid="usage-auth-detail"]')?.textContent).toBe(detail);
    (grokRow.querySelector('[data-testid="usage-check-again"]') as HTMLButtonElement).click();
    expect(TestBed.inject(ApiClientService).refreshAgentAccounts).toHaveBeenCalledWith({ worker_id: FIXTURE_WORKER_ID, account_id: 'grok' });
    expect(el.querySelector('[data-account-row="claude"] [data-testid="usage-check-again"]')).toBeNull();
  });

  it('reads a setup-token account\'s usage when the pane opens and on Refresh usage (SYR-SC0PQ)', async () => {
    const store = TestBed.inject(AgentAccountsStore);
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [claudeAccount(), claude2Account({ usage: [] })]);
    const refresh = TestBed.inject(ApiClientService).refreshAgentAccounts as ReturnType<typeof vi.fn>;
    const fixture = TestBed.createComponent(FooterUsageComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    expect(refresh).not.toHaveBeenCalled(); // closed: no probe
    const el = fixture.nativeElement as HTMLElement;
    (el.querySelector('[data-testid="footer-usage"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    await fixture.whenStable();
    // Only the setup-token account, once.
    expect(refresh).toHaveBeenCalledTimes(1);
    expect(refresh).toHaveBeenCalledWith({ worker_id: FIXTURE_WORKER_ID, account_id: 'claude2', usage: 'auto' });
    const row = el.querySelector('[data-account-row="claude2"]')!;
    expect(row.querySelector('[data-testid="usage-token-note"]')?.textContent).toContain('5-hour and weekly only (long-lived token)');
    expect(el.querySelector('[data-account-row="claude"] [data-testid="usage-refresh-usage"]')).toBeNull();
    (row.querySelector('[data-testid="usage-refresh-usage"]') as HTMLButtonElement).click();
    expect(refresh).toHaveBeenLastCalledWith({ worker_id: FIXTURE_WORKER_ID, account_id: 'claude2', usage: 'now' });
  });

  it('shows a Grok prepaid dollar balance and sets or removes the xAI management key (SYR-WKC7A)', async () => {
    type A = FooterAccountRow['account'];
    const grok = { id: 'grok', agent: 'grok', label: 'Grok', credits: { balance: '12.34', currency: 'USD' }, spend: { today_usd: 1, month_usd: 9 } } as A;
    expect(accountValue(grok)).toBe('$12.34 left');
    const store = TestBed.inject(AgentAccountsStore);
    const bare = { ...grok, credits: undefined, spend: undefined, auth: { state: 'ok' }, chat_supported: true, checked_at: '' } as unknown as A;
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [bare]);
    const api = TestBed.inject(ApiClientService);
    const fixture = TestBed.createComponent(FooterUsageComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    (el.querySelector('[data-testid="footer-usage"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    // No key set: no balance and no error.
    expect(el.querySelector('[data-testid="usage-credits"]')).toBeNull();
    expect(el.querySelector('[data-testid="usage-balance-note"]')).toBeNull();
    (el.querySelector('[data-testid="xai-key-add"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    const set = (id: string, v: string) => {
      const i = el.querySelector(`[data-testid="${id}"]`) as HTMLInputElement;
      i.value = v;
      i.dispatchEvent(new Event('input'));
    };
    set('xai-team-id', 'team-1');
    set('xai-key-input', 'secret-key');
    fixture.detectChanges();
    (el.querySelector('[data-testid="xai-key-save"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api.putXaiManagementKey).toHaveBeenCalledWith(FIXTURE_WORKER_ID, 'grok', 'team-1', 'secret-key');
    // The hub's next report carries the balance and that a key is set.
    store.applyWorkerAccounts(FIXTURE_WORKER_ID, [{ ...bare, xai_management_key: true, credits: { balance: '12.34', currency: 'USD' } }]);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="usage-credits"]')?.textContent).toContain('Prepaid balance: $12.34');
    (el.querySelector('[data-testid="xai-key-remove"]') as HTMLButtonElement).click();
    expect(api.deleteXaiManagementKey).toHaveBeenCalledWith(FIXTURE_WORKER_ID, 'grok');
  });

  it('opens the sign-in flow from the alert', async () => {
    const { el } = await setup();
    (el.querySelector('[data-testid="footer-auth-alert"]') as HTMLButtonElement).click();
    const req = TestBed.inject(ReloginService).request();
    expect(req).toMatchObject({ workerId: FIXTURE_WORKER_ID, accountId: 'codex', label: 'Codex' });
    expect(req?.relogin?.command).toBe('codex login --device-auth');
  });

  it('normalizes the accounts payload shapes', () => {
    const a = { ...claudeAccount(), worker_id: 'w1' };
    expect(Object.keys(normalizeAccountsPayload({ accounts: [a] }))).toEqual(['w1']);
    expect(normalizeAccountsPayload({ workers: [{ worker_id: 'w2', accounts: [claudeAccount()] }, { worker_id: 'w3' }] })).toMatchObject({
      w2: [{ id: 'claude' }],
      w3: [],
    });
    expect(normalizeAccountsPayload([a])['w1']).toHaveLength(1);
    expect(normalizeAccountsPayload(null)).toEqual({});
  });
});
