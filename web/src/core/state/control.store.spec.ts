import {  describe, expect, it } from 'vitest';
import {
  Cause,
  FleetEvent,
  actionActorBadge,
  causeLine,
  isTimelineEvent,
  mergeFleetEvents,
  resourceLabel } from '../models/control.models';

const userUI: Cause = { actor: 'user', source: 'ui', confidence: 'certain' };

function ev(id: number, over: Partial<FleetEvent> = {}): FleetEvent {
  return {
    id,
    created_at: '2026-11-23T10:00:00Z',
    kind: 'action',
    action: 'cancel',
    cause: userUI,
    summary: `event ${id}`,
    ...over,
  };
}

describe('control models', () => {
  it('describes causes from the viewer’s perspective', () => {
    expect(causeLine('canceled', userUI)).toBe('Canceled by you via the Syre UI');
    expect(causeLine('suspended', { actor: 'orchestrator', confidence: 'certain' })).toBe(
      'Suspended by the orchestrator',
    );
    expect(causeLine('failed', { actor: 'user', source: 'terminal', confidence: 'likely' })).toBe(
      'Failed by you via a Syre terminal (likely)',
    );
    expect(causeLine('canceled', undefined)).toBe('');
  });

  it('labels resources and filters the timeline', () => {
    expect(resourceLabel({ kind: 'service', name: 'nginx' })).toBe('service nginx');
    expect(resourceLabel({ kind: 'port', port: 80 })).toBe('port 80');
    expect(isTimelineEvent(ev(1))).toBe(true);
    expect(
      isTimelineEvent(ev(2, { kind: 'status', cause: { actor: 'agent', confidence: 'certain' } })),
    ).toBe(false);
    expect(isTimelineEvent(ev(3, { kind: 'status', cause: userUI }))).toBe(true);
    expect(
      isTimelineEvent(ev(4, { kind: 'hold', cause: { actor: 'system', confidence: 'certain' } })),
    ).toBe(true);
    expect(
      mergeFleetEvents([ev(1), ev(3)], [ev(2), ev(3, { summary: 'updated' })]).map((e) => [
        e.id,
        e.summary,
      ]),
    ).toEqual([
      [3, 'updated'],
      [2, 'event 2'],
      [1, 'event 1'],
    ]);
  });

  it('maps causes to canonical Actions timeline actor badges', () => {
    expect(actionActorBadge(userUI)).toEqual({ kind: 'you', label: 'You' });
    expect(actionActorBadge({ actor: 'user', source: 'orchestrator', confidence: 'certain' })).toEqual({
      kind: 'you',
      label: 'You',
    });
    expect(actionActorBadge({ actor: 'orchestrator', source: 'delegation', confidence: 'certain' })).toEqual({
      kind: 'orchestrator',
      label: 'Orchestrator',
    });
    expect(actionActorBadge({ actor: 'system', source: 'autopilot', confidence: 'certain' })).toEqual({
      kind: 'autopilot',
      label: 'Autopilot',
    });
    expect(actionActorBadge({ actor: 'system', source: 'auto-delegate', confidence: 'certain' })).toEqual({
      kind: 'autopilot',
      label: 'Autopilot',
    });
    expect(actionActorBadge({ actor: 'system', source: 'recommendation', confidence: 'certain' })).toEqual({
      kind: 'autopilot',
      label: 'Autopilot',
    });
    expect(actionActorBadge({ actor: 'system', source: 'auto_permission', confidence: 'certain' })).toEqual({
      kind: 'auto',
      label: 'Auto',
    });
    expect(actionActorBadge({ actor: 'system', source: 'directive', confidence: 'certain' })).toEqual({
      kind: 'auto',
      label: 'Auto',
    });
    expect(actionActorBadge({ actor: 'scheduler', source: 'scheduler', confidence: 'certain' })).toEqual({
      kind: 'auto',
      label: 'Auto',
    });
    expect(actionActorBadge({ actor: 'agent', source: 'mcp', confidence: 'certain' })).toEqual({
      kind: 'agent',
      label: 'Agent',
    });
    expect(actionActorBadge(undefined)).toEqual({ kind: 'auto', label: 'Auto' });
  });
});

