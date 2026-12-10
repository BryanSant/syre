import { describe, expect, it } from 'vitest';
import type { FleetAccount } from '../../core/models/agent-chat.models';
import type { SubscriptionMeta } from '../../core/models/subscription.models';
import { endOfDayISO, freshSubscriptionName, installedOn, shouldOfferAddAgent, subscriptionHealth } from './add-agent-logic';

const sub = (name: string) => ({ name }) as SubscriptionMeta;
const account = (state: FleetAccount['auth']['state'], chat = true) =>
  ({ id: 'sub_1', agent: 'claude', auth: { state }, chat_supported: chat }) as FleetAccount;

describe('add agent logic', () => {
  it('names a new subscription for the agent and machine, never twice', () => {
    expect(freshSubscriptionName('Claude', 'box', [])).toBe('Claude · box');
    expect(freshSubscriptionName('Claude', 'box', [sub('Claude · box'), sub('Claude · box 2')])).toBe('Claude · box 3');
    expect(freshSubscriptionName('Kiro', '', [])).toBe('Kiro');
  });

  it('reads whether a machine has the agent installed', () => {
    expect(installedOn({ agents: ['claude', 'codex'] }, 'codex')).toBe(true);
    expect(installedOn({ agents: ['claude'] }, 'pi')).toBe(false);
    expect(installedOn(undefined, 'claude')).toBe(false);
  });

  it('is ready once a machine reports the subscription signed in and able to chat', () => {
    expect(subscriptionHealth(undefined)).toBe('waiting');
    expect(subscriptionHealth(account('unknown'))).toBe('waiting');
    expect(subscriptionHealth(account('ok', false))).toBe('waiting');
    expect(subscriptionHealth(account('ok'))).toBe('ready');
    expect(subscriptionHealth(account('expiring'))).toBe('ready');
    expect(subscriptionHealth(account('logged_out'))).toBe('signed_out');
  });

  it('offers the wizard only with machines connected and no subscription', () => {
    expect(shouldOfferAddAgent({ loaded: true, onlineMachines: 2, subscriptions: 0 })).toBe(true);
    expect(shouldOfferAddAgent({ loaded: false, onlineMachines: 2, subscriptions: 0 })).toBe(false);
    expect(shouldOfferAddAgent({ loaded: true, onlineMachines: 0, subscriptions: 0 })).toBe(false);
    expect(shouldOfferAddAgent({ loaded: true, onlineMachines: 1, subscriptions: 1 })).toBe(false);
  });

  it('reads a date field as the end of that day, and nothing else as no date', () => {
    const at = new Date(endOfDayISO('2027-12-09'));
    expect([at.getFullYear(), at.getMonth(), at.getDate(), at.getHours()]).toEqual([2027, 11, 9, 23]);
    expect(endOfDayISO('')).toBe('');
    expect(endOfDayISO('next year')).toBe('');
  });
});
