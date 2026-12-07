import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { Issue } from '../../core/models/syre.models';
import { PaneSash } from '../PaneSash';
import { FleetView } from '../fleet/FleetView';
import { AutopilotControl } from './AutopilotControl';
import { IssuePanel } from './IssuePanel';
import { NewIssueDialog } from './NewIssueDialog';
import { PlanView } from './PlanView';
import { ReviewPanel } from './ReviewPanel';

function makeIssue(partial: Partial<Issue> & Pick<Issue, 'id' | 'title'>): Issue {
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

describe('Plan, Fleet, and PaneSash Solid 2.0 views', () => {
  afterEach(() => {
    localStorage.removeItem('syre.plan.view');
    localStorage.removeItem('syre.plan.lanes');
  });

  it('PaneSash handles keyboard resize and Home/double-click reset', () => {
    const onResize = vi.fn();
    const onResizeEnd = vi.fn();
    const onReset = vi.fn();

    const { unmount } = render(() => (
      <PaneSash
        side="right"
        label="Review"
        width={400}
        minWidth={300}
        maxWidth={720}
        onResize={onResize}
        onResizeEnd={onResizeEnd}
        onReset={onReset}
      />
    ));

    const sep = screen.getByRole('separator', { name: 'Resize Review panel' });
    expect(sep).toHaveAttribute('aria-valuenow', '400');

    fireEvent.keyDown(sep, { key: 'ArrowLeft' });
    expect(onResize).toHaveBeenCalledWith(416);
    expect(onResizeEnd).toHaveBeenCalledTimes(1);

    fireEvent.keyDown(sep, { key: 'Home' });
    expect(onReset).toHaveBeenCalledTimes(1);

    fireEvent.dblClick(sep);
    expect(onReset).toHaveBeenCalledTimes(2);

    unmount();
  });

  it('PlanView renders board lanes, dims blocked cards, and reveals backlog on toggle', () => {
    const app = createAppContainer({ hostWindow: null });
    app.fleet.mergeProjects([
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z' },
    ]);
    app.issues.upsert(makeIssue({ id: 'epic', sid: 'iep1c1', title: 'Checkout', kind: 'epic', status: 'backlog' }));
    app.issues.upsert(makeIssue({ id: 'a', sid: 'ta', title: 'Schema', parent_id: 'epic', status: 'ready' }));
    app.issues.upsert(makeIssue({ id: 'b', sid: 'tb', title: 'Store', parent_id: 'epic', status: 'ready' }));
    app.issues.upsert(makeIssue({ id: 'c', sid: 'tc', title: 'Later', parent_id: 'epic', status: 'backlog' }));
    app.issues.upsertEdge({ issue_id: 'b', blocked_by_id: 'a', created_at: '' });
    app.issues.setLoaded(true);
    flush();

    const { container, unmount } = render(() => (
      <AppContext value={app}>
        <PlanView />
      </AppContext>
    ));

    expect(screen.getByTestId('work-board')).toBeInTheDocument();
    const blocked = container.querySelector('[data-card="tb"]') as HTMLElement;
    expect(blocked).toBeTruthy();
    expect(blocked.getAttribute('data-blocked')).toBe('true');
    expect(blocked.classList.contains('sy-work-card-blocked')).toBe(true);
    expect(container.querySelector('[data-card="tc"]')).toBeNull();

    fireEvent.click(screen.getByTestId('show-backlog'));
    flush();
    expect(container.querySelector('[data-card="tc"]')).toBeTruthy();

    unmount();
    app.dispose();
  });

  it('AutopilotControl, NewIssueDialog, IssuePanel, ReviewPanel, and FleetView mount cleanly without untracked reads', () => {
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'getIssue').mockResolvedValue({
      issue: makeIssue({ id: 'b', sid: 'tb', title: 'Store', body: 'Write the store' }),
      blocked_by: [],
      repo_bindings: [],
    });
    vi.spyOn(app.api, 'getIssueScope').mockResolvedValue({
      issue_id: 'b',
      scope: { kind: 'all' },
      label: 'All machines',
      machine_ids: [],
    });
    vi.spyOn(app.api, 'listIssueComments').mockResolvedValue({ comments: [] });
    vi.spyOn(app.api, 'listIssueAttempts').mockResolvedValue({ attempts: [] });
    vi.spyOn(app.api, 'getIssuePacket').mockResolvedValue({ packet: {}, text: 'packet preview', tokens: 4 });
    vi.spyOn(app.api, 'getLoadHistory').mockResolvedValue({
      range: '12h',
      start: '2026-11-25T00:00:00Z',
      end: '2026-11-25T12:00:00Z',
      step_seconds: 900,
      retention: '7 days',
      workers: [],
    });

    app.fleet.mergeProjects([
      { id: 'p1', sid: 'pp1', name: 'Billing', is_default: true, created_at: '2026-11-25T00:00:00Z' },
    ]);
    app.fleet.upsertWorker({
      id: 'w1',
      sid: 'mw1',
      name: 'mac-studio-build-farm-rack-03',
      host_group: 'lab',
      os: 'darwin',
      arch: 'arm64',
      isolation: 'host',
      permission_mode: 'sandboxed',
      tags: {},
      status: 'online',
      transport: 'ssh',
      ssh_target: 'bryan@mac-studio-build-farm-rack-03',
      agents: ['claude'],
      active_tasks: 0,
      last_seen_at: '2026-11-25T12:00:00Z',
    });
    const current = makeIssue({ id: 'b', sid: 'tb', title: 'Store', body: 'Write the store' });
    app.issues.upsert(current);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <AutopilotControl />
        <IssuePanel issue={current} />
        <ReviewPanel item={null} />
        <NewIssueDialog open={false} onClose={() => {}} />
        <FleetView />
      </AppContext>
    ));

    expect(screen.getByTestId('autopilot-control')).toBeInTheDocument();
    expect(screen.getByTestId('issue-panel')).toHaveAttribute('data-issue', 'tb');
    expect(screen.getByTestId('review-empty')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-machines')).toBeInTheDocument();
    expect(screen.getByTestId('machine-transport')).toHaveAttribute('aria-label', 'transport ssh');

    unmount();
    app.dispose();
  });
});
