import {  describe, expect, it } from 'vitest';
import { Issue } from '../../core/models/syre.models';
import { DeployState, deployTone, shortDigest } from '../deploy/deploy.models';
import {  IncidentView, incidentDecisionLabel, incidentTitle } from '../incident/incident.models';
import { DecisionSummary, ago, decisionTimingLine, firstLookPercent, shortDuration } from './ship.models';
import { deployGlyph, incidentIssueLink } from './ShipView';

const incident: IncidentView = {
  id: 'n1',
  sid: 'nc1abcd',
  fingerprint: 'f1',
  project_id: 'p1',
  environment_id: 'e1',
  environment: 'staging',
  service: 'api',
  kind: 'health',
  state: 'open',
  count: 3,
  opens: 1,
  detail: 'GET /healthz: 503',
  interval_ms: 30000,
  decision: 'capped',
  rolled_back_id: 'd1',
  rolled_back_sid: 'dp1abcd',
  first_seen: '2026-12-06T10:00:00Z',
  last_seen: '2026-12-06T10:05:00Z',
  opened_at: '2026-12-06T10:00:00Z',
  updated_at: '2026-12-06T10:05:00Z',
  project: 'Factory',
};

const summary = (s: Partial<DecisionSummary>): DecisionSummary => ({
  since: '2026-11-06T00:00:00Z',
  decisions: 0,
  approved: 0,
  rejected: 0,
  first_looks: 0,
  approved_first_look: 0,
  median_seconds: 0,
  ...s,
});

describe('ship models', () => {
  it('formats durations and first-look percentages', () => {
    expect(shortDuration(42)).toBe('42s');
    expect(shortDuration(240)).toBe('4m');
    expect(shortDuration(3900)).toBe('1h 5m');
    expect(shortDuration(7200)).toBe('2h');
    expect(shortDuration(2 * 86400 + 3 * 3600)).toBe('2d 3h');
    expect(firstLookPercent(summary({ first_looks: 12, approved_first_look: 10 }))).toBe('83%');
    expect(firstLookPercent(summary({ first_looks: 0 }))).toBe('—');
  });

  it('says how people decided, leaving out a summary the hub did not give', () => {
    const review = summary({ decisions: 12, first_looks: 12, approved_first_look: 10, median_seconds: 240 });
    const deploys = summary({ decisions: 5, first_looks: 5, approved_first_look: 5, median_seconds: 120 });
    expect(decisionTimingLine(review, deploys)).toBe(
      'Last 30 days · Review: 12 decisions, median 4m, 83% approved without changes · Deploy approvals: 5, median 2m, 100% approved',
    );
    expect(decisionTimingLine(null, deploys)).toBe('Last 30 days · Deploy approvals: 5, median 2m, 100% approved');
    expect(decisionTimingLine(summary({ decisions: 1, first_looks: 0 }), summary({}))).toBe(
      'Last 30 days · Review: 1 decision, median 0s, — approved without changes · Deploy approvals: none',
    );
    expect(decisionTimingLine(null, null)).toBe('');
  });

  it('shows relative times', () => {
    const now = Date.parse('2026-12-06T12:00:00Z');
    expect(ago('2026-12-06T11:59:30Z', now)).toBe('just now');
    expect(ago('2026-12-06T11:45:00Z', now)).toBe('15 min ago');
    expect(ago('2026-12-05T11:00:00Z', now)).toBe('yesterday');
    expect(ago(undefined, now)).toBe('');
  });

  it('reads a deploy state, a digest and an incident at a glance', () => {
    expect(shortDigest('sha256:1a2b3c4d5e6f7a8b9c0d')).toBe('sha256:1a2b3c4d5e6f');
    const states: DeployState[] = ['awaiting_approval', 'queued', 'applying', 'health_check', 'succeeded', 'failed', 'rolled_back', 'canceled'];
    expect(states.map(deployTone)).toEqual(['waiting', 'active', 'active', 'active', 'ok', 'bad', 'bad', 'muted']);
    expect(new Set(states.map(deployGlyph)).size).toBeGreaterThan(4);
    expect(incidentTitle(incident)).toBe('api health check in staging');
    expect(incidentDecisionLabel('capped')).toContain('cap of open incident issues');
    expect(incidentDecisionLabel(undefined)).toBe('');
  });

  it('links an incident’s issue to Plan', () => {
    const issue = { id: 'iss-1', sid: 'i7qk3m' } as Issue;
    expect(incidentIssueLink({ issue_id: 'iss-1', issue_ref: 'I7QK3M' }, [issue])).toEqual({ href: '/plan/i7qk3m', route: ['/plan', 'i7qk3m'], issue });
    expect(incidentIssueLink({ issue_id: 'iss-2', issue_ref: 'I8ABCD' }, [issue])).toEqual({ href: '/plan/i8abcd', route: ['/plan', 'i8abcd'] });
    expect(incidentIssueLink({ issue_id: 'iss-3', issue_ref: 'PLAT-1043' }, [])).toEqual({ href: '/plan', route: ['/plan'] });
    expect(incidentIssueLink({}, [])).toBeNull();
  });
});

