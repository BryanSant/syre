import { describe, expect, it } from 'vitest';
import type { SubscriptionMeta } from '../../core/models/subscription.models';
import { agentsOutOfTheFooter, agentsWithoutSubscription, moveTo } from './agents-logic';

function sub(id: string, provider: SubscriptionMeta['provider'], status: SubscriptionMeta['status'] = 'active') {
  return { id, provider, status } as SubscriptionMeta;
}

describe('moveTo', () => {
  it('moves one item to a new place and keeps the rest in order', () => {
    expect(moveTo(['a', 'b', 'c', 'd'], 0, 2)).toEqual(['b', 'c', 'a', 'd']);
    expect(moveTo(['a', 'b', 'c', 'd'], 3, 0)).toEqual(['d', 'a', 'b', 'c']);
  });
  it('changes nothing for a place that does not exist', () => {
    expect(moveTo(['a', 'b'], 0, 2)).toEqual(['a', 'b']);
    expect(moveTo(['a', 'b'], -1, 0)).toEqual(['a', 'b']);
    expect(moveTo(['a', 'b'], 1, 1)).toEqual(['a', 'b']);
  });
});

describe('agentsWithoutSubscription', () => {
  it('lists the installed agents no subscription is for, without the shell', () => {
    expect(agentsWithoutSubscription(['pi', 'claude', 'shell', 'kiro', 'pi'], [sub('1', 'claude')])).toEqual([
      'kiro',
      'pi',
    ]);
    // In the hub's ranking, when it gives one; an agent it does not name comes last.
    expect(
      agentsWithoutSubscription(['kiro', 'zed', 'opencode', 'pi'], [], ['claude', 'pi', 'opencode', 'kiro']),
    ).toEqual(['pi', 'opencode', 'kiro', 'zed']);
  });
});

describe('agentsOutOfTheFooter', () => {
  it('leaves out set-aside agents and agents whose every subscription is off', () => {
    const out = agentsOutOfTheFooter(
      ['pi'],
      [sub('1', 'claude'), sub('2', 'claude', 'disabled'), sub('3', 'grok', 'disabled')],
    );
    expect([...out].sort()).toEqual(['grok', 'pi']);
  });
});
