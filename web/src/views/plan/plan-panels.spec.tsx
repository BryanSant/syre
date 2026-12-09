import { createRouter, defineRoutes } from '@solidjs/router';
import { render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Issue } from '../../core/models/syre.models';
import { PlanView } from './PlanView';

export function makeIssue(partial: Partial<Issue> & Pick<Issue, 'id' | 'title'>): Issue {
  return {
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
    ...partial,
  };
}

/** Stubs the reads an open IssuePanel makes. */
export function stubIssueReads(app: AppContainer, issues: Issue[]): void {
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
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z' },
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
