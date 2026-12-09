import { render, screen } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../../core/app-context';
import type { ActivityNode, SessionActivity } from '../../../core/models/activity.models';
import { BackgroundJobs } from './BackgroundJobs';
import { SubagentTranscript } from './SubagentTranscript';

const NOW = Date.now();
const iso = (ms: number) => new Date(ms).toISOString();
const shell = (id: string, command: string): ActivityNode =>
  ({ id, kind: 'shell', state: 'idle', command, started_at: iso(NOW - 1000), since: iso(NOW - 1000), source: 'process' }) as ActivityNode;
const activity = (chat_id: string, nodes: ActivityNode[]): SessionActivity =>
  ({ chat_id, state: 'working', since: iso(NOW), at: iso(NOW), nodes }) as SessionActivity;

describe('background jobs (F7)', () => {
  let app: AppContainer;
  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    app.dispose();
  });

  it("drops the previous chat's jobs when the chat changes", () => {
    const [chat, setChat] = createSignal<{ id: string; a: SessionActivity }>({ id: 'c1', a: activity('c1', [shell('j1', 'npm run dev')]) });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <BackgroundJobs sessionKind="chat" sessionId={chat().id} activity={chat().a} />
      </AppContext>
    ));
    flush();
    expect(screen.getAllByTestId('background-job')).toHaveLength(1);
    setChat({ id: 'c2', a: activity('c2', []) });
    flush();
    expect(screen.queryAllByTestId('background-job')).toHaveLength(0);
    unmount();
  });

  it('fetches a sub-agent transcript once more after the job finishes', async () => {
    vi.useFakeTimers();
    const detail = vi.spyOn(app.api, 'nodeDetail').mockResolvedValue({ node_id: 'a1', available: true, events: [] });
    const running = { id: 'a1', kind: 'subagent', state: 'working', started_at: iso(NOW), since: iso(NOW) } as ActivityNode;
    const [job, setJob] = createSignal<ActivityNode>(running);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SubagentTranscript sessionKind="chat" sessionId="c1" jobId="a1" job={job()} />
      </AppContext>
    ));
    await vi.advanceTimersByTimeAsync(0);
    expect(detail).toHaveBeenCalledTimes(1);
    setJob({ ...running, state: 'done', ended_at: iso(NOW + 1000) } as ActivityNode);
    flush();
    await vi.advanceTimersByTimeAsync(2000);
    expect(detail).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(6000);
    expect(detail).toHaveBeenCalledTimes(2);
    unmount();
  });
});
