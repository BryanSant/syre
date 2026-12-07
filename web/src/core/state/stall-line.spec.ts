import { describe, expect, it } from 'vitest';
import { SessionStall } from '../models/activity.models';
import { sessionStallLine, stallClock, stallDuration, waitConditionText } from './work-logic';

const t0 = Date.parse('2026-12-05T14:00:00Z');
const iso = (ms: number) => new Date(ms).toISOString();
const stall = (p: Partial<SessionStall>): SessionStall => ({ chat_id: 'c1', state: 'quiet', at: iso(t0), ...p });

describe('stall line (board card and Work view)', () => {
  it('formats durations as the hub writes them', () => {
    expect(stallDuration(45_000)).toBe('45s');
    expect(stallDuration(12 * 60_000)).toBe('12m');
    expect(stallDuration(65 * 60_000)).toBe('1h05m');
  });

  it('says what a quiet mid-turn command shows, the quiet time running on from quiet_since', () => {
    const s = stall({ shape: 'mid_turn', subject: '`npm test`', command_state: 'inert', quiet_since: iso(t0 - 10 * 60_000) });
    expect(sessionStallLine(s, t0 + 2 * 60_000)).toBe('Quiet 12m: `npm test` shows no CPU or output');
    expect(sessionStallLine({ ...s, command_state: 'polling' }, t0)).toBe('Quiet 10m: `npm test` shows I/O only');
    expect(sessionStallLine({ ...s, command_state: 'unknown' }, t0)).toBe('Quiet 10m: `npm test` shows no CPU or output');
    expect(sessionStallLine({ ...s, subject: 'the agent', command_state: undefined }, t0)).toBe('Quiet 10m: the agent is silent');
  });

  it('says what silent background jobs show between turns', () => {
    const s = stall({ shape: 'between_turns', subject: '`npm run e2e`', quiet_since: iso(t0 - 15 * 60_000) });
    expect(sessionStallLine(s, t0)).toBe('Quiet 15m: `npm run e2e` shows no CPU or output');
    expect(sessionStallLine({ ...s, subject: '2 background jobs' }, t0)).toBe('Quiet 15m: 2 background jobs show no CPU or output');
  });

  it('names a declared wait by its checkable condition, else the session’s words', () => {
    const until = iso(t0 + 100 * 60_000);
    const ci = stall({ state: 'declared', wait: { kind: 'wait_for', declared_at: iso(t0), until, condition: { kind: 'ci_checks', repo: 'r', pr: 12 } } });
    expect(sessionStallLine(ci, t0)).toBe(`Waiting on CI checks of PR 12 until ${stallClock(until)}`);
    const own = stall({ state: 'declared', wait: { kind: 'waiting_on', what: 'the release build', declared_at: iso(t0), until } });
    expect(sessionStallLine(own, t0)).toBe(`Waiting on the release build until ${stallClock(until)}`);
    expect(waitConditionText({ kind: 'issue', issue: 'SYRABC12' })).toBe('issue SYRABC12 to finish');
    expect(waitConditionText({ kind: 'job', job: 'npm test' })).toBe('job `npm test` to exit');
  });

  it('says what Syre did: interrupted, stalled; nothing while active, waiting for the user or paused', () => {
    const s = stall({ state: 'interrupted', quiet_since: iso(t0), interrupted_at: iso(t0 + 30 * 60_000) });
    expect(sessionStallLine(s, t0 + 40 * 60_000)).toBe('Interrupted after 30m of no activity');
    expect(sessionStallLine(stall({ state: 'stalled' }), t0)).toBe('Stalled: attempt ended');
    for (const state of ['active', 'waiting_user', 'paused'] as const) expect(sessionStallLine(stall({ state }), t0)).toBeUndefined();
    expect(sessionStallLine(undefined, t0)).toBeUndefined();
  });
});
