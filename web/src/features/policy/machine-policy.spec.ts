import { describe, expect, it } from 'vitest';
import { MachinePolicy } from '../../core/models/syre.models';
import { allowedWork, draftFromPolicy, policyChangeLines, policyFromDraft, roleAllows, roleWork, validateWorkspaceRoot } from './machine-policy';

describe('machine policy editor', () => {
  it('round-trips a policy and keeps the role', () => {
    const p: MachinePolicy = {
      role: 'interactive',
      max_sessions: 2,
      min_free_ram_mb: 2048,
      quiet_hours: [{ start: '22:00', end: '07:00', days: ['mon', 'tue'] }],
      time_zone: 'Europe/Berlin',
      allowed_work: ['chat'],
    };
    const back = policyFromDraft(draftFromPolicy(p), p);
    expect(back.policy).toEqual(p);
  });

  it('clears empty and zero limits, all days, and work equal to the role defaults', () => {
    const d = draftFromPolicy({ max_sessions: 2, allowed_work: ['chat'] });
    d.maxSessions = '0';
    d.allowedWork = ['chat', 'task', 'issue', 'pipeline', 'deploy'];
    d.quietHours = [
      { start: '22:00', end: '06:00', days: ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'] },
    ];
    d.timeZone = 'UTC';
    expect(policyFromDraft(d, { max_sessions: 2 }).policy).toEqual({
      quiet_hours: [{ start: '22:00', end: '06:00' }],
      time_zone: 'UTC',
    });
  });

  it('saves the agents pinned on this machine, a hold as "", and none as no field', () => {
    const d = draftFromPolicy({ agent_update_pin: { pi: '0.80.1' } });
    expect(d.agentUpdatePin.pi).toEqual({ mode: 'version', version: '0.80.1' });
    expect(d.agentUpdatePin.claude).toEqual({ mode: 'unpinned', version: '' });
    d.agentUpdatePin = { ...d.agentUpdatePin, claude: { mode: 'hold', version: '' } };
    expect(policyFromDraft(d, { role: 'interactive' }).policy).toEqual({
      role: 'interactive',
      agent_update_pin: { claude: '', pi: '0.80.1' },
    });
    d.agentUpdatePin = { ...d.agentUpdatePin, pi: { mode: 'version', version: 'latest' } };
    expect(policyFromDraft(d, {}).error).toContain('Pi');
    d.agentUpdatePin = draftFromPolicy({}).agentUpdatePin;
    expect(policyFromDraft(d, { agent_update_pin: { pi: '' } }).policy).toEqual({});
    expect(
      policyChangeLines(
        JSON.stringify({ before: {}, after: { agent_update_pin: { claude: '2.1.0', codex: '' } } }),
      ),
    ).toEqual(['Agent pins: none → claude 2.1.0, codex held']);
  });

  it('saves admission by limits only as admission: limits, and measured as no field', () => {
    const d = draftFromPolicy({ admission: 'limits', max_sessions: 3 });
    expect(d.admitByLimits).toBe(true);
    expect(policyFromDraft(d, { admission: 'limits', max_sessions: 3 }).policy).toEqual({
      admission: 'limits',
      max_sessions: 3,
    });
    d.admitByLimits = false;
    expect(policyFromDraft(d, { admission: 'limits' }).policy).toEqual({ max_sessions: 3 });
    expect(policyChangeLines(JSON.stringify({ before: {}, after: { admission: 'limits' } }))).toEqual([
      'Admission: measured → by limits only',
    ]);
  });

  it('defaults each role to the work it runs (internal/policy.DefaultAllowedWork)', () => {
    expect(roleWork(undefined)).toEqual(['chat', 'task', 'issue', 'pipeline', 'deploy']);
    expect(roleWork('dedicated')).toEqual(['chat', 'task', 'issue', 'pipeline', 'deploy']);
    expect(roleWork('interactive')).toEqual(['chat', 'task', 'issue', 'pipeline']);
    expect(roleWork('serving')).toEqual(['deploy']);
    expect(roleWork('control_only')).toEqual([]);
    expect(allowedWork({ role: 'interactive', allowed_work: ['chat', 'deploy'] })).toEqual(['chat', 'deploy']);
    expect(allowedWork(null)).toEqual(roleWork('dedicated'));
    expect(roleAllows('serving', 'issue')).toBe(false);
    expect(roleAllows('serving', 'deploy')).toBe(true);
    expect(roleAllows('interactive', 'deploy')).toBe(true);
    expect(roleAllows('control_only', 'chat')).toBe(false);
  });

  it('saves allowed work against the role: deploys on an interactive machine, nothing else on a serving one', () => {
    const interactive: MachinePolicy = { role: 'interactive' };
    const d = draftFromPolicy(interactive);
    d.allowedWork = ['chat', 'task', 'issue', 'pipeline'];
    expect(policyFromDraft(d, interactive).policy).toEqual({ role: 'interactive' });
    d.allowedWork = ['chat', 'task', 'issue', 'pipeline', 'deploy'];
    expect(policyFromDraft(d, interactive).policy?.allowed_work).toEqual(['chat', 'task', 'issue', 'pipeline', 'deploy']);

    const serving: MachinePolicy = { role: 'serving' };
    const s = draftFromPolicy(serving);
    s.allowedWork = ['chat', 'deploy'];
    expect(policyFromDraft(s, serving).policy).toEqual({ role: 'serving' });
  });

  it('refuses bad numbers and times before asking the hub', () => {
    const d = draftFromPolicy(null);
    d.maxSessions = '1.5';
    expect(policyFromDraft(d, null).error).toContain('whole number');
    d.maxSessions = '';
    d.quietHours = [{ start: '25:00', end: '07:00', days: [] }];
    expect(policyFromDraft(d, null).error).toContain('HH:MM');
    d.quietHours = [{ start: '07:00', end: '07:00', days: [] }];
    expect(policyFromDraft(d, null).error).toContain('different');
  });

  it('defaults the time zone to the browser', () => {
    expect(draftFromPolicy(null).timeZone).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone);
  });

  it('lists what an audit entry changed', () => {
    const meta = JSON.stringify({
      before: { max_sessions: 4 },
      after: { max_sessions: 2, quiet_hours: [{ start: '22:00', end: '07:00' }], time_zone: 'UTC' },
    });
    expect(policyChangeLines(meta)).toEqual([
      'Max sessions: 4 → 2',
      'Quiet hours: none → 22:00–07:00 (UTC)',
    ]);
    expect(policyChangeLines('not json')).toEqual([]);
  });

  it('preserves workspace_roots when saving other policy fields and formats audit diffs', () => {
    const existing = { max_sessions: 2, workspace_roots: ['D:\\code', '~/Projects'] };
    const d = draftFromPolicy(existing);
    d.maxSessions = '4';
    const next = policyFromDraft(d, existing);
    expect(next.policy?.workspace_roots).toEqual(['D:\\code', '~/Projects']);
    expect(next.policy?.max_sessions).toBe(4);

    const meta = JSON.stringify({
      before: {},
      after: { workspace_roots: ['D:\\code', '~/Projects'] },
    });
    expect(policyChangeLines(meta)).toEqual([
      'Workspace roots: auto-detected → D:\\code, ~/Projects',
    ]);
  });

  it('validates per-machine workspace roots against $HOME, /, drive roots, and traversal', () => {
    for (const ok of ['~/Projects', '~/src', 'D:\\code', '/srv/work', 'Documents/GitHub']) {
      expect(validateWorkspaceRoot(ok)).toBeNull();
    }
    for (const bad of ['', '   ', '~', '~/', '/', '\\', 'C:\\', 'D:/', 'C:', '.', '..', '~/../etc']) {
      expect(validateWorkspaceRoot(bad)).not.toBeNull();
    }
  });
});
