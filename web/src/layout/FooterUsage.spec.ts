import { describe, expect, it } from 'vitest';
import type { FleetAccount } from '../core/models/agent-chat.models';
import {
  type FooterAccountRow,
  accountIdentifier,
  entryTooltip,
  footerEntries,
} from './FooterUsage';

function makeAccount(overrides: Partial<FleetAccount> = {}): FleetAccount {
  return {
    worker_id: 'w-1',
    worker_online: true,
    updated_at: '2026-11-28T05:00:00Z',
    exhausted: false,
    id: 'acc-1',
    agent: 'claude',
    label: 'claude · dev@example.com',
    is_default: true,
    auth: { state: 'ok', method: 'oauth', email: 'dev@example.com' },
    plan: 'Max',
    usage: [{ window: 'five_hour', used_percent: 37 }],
    checked_at: '2026-12-08T22:00:00Z',
    chat_supported: true,
    ...overrides,
  };
}

function makeRow(account: FleetAccount, percent: number | null = 37): FooterAccountRow {
  return {
    account,
    health: 'ok',
    percent,
    state: percent === null ? 'No usage reported' : `${percent}% of 5-hour`,
    windows: account.usage ?? [],
  };
}

describe('FooterUsage compact labels and multi-line tooltips', () => {
  it('uses title-cased agent names when one account exists per agent', () => {
    const rows = [
      makeRow(makeAccount({ id: 'a1', agent: 'claude', label: 'claude · dev@example.com' }), 37),
      makeRow(
        makeAccount({
          id: 'a2',
          agent: 'agy',
          label: 'agy · dev@example.com',
          auth: { state: 'ok', method: 'oauth' },
        }),
        7,
      ),
      makeRow(
        makeAccount({
          id: 'a3',
          agent: 'grok',
          label: 'grok · devhandle',
          auth: { state: 'ok', method: 'oauth' },
        }),
        18,
      ),
    ];

    const entries = footerEntries(rows, new Set());
    expect(entries.map((e) => e.label)).toEqual(['Claude', 'Grok', 'Antigravity']);
    expect(entries.map((e) => e.accountName)).toEqual([
      'dev@example.com',
      'devhandle',
      'dev@example.com',
    ]);
  });

  it('disambiguates only when multiple signed-in accounts share an agent', () => {
    const rows = [
      makeRow(
        makeAccount({
          id: 'c1',
          agent: 'claude',
          label: 'claude · personal@example.com',
          auth: { state: 'ok', method: 'oauth', email: 'personal@example.com' },
        }),
        20,
      ),
      makeRow(
        makeAccount({
          id: 'c2',
          agent: 'claude',
          label: 'claude · work@example.com',
          auth: { state: 'ok', method: 'oauth', email: 'work@example.com' },
        }),
        60,
      ),
    ];

    const entries = footerEntries(rows, new Set());
    expect(entries.map((e) => e.label)).toEqual([
      'Claude · work@example.com',
      'Claude · personal@example.com',
    ]);
  });

  it('extracts account identifiers cleanly', () => {
    expect(accountIdentifier(makeAccount())).toBe('dev@example.com');
    expect(
      accountIdentifier(
        makeAccount({
          agent: 'grok',
          label: 'grok · devhandle',
          auth: { state: 'ok' },
        }),
      ),
    ).toBe('devhandle');
    expect(
      accountIdentifier(
        makeAccount({
          agent: 'claude',
          label: 'Claude',
          auth: { state: 'ok' },
        }),
      ),
    ).toBe('');
  });

  it('builds a multi-line tooltip with title, account/email, and usage state', () => {
    const [entry] = footerEntries([makeRow(makeAccount())], new Set());
    const tip = entryTooltip(entry, undefined, new Date('2026-12-08T22:00:00Z'));
    expect(tip.title).toBe('Claude · Max');
    expect(tip.text).toBe('dev@example.com\n37% of 5-hour');
  });
});
