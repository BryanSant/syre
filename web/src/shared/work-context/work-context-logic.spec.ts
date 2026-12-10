import { describe, expect, it } from 'vitest';
import { Project, Repo, Issue, Worker, WorkerStatus } from '../../core/models/syre.models';
import {
  PhoneScreen,
  WorkContextSelection,
  WorkStep,
  phoneBack,
  phoneNext,
  phoneRows,
  phoneScreenAt,
  phoneScreens,
  phoneViews,
  branchType,
  checkoutPath,
  defaultBranch,
  dispatchFields,
  guessProject,
  knownSteps,
  machineForRepo,
  parseTypedRepo,
  recentProjectIds,
  searchWorkItems,
  slugify,
  stepViews,
  summarySegments,
} from './work-context-logic';

const project = (id: string, name: string, isDefault = false): Project => ({ id, sid: id, name, is_default: isDefault, created_at: '', autopilot: false, autopilot_paused: false });
const repo = (id: string, name: string, projectId = 'p1', remote = `github.com/acme/${name}`): Repo => ({ id, sid: id, project_ids: [projectId], name, identity: 'remote', remote_url: remote, created_at: '' });
const issue = (over: Partial<Issue> = {}): Issue => ({
  orphan_policy: '',
  id: 't1',
  sid: 'ih2n68',
  slug: 'project-first-new',
  project_id: 'p1',
  kind: 'feature',
  title: 'Project-first New session flow',
  acceptance: [],
  labels: [],
  priority: 'P2',
  status: 'ready',
  created_at: '',
  updated_at: '',
  version: 1,
  ...over,
});
const worker = (id: string, name: string, checkouts: { path: string; remote_url: string }[] = [], status: WorkerStatus = 'online'): Worker => ({
  id,
  sid: id,
  name,
  host_group: 'default',
  os: 'darwin',
  arch: 'arm64',
  isolation: 'host',
  permission_mode: 'full_access',
  agents: [],
  tags: {},
  status,
  active_tasks: 0,
  last_seen_at: '',
  transport: 'outbound',
  drained: false,
  agents_use_git_bash: false,
  facts: { collected_at: '', cpu_cores: 8, ram_total_mb: 1, swap_total_mb: 0, swap_used_mb: 0, disk_total_gb: 100, disk_free_gb: 18, tmp_is_tmpfs: false, is_wsl: false, is_container: false, is_mac_container: false, is_vm: false, checkouts },
});
const none = new Set<WorkStep>();

describe('work context skip rules', () => {
  it('asks every step when the entry point knows nothing', () => {
    expect(knownSteps({}, ['r1'])).toEqual({ project: false, work: false, repo: false });
  });

  it('skips project, work item and repo from an issue with one repo binding', () => {
    expect(knownSteps({ issueId: 't1' }, ['r1'])).toEqual({ project: true, work: true, repo: true });
  });

  it('asks for the repo when the issue has several candidates', () => {
    expect(knownSteps({ issueId: 't1' }, ['r1', 'r2'])).toEqual({ project: true, work: true, repo: false });
  });

  it('skips the project only, from a project with one repo (the work item is still open)', () => {
    expect(knownSteps({ projectId: 'p1' }, ['r1'])).toEqual({ project: true, work: false, repo: false });
  });

  it('skips the repo (and its project) from a repo', () => {
    expect(knownSteps({ repoIds: ['r1'] }, [])).toEqual({ project: true, work: false, repo: true });
  });

  it('counts a new task as an answered work item', () => {
    expect(knownSteps({ projectId: 'p1', newTaskTitle: 'Fix it' }, ['r1'])).toMatchObject({ work: true, repo: true });
  });

  it('No project answers the project step and leaves no work item', () => {
    expect(knownSteps({ projectId: '' }, [])).toEqual({ project: true, work: false, repo: false });
  });

  it('shows answered steps on the summary line, the rest as rows', () => {
    const known = knownSteps({ issueId: 't1' }, ['r1']);
    expect(stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, known, none)).toEqual({
      project: 'summary',
      work: 'summary',
      repo: 'summary',
      branch: 'row',
      where: 'row',
    });
  });

  it('reopens a step edited from the summary line', () => {
    const known = knownSteps({ issueId: 't1' }, ['r1']);
    expect(stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, known, new Set<WorkStep>(['work']))).toMatchObject({ project: 'summary', work: 'row', repo: 'summary' });
  });

  it('hides the work item with no project, and the branch until a repo or folder is known', () => {
    const known = knownSteps({}, []);
    expect(stepViews({ projectId: '', repoIds: [], paths: [] }, known, none)).toEqual({ project: 'row', work: 'hidden', repo: 'row', branch: 'hidden', where: 'row' });
    expect(stepViews({ projectId: '', repoIds: [], paths: ['~'] }, known, none).branch).toBe('hidden');
    expect(stepViews({ projectId: '', repoIds: [], paths: ['~/src/x'] }, known, none).branch).toBe('row');
    expect(stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, known, none).branch).toBe('row');
  });
});

describe('work context summary line', () => {
  const views = stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, { project: true, work: true, repo: true }, none);

  it('reads project › work item › repo', () => {
    const segs = summarySegments(views, { project: project('p1', 'Syre'), issue: issue(), newTaskTitle: '', repos: [repo('r1', 'syre')], paths: [] });
    expect(segs).toEqual([
      { step: 'project', label: 'Syre' },
      { step: 'work', label: 'IH2N68-project-first-new Project-first New session flow' },
      { step: 'repo', label: 'syre' },
    ]);
  });

  it('names a new task and several repos and folders', () => {
    const segs = summarySegments(views, { project: project('p1', 'Syre'), issue: null, newTaskTitle: ' Fix the flaky proctree test ', repos: [repo('r1', 'syre'), repo('r2', 'syre-web')], paths: ['~/src/x'] });
    expect(segs.map((s) => s.label)).toEqual(['Syre', 'New task: Fix the flaky proctree test', 'syre, syre-web, ~/src/x']);
  });

  it('says No project, and leaves out steps that are asked', () => {
    const v = stepViews({ projectId: '', repoIds: [], paths: [] }, { project: true, work: false, repo: false }, none);
    expect(summarySegments(v, { project: null, issue: null, newTaskTitle: '', repos: [], paths: [] })).toEqual([{ step: 'project', label: 'No project' }]);
  });

  it('is empty when nothing is known', () => {
    const v = stepViews({ projectId: 'p1', repoIds: [], paths: [] }, { project: false, work: false, repo: false }, none);
    expect(summarySegments(v, { project: project('p1', 'Syre'), issue: null, newTaskTitle: '', repos: [], paths: [] })).toEqual([]);
  });
});

describe('work context branch default', () => {
  it('is <type>/<issue-ref> with the type from the issue kind', () => {
    expect(defaultBranch(issue())).toBe('feat/ih2n68-project-first-new');
    expect(defaultBranch(issue({ kind: 'bug', sid: 'iabcde', slug: 'proctree-test-flakes', title: 'Proctree test flakes' }))).toBe('bug/iabcde-proctree-test-flakes');
    expect(defaultBranch(issue({ kind: 'chore', sid: 'i7jk1m', slug: 'bump-deps', title: 'Bump deps' }))).toBe('chore/i7jk1m-bump-deps');
  });

  it('maps containers and spikes to feat', () => {
    for (const k of ['feature', 'epic', 'initiative', 'spike'] as const) expect(branchType(k)).toBe('feat');
    expect(branchType('bug')).toBe('bug');
    expect(branchType('chore')).toBe('chore');
  });

  it('follows a branch template when the project or fleet has one (SYR-3XZER)', () => {
    const t = issue({ kind: 'bug', sid: 'ia1b2c', slug: 'crash-cache-empty', title: 'Crash when the cache is empty', created_at: '2026-11-02T09:00:00Z' });
    expect(defaultBranch(t, '', { template: '{type}/{ref}-{slug}' })).toBe('bug/ia1b2c-crash-cache-empty');
    // The tracker's ID is {ref}; Syre's own is {sid}.
    const ka = { ...t, display_id: 'SYR-A1B23' };
    expect(defaultBranch(ka, '', { template: '{user}/{ref}', user: 'bryan' })).toBe('bryan/SYR-A1B23');
    expect(defaultBranch(ka, '', { template: '{project}/{sid}', projectName: 'Web App' })).toBe('web-app/ia1b2c');
    // An issue's date is its creation day (what Autopilot uses); a new task's is today.
    expect(defaultBranch(t, '', { template: 'release/{date}-{sid}' })).toBe('release/2026-11-02-ia1b2c');
    expect(defaultBranch(null, 'Spike the pager', { template: '{date}/{slug}', today: new Date(2026, 10, 29) })).toBe('2026-11-29/spike-the-pager');
    // Empty variables drop out; a template that renders to nothing keeps the default.
    expect(defaultBranch(t, '', { template: '{user}/{ref}' })).toBe('ia1b2c');
    expect(defaultBranch(t, '', { template: '{user}' })).toBe('bug/ia1b2c-crash-cache-empty');
    // No work item: still nothing.
    expect(defaultBranch(null, '', { template: '{type}/{slug}' })).toBe('');
  });

  it('is a slug of the line for a new task, and empty without a work item', () => {
    expect(defaultBranch(null, 'Fix the flaky proctree test!')).toBe('fix-the-flaky-proctree-test');
    expect(defaultBranch(null, '')).toBe('');
  });

  it('slugs are lower-case words, capped in words and length', () => {
    expect(slugify('Café: UTF-8 & "quotes"')).toBe('cafe-utf-8-quotes');
    expect(slugify('one two three four five')).toBe('one-two-three-four');
    expect(slugify('internationalization-everywhere now')).toBe('internationalization');
    expect(slugify('x'.repeat(30))).toBe('x'.repeat(24));
    expect(slugify('   ')).toBe('');
  });
});

describe('work context data', () => {
  it('guesses the project: given, else the issue’s or repo’s, else the most recent', () => {
    const repos = [repo('r1', 'syre', 'p2')];
    expect(guessProject({ projectId: '' }, { issue: issue(), repos, recent: ['p3'] })).toBe('');
    expect(guessProject({ issueId: 't1' }, { issue: issue(), repos, recent: ['p3'] })).toBe('p1');
    expect(guessProject({ repoIds: ['r1'] }, { issue: null, repos, recent: ['p3'] })).toBe('p2');
    expect(guessProject({}, { issue: null, repos, recent: ['p3'] })).toBe('p3');
    expect(guessProject({}, { issue: null, repos, recent: [] })).toBe('');
  });

  it('lists recent projects from sessions, newest first, without the default project', () => {
    const projects = [project('p1', 'Syre'), project('p2', 'jk'), project('d', 'Default', true)];
    const tasks = [
      { project_id: 'p1', created_at: '2026-11-01' },
      { project_id: 'd', created_at: '2026-11-05' },
      { project_id: 'p2', created_at: '2026-11-03' },
      { project_id: 'p1', created_at: '2026-11-04' },
    ];
    expect(recentProjectIds(tasks, projects)).toEqual(['p1', 'p2']);
  });

  it('searches open work items by ref or title', () => {
    const list = [
      issue({ id: 'a', sid: 'iaaaa1', slug: 'flaky-proctree-test', title: 'Flaky proctree test', updated_at: '2' }),
      issue({ id: 'b', sid: 'ibbbb2', slug: 'work-context', external_id: 'PLAT-1043', title: 'Work context', updated_at: '3' }),
      issue({ id: 'c', sid: 'icccc3', slug: 'old', title: 'Old', status: 'done' }),
      issue({ id: 'd', sid: 'idddd4', slug: 'other-project', title: 'Other project', project_id: 'p2' }),
    ];
    expect(searchWorkItems(list, 'p1', '').map((t) => t.id)).toEqual(['b', 'a']);
    expect(searchWorkItems(list, 'p1', 'IAAAA1').map((t) => t.id)).toEqual(['a']);
    expect(searchWorkItems(list, 'p1', 'iaaaa1-flaky').map((t) => t.id)).toEqual(['a']);
    // An external issue ID finds it too, bare or as the ID-slug reference.
    expect(searchWorkItems(list, 'p1', 'plat-1043').map((t) => t.id)).toEqual(['b']);
    expect(searchWorkItems(list, 'p1', 'PLAT-1043-work-context').map((t) => t.id)).toEqual(['b']);
    expect(searchWorkItems(list, 'p1', 'context').map((t) => t.id)).toEqual(['b']);
    expect(searchWorkItems(list, 'p1', 'old')).toEqual([]);
  });

  it('finds a machine’s checkout of a repo and prefers machines that have one', () => {
    const r = repo('r1', 'syre', 'p1', 'https://github.com/acme/syre.git');
    const a = worker('a', 'studio');
    const b = worker('b', 'bocabox', [{ path: '/src/syre', remote_url: 'git@github.com:acme/syre.git' }]);
    expect(checkoutPath(b, r)).toBe('/src/syre');
    expect(checkoutPath(a, r)).toBe('');
    expect(machineForRepo([a, b], r, 'a')).toBe('b');
    expect(machineForRepo([a, b], r, 'b')).toBe('b');
    expect(machineForRepo([a, worker('c', 'off', [{ path: '/x', remote_url: 'github.com/acme/syre' }], 'offline')], r, 'a')).toBe('a');
    expect(machineForRepo([a, b], undefined, 'a')).toBe('a');
  });

  it('reads a typed path, ssh://machine/dir or forge URL', () => {
    const deps = { repos: [repo('r1', 'syre')], workers: [worker('b', 'bocabox')], projectName: 'Syre' };
    expect(parseTypedRepo('~/src/x', deps)).toEqual({ kind: 'path', path: '~/src/x' });
    expect(parseTypedRepo('ssh://bocabox/home/me/src', deps)).toEqual({ kind: 'path', path: '/home/me/src', workerId: 'b' });
    expect(parseTypedRepo('ssh://me@bocabox/~/src', deps)).toEqual({ kind: 'path', path: '~/src', workerId: 'b' });
    expect(parseTypedRepo('git@github.com:acme/syre.git', deps)).toEqual({ kind: 'repo', repoId: 'r1' });
    expect(parseTypedRepo('syre', deps)).toEqual({ kind: 'repo', repoId: 'r1' });
    const unknown = parseTypedRepo('https://github.com/acme/other', deps);
    expect(unknown.kind).toBe('unknown');
    expect(unknown.kind === 'unknown' && unknown.error).toContain("Syre's repos");
  });

  it('a new task asks the hub to create its issue with the repo bindings (SYR-177GB)', () => {
    const sel: WorkContextSelection = { projectId: 'p1', newTaskTitle: ' Fix the flaky test ', repoIds: ['r2', 'r1'], paths: [], branch: 'fix-the-flaky-test', checkout: true, kind: 'chat', cwd: '/src/web', problem: '' };
    expect(dispatchFields(sel)).toMatchObject({ project_id: 'p1', issue_id: undefined, new_task: { title: 'Fix the flaky test', repo_ids: ['r2', 'r1'] }, repo_id: 'r2', branch: 'fix-the-flaky-test', use_checkout: true });
    // A typed folder only: no bindings.
    expect(dispatchFields({ ...sel, repoIds: [], paths: ['/tmp/x'] }).new_task).toEqual({ title: 'Fix the flaky test' });
    // An existing issue wins; no project or a blank line: no new task.
    expect(dispatchFields({ ...sel, issueId: 't1' }).new_task).toBeUndefined();
    expect(dispatchFields({ ...sel, projectId: '' }).new_task).toBeUndefined();
    expect(dispatchFields({ ...sel, newTaskTitle: '   ' }).new_task).toBeUndefined();
  });

  it('fills the dispatch fields', () => {
    const sel: WorkContextSelection = { projectId: 'p1', issueId: 't1', repoIds: ['r1', 'r2'], paths: [], branch: ' feat/x ', checkout: true, workerId: 'b', kind: 'chat', cwd: '/src/syre', problem: '' };
    expect(dispatchFields(sel)).toEqual({ worker_selector: { worker_id: 'b' }, project_id: 'p1', issue_id: 't1', repo_id: 'r1', repo_path: '/src/syre', branch: 'feat/x', use_checkout: true });
    // No Syre checkout, or no branch: the session works in the person's own checkout.
    expect(dispatchFields({ ...sel, checkout: false })).toMatchObject({ branch: undefined, use_checkout: false });
    expect(dispatchFields({ ...sel, branch: '' })).toMatchObject({ branch: undefined, use_checkout: false });
    expect(dispatchFields({ projectId: '', repoIds: [], paths: [], checkout: true, kind: 'terminal', cwd: '', problem: '' })).toEqual({
      worker_selector: undefined,
      project_id: undefined,
      issue_id: undefined,
      repo_id: undefined,
      repo_path: '~',
      branch: undefined,
      use_checkout: false,
    });
  });
});

describe('work context on a phone: one step per screen (SYR-F74TA)', () => {
  const asked = { project: false, work: false, repo: false };
  const rowAll = stepViews({ projectId: 'p1', repoIds: [], paths: [] }, asked, none);

  it('nothing known: project, work item, repo, then the last screen', () => {
    expect(phoneScreens(rowAll)).toEqual(['project', 'work', 'repo', 'final']);
    expect(phoneScreenAt(phoneScreens(rowAll), null)).toBe('project');
  });

  it('skips the steps the entry point answered, as on desktop', () => {
    const fromIssue = stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, { project: true, work: true, repo: true }, none);
    expect(phoneScreens(fromIssue)).toEqual(['final']);
    const fromProject = stepViews({ projectId: 'p1', repoIds: [], paths: [] }, { project: true, work: false, repo: false }, none);
    expect(phoneScreens(fromProject)).toEqual(['work', 'repo', 'final']);
    // No project: no work item, the folder screen.
    const shell = stepViews({ projectId: '', repoIds: [], paths: [] }, asked, none);
    expect(phoneScreens(shell)).toEqual(['project', 'repo', 'final']);
  });

  it('skips the repo once the chosen work item leaves one, unless reopened', () => {
    expect(phoneScreens(rowAll, { repoImplied: true })).toEqual(['project', 'work', 'final']);
    expect(phoneScreens(rowAll, { repoImplied: true, reopened: new Set<WorkStep>(['repo']) })).toEqual(['project', 'work', 'repo', 'final']);
  });

  it('Next and Back walk the screens; Back is gone on the first', () => {
    const screens = phoneScreens(rowAll);
    expect(phoneNext(screens, 'project')).toBe('work');
    expect(phoneNext(screens, 'repo')).toBe('final');
    expect(phoneNext(screens, 'final')).toBe('final');
    expect(phoneBack(screens, 'final')).toBe('repo');
    expect(phoneBack(screens, 'work')).toBe('project');
    expect(phoneBack(screens, 'project')).toBeNull();
    expect(phoneBack(['final'], 'final')).toBeNull();
  });

  it('a screen that goes away (the work item implied the repo) moves on to the next', () => {
    expect(phoneScreenAt(['project', 'work', 'final'], 'repo')).toBe('final');
    expect(phoneScreenAt(['project', 'repo', 'final'], 'work')).toBe('repo');
    expect(phoneScreenAt(['project', 'work', 'final'], 'work')).toBe('work');
  });

  it('the summary line grows as screens are passed', () => {
    const screens = phoneScreens(rowAll);
    const parts = { project: project('p1', 'Syre'), issue: issue(), newTaskTitle: '', repos: [repo('r1', 'syre')], paths: [] };
    const steps = (at: PhoneScreen) => summarySegments(phoneViews(rowAll, screens, at), parts).map((s) => s.step);
    expect(steps('project')).toEqual([]);
    expect(steps('work')).toEqual(['project']);
    expect(steps('repo')).toEqual(['project', 'work']);
    expect(steps('final')).toEqual(['project', 'work', 'repo']);
  });

  it('steps the entry point answered are on the line from the first screen; a hidden step never is', () => {
    const fromProject = stepViews({ projectId: 'p1', repoIds: [], paths: [] }, { project: true, work: false, repo: false }, none);
    expect(phoneViews(fromProject, phoneScreens(fromProject), 'work')).toMatchObject({ project: 'summary', work: 'row', repo: 'row' });
    const shell = stepViews({ projectId: '', repoIds: [], paths: [] }, asked, none);
    expect(phoneViews(shell, phoneScreens(shell), 'final')).toMatchObject({ project: 'summary', work: 'hidden', repo: 'summary' });
    // An implied repo is answered even before the last screen.
    expect(phoneViews(rowAll, phoneScreens(rowAll, { repoImplied: true }), 'work').repo).toBe('summary');
  });

  it('a repo with no checkout on the machine opens on the last screen, beside the where hint', () => {
    const fromIssue = stepViews({ projectId: 'p1', repoIds: ['r1'], paths: [] }, { project: true, work: true, repo: true }, none);
    const screens = phoneScreens(fromIssue);
    expect(screens).toEqual(['final']);
    expect(phoneRows(fromIssue, screens, 'final')).toEqual({ project: false, work: false, repo: false, branch: true, where: true });
    expect(phoneRows(fromIssue, screens, 'final', true)).toEqual({ project: false, work: false, repo: true, branch: true, where: true });
    expect(phoneViews(fromIssue, screens, 'final', true)).toMatchObject({ project: 'summary', work: 'summary', repo: 'row' });
    // A repo that is its own screen stays there.
    expect(phoneRows(rowAll, phoneScreens(rowAll), 'final', true).repo).toBe(false);
  });
});
