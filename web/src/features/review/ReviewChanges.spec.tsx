import { render, waitFor } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import { ReviewChanges } from './ReviewChanges';
import type { ReviewDiff, ReviewSubject, ReviewView } from './review.models';

const subject: ReviewSubject = {
  kind: 'task',
  id: 'task-1',
  sid: 't1',
  title: 'Reconnect loop',
  task_id: 'task-1',
  chat_id: 'chat-1',
  repos: [],
};

const reviewView = (): ReviewView => ({
  subject: { ...subject },
  rounds: [],
  next_round: 1,
  heads: [],
  comments: { open: 0, sent: 0, resolved: 0, outdated: 0 },
});

const reviewDiff = (): ReviewDiff => ({ subject: { ...subject }, repos: [] });

describe('ReviewChanges on a work item that is replaced', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.reviewApi, 'get').mockImplementation(() => Promise.resolve(reviewView()));
    vi.spyOn(app.reviewApi, 'comments').mockResolvedValue([]);
    vi.spyOn(app.reviewApi, 'ci').mockRejectedValue(new Error('no ci'));
    vi.spyOn(app.reviewApi, 'delivery').mockRejectedValue(new Error('no plan'));
    vi.spyOn(app.reviewApi, 'diff').mockImplementation(() => Promise.resolve(reviewDiff()));
    vi.spyOn(app.socket, 'onFleetUpdate').mockReturnValue(() => undefined);
    vi.spyOn(app.changes, 'ensure').mockImplementation(() => undefined);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('reads the review and its diff once, not again on every update of the item', async () => {
    const [item, setItem] = createSignal({ id: 'task-1', status: 'review' });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ReviewChanges taskId={item().id} onClose={() => undefined} onNavigate={() => undefined} />
      </AppContext>
    ));
    await waitFor(() => expect(app.reviewApi.diff).toHaveBeenCalledTimes(1));
    expect(app.reviewApi.get).toHaveBeenCalledTimes(1);
    expect(app.reviewApi.comments).toHaveBeenCalledTimes(1);

    // Fleet updates: the same task, a new object each time.
    setItem({ id: 'task-1', status: 'review' });
    flush();
    setItem({ id: 'task-1', status: 'review' });
    flush();
    await new Promise((r) => setTimeout(r, 20));

    expect(app.reviewApi.get).toHaveBeenCalledTimes(1);
    expect(app.reviewApi.comments).toHaveBeenCalledTimes(1);
    expect(app.reviewApi.ci).toHaveBeenCalledTimes(1);
    expect(app.reviewApi.delivery).toHaveBeenCalledTimes(1);
    expect(app.reviewApi.diff).toHaveBeenCalledTimes(1);
    unmount();
  });

  it('reads the other review when the item now names another task', async () => {
    const [item, setItem] = createSignal({ id: 'task-1' });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ReviewChanges taskId={item().id} onClose={() => undefined} onNavigate={() => undefined} />
      </AppContext>
    ));
    await waitFor(() => expect(app.reviewApi.get).toHaveBeenCalledWith('task-1'));
    setItem({ id: 'task-2' });
    flush();
    await waitFor(() => expect(app.reviewApi.get).toHaveBeenCalledWith('task-2'));
    unmount();
  });
});
