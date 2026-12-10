import {  describe, expect, it } from 'vitest';
import { Repo, Issue, Worker } from '../core/models/syre.models';
import {  chatTerminalContext, inboxContext, machineContext, repoContext, issueContext, wantsDialog } from './session-entry';

const worker = (id: string, over: Partial<Worker> = {}): Worker =>
  ({ id, sid: `m${id}`, name: `node-${id}`, host_group: 'lab', os: 'linux', arch: 'amd64', isolation: 'host', permission_mode: 'full_access', agents: ['claude', 'shell'], tags: {}, status: 'online', last_seen_at: new Date().toISOString(), ...over }) as Worker;

const tk = (over: Partial<Issue> = {}): Issue => ({
  orphan_policy: '',
  id: 't1',
  sid: 'ih2n68',
  slug: 'project-first-new',
  project_id: 'p1',
  kind: 'feature',
  title: 'Project-first New session flow',
  body: '',
  acceptance: [],
  labels: [],
  priority: 'P2',
  status: 'ready',
  created_at: '2026-11-28T00:00:00Z',
  updated_at: '2026-11-28T00:00:00Z',
  version: 1,
  ...over,
});

describe('entry point contexts (docs/design/work-context.md)', () => {
  it('Work on it: project, issue and its repo bindings', () => {
    expect(issueContext(tk(), [{ repo_id: 'r1' }, { repo_id: 'r2' }])).toEqual({ projectId: 'p1', issueId: 't1', repoIds: ['r1', 'r2'] });
    // No bindings: the work context offers the project's repos.
    expect(issueContext(tk(), [])).toEqual({ projectId: 'p1', issueId: 't1' });
  });

  it('Chat on a repo: project and repo; machine detail: the machine', () => {
    expect(repoContext({ id: 'r1', project_ids: ['p1'] } as Repo)).toEqual({ projectId: 'p1', repoIds: ['r1'] });
    expect(machineContext(worker('w1'))).toEqual({ workerId: 'w1' });
    expect(machineContext(null)).toEqual({});
  });

  it('chat header: an Orchestrator chat’s scope machine and folder; an agent chat’s machine and cwd', () => {
    const online = (id: string) => id !== 'off';
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'all' }, folder: '~/src/syre', online })).toEqual({ paths: ['~/src/syre'] });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'machine', id: 'w1' }, folder: '~', online })).toEqual({ workerId: 'w1' });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'machines', ids: ['off', 'w2'] }, online })).toEqual({ workerId: 'w2' });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'group', id: 'g' }, scopeMachineIds: ['w3'], online })).toEqual({ workerId: 'w3' });
    expect(chatTerminalContext({ orchestrator: false, workerId: 'w4', folder: '/srv/app' })).toEqual({ workerId: 'w4', paths: ['/srv/app'] });
    expect(chatTerminalContext({ orchestrator: false })).toEqual({});
  });

  it('phone inbox: nothing', () => {
    expect(inboxContext()).toEqual({});
  });

  it('⌥ asks for the dialog', () => {
    expect(wantsDialog({ altKey: true })).toBe(true);
    expect(wantsDialog({ altKey: false })).toBe(false);
    expect(wantsDialog(null)).toBe(false);
  });
});

