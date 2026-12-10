import { createRouter, defineRoutes } from '@solidjs/router';
import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Issue } from '../../core/models/syre.models';
import { AutopilotControl } from './AutopilotControl';
import { IssuePanel } from './IssuePanel';
import { NewIssueDialog } from './NewIssueDialog';
import { PlanView } from './PlanView';

function makeIssue(partial: Partial<Issue> & Pick<Issue, 'id' | 'title'>): Issue {
  return {
    orphan_policy: '',
    sid: partial.sid ?? partial.id,
    slug: partial.slug ?? partial.title.toLowerCase().replace(/\s+/g, '-'),
    project_id: 'p1',
    kind: 'feature',
    body: '',
    acceptance: [],
    labels: [],
    priority: 'P2',
    status: 'ready',
    created_at: '2026-11-25T00:00:00Z',
    updated_at: '2026-11-25T00:00:00Z',
    version: 1,
    ...partial,
  };
}

/** Stubs the reads an open IssuePanel makes. */
function stubIssueReads(app: AppContainer, issues: Issue[]): void {
  vi.spyOn(app.api, 'getIssue').mockImplementation(async (id: string) => ({
    issue: issues.find((i) => i.id === id)!,
    blocked_by: [],
    repo_bindings: [],
  }));
  vi.spyOn(app.api, 'getIssueScope').mockImplementation(async (id: string) => ({
    issue_id: id,
    scope: { kind: 'all' },
    label: 'All machines',
    machine_ids: [],
  }));
  vi.spyOn(app.api, 'listIssueComments').mockResolvedValue({ comments: [] });
  vi.spyOn(app.api, 'listIssueAttempts').mockResolvedValue({ attempts: [] });
  vi.spyOn(app.api, 'getIssuePacket').mockResolvedValue({ packet: {}, text: '', tokens: 0 });
}

function setWide(wide: boolean): void {
  vi.stubGlobal('matchMedia', (query: string) => ({
    matches: query === '(min-width: 1024px)' ? wide : false,
    media: query,
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
}

describe('Plan side panel', () => {
  let app: AppContainer;
  const issue = makeIssue({ id: 'a', sid: 'ta', title: 'Schema' });

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    stubIssueReads(app, [issue]);
    app.fleet.mergeProjects([
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z', autopilot: false, autopilot_paused: false },
    ]);
    app.issues.upsert(issue);
    app.issues.setLoaded(true);
    flush();
    window.history.pushState({}, '', '/plan/ta');
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    app.dispose();
    window.history.pushState({}, '', '/');
  });

  const open = () => {
    const Router = createRouter({ routes: defineRoutes([{ path: '/plan/:sid?', component: PlanView }]) });
    return render(() => (
      <AppContext value={app}>
        <Router />
      </AppContext>
    ));
  };

  it.each([
    ['wide', true, 'complementary', 'Review'],
    ['narrow', false, 'dialog', 'Issue'],
  ] as const)('mounts the selected issue once when %s', async (_name, wide, role, label) => {
    setWide(wide);
    const { unmount } = open();
    await waitFor(() => expect(screen.getAllByTestId('issue-panel')).toHaveLength(1));
    expect(screen.getByRole(role, { name: label })).toContainElement(screen.getByTestId('issue-panel'));
    expect(app.api.getIssue).toHaveBeenCalledTimes(1);
    unmount();
  });
});

describe('IssuePanel', () => {
  it('drops the previous issue\'s comments and note draft when another issue opens', async () => {
    const app = createAppContainer({ hostWindow: null });
    const a = makeIssue({ id: 'a', sid: 'ta', title: 'Schema' });
    const b = makeIssue({ id: 'b', sid: 'tb', title: 'Store' });
    stubIssueReads(app, [a, b]);
    vi.mocked(app.api.listIssueComments).mockImplementation((id: string) =>
      id === 'a'
        ? Promise.resolve({
            comments: [{ id: 'c1', issue_id: 'a', kind: 'note', author: 'me', body: 'about A', created_at: '' }],
          })
        : new Promise(() => {}),
    );
    const [issue, setIssue] = createSignal(a);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <IssuePanel issue={issue()} />
      </AppContext>
    ));
    await screen.findByText('about A');
    const note = screen.getByTestId('comment-input') as HTMLInputElement;
    fireEvent.input(note, { target: { value: 'for A only' } });
    flush();

    setIssue(b);
    flush();
    await waitFor(() => expect(screen.getByTestId('issue-panel')).toHaveAttribute('data-issue', 'tb'));
    expect(screen.queryByText('about A')).toBeNull();
    expect((screen.getByTestId('comment-input') as HTMLInputElement).value).toBe('');
    unmount();
    vi.restoreAllMocks();
    app.dispose();
  });
});

describe('NewIssueDialog', () => {
  let app: AppContainer;
  const blocker = makeIssue({ id: 'x', sid: 'tx', title: 'Earlier' });

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    app.fleet.mergeProjects([
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z', autopilot: false, autopilot_paused: false },
      { id: 'p2', sid: 'pp2', name: 'Search', is_default: false, created_at: '2026-11-25T00:00:00Z', autopilot: false, autopilot_paused: false },
    ]);
    app.issues.upsert(blocker);
    flush();
    vi.spyOn(app.api, 'createIssue').mockImplementation(async (req) =>
      makeIssue({ id: 'n', sid: 'tn', title: req.title ?? '', project_id: req.project_id ?? '' }),
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
    app.dispose();
  });

  const open = () =>
    render(() => (
      <AppContext value={app}>
        <NewIssueDialog onClose={() => {}} />
      </AppContext>
    ));

  it('drops the previous project\'s blockers when the project changes', async () => {
    const edge = vi.spyOn(app.api, 'addIssueEdge');
    open();
    fireEvent.input(await screen.findByTestId('nt-title'), { target: { value: 'New thing' } });
    fireEvent.click(screen.getByRole('checkbox', { name: /Earlier/ }));
    fireEvent.change(screen.getByTestId('nt-project'), { target: { value: 'p2' } });
    flush();
    fireEvent.click(screen.getByTestId('nt-submit'));
    await waitFor(() => expect(app.api.createIssue).toHaveBeenCalledTimes(1));
    expect(vi.mocked(app.api.createIssue).mock.calls[0][0]).toMatchObject({ project_id: 'p2' });
    expect(edge).not.toHaveBeenCalled();
  });

  it('does not create the issue again after a link failed', async () => {
    vi.spyOn(app.api, 'addIssueEdge').mockRejectedValue(new Error('edge refused'));
    open();
    fireEvent.input(await screen.findByTestId('nt-title'), { target: { value: 'New thing' } });
    fireEvent.click(screen.getByRole('checkbox', { name: /Earlier/ }));
    flush();
    fireEvent.click(screen.getByTestId('nt-submit'));
    expect(await screen.findByTestId('new-issue-error')).toHaveTextContent('edge refused');
    expect(screen.getByTestId('nt-submit')).toBeDisabled();
    fireEvent.submit(screen.getByTestId('new-issue-dialog'));
    flush();
    expect(app.api.createIssue).toHaveBeenCalledTimes(1);
  });
});

describe('Plan board', () => {
  it('keeps a card\'s element when the board is rebuilt', () => {
    const app = createAppContainer({ hostWindow: null });
    app.fleet.mergeProjects([
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z', autopilot: false, autopilot_paused: false },
    ]);
    app.issues.upsert(makeIssue({ id: 'a', sid: 'ta', title: 'Schema' }));
    app.issues.setLoaded(true);
    flush();
    const { container, unmount } = render(() => (
      <AppContext value={app}>
        <PlanView />
      </AppContext>
    ));
    const card = container.querySelector('[data-card="ta"]');
    expect(card).toBeTruthy();

    app.issues.upsert(makeIssue({ id: 'b', sid: 'tb', title: 'Store' }));
    flush();
    expect(container.querySelector('[data-card="tb"]')).toBeTruthy();
    expect(container.querySelector('[data-card="ta"]')).toBe(card);
    unmount();
    app.dispose();
  });
});

describe('AutopilotControl', () => {
  it('shows a failed Play instead of leaving an unhandled rejection', async () => {
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'updateSettings').mockRejectedValue(new Error('hub said no'));
    const toast = vi.spyOn(app.toast, 'error').mockImplementation(() => {});
    const { unmount } = render(() => (
      <AppContext value={app}>
        <AutopilotControl />
      </AppContext>
    ));
    fireEvent.click(screen.getByTestId('autopilot-toggle'));
    await waitFor(() => expect(toast).toHaveBeenCalledWith('Could not play autopilot', 'hub said no'));
    await waitFor(() => expect(screen.getByTestId('autopilot-toggle')).not.toBeDisabled());
    unmount();
    vi.restoreAllMocks();
    app.dispose();
  });
});
