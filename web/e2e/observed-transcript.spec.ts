import fs from 'node:fs';
import { expect, Page, WebSocketRoute, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * An observed session's tab streams its transcript (SYR-XHAHC). The e2e daemon runs with
 * agent discovery off, so the observed session is injected over the browser socket, its
 * transcript is served for GET /api/tasks/{id}/transcript, and a live push follows.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerName: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

test.use({ serviceWorkers: 'block' });

test.skip(({ isMobile }) => isMobile, 'observed sessions are a desktop Work view');

test('an observed session tab shows its transcript and follows it live', async ({ page }) => {
  const env = loadEnv();
  let client: WebSocketRoute | null = null;
  await page.routeWebSocket(/\/ws\/client/, (ws) => {
    const server = ws.connectToServer();
    ws.onMessage((m) => server.send(m));
    server.onMessage((m) => ws.send(m));
    client = ws;
  });
  const push = (type: string, payload: unknown) =>
    client?.send(JSON.stringify({ type, payload, ts: new Date().toISOString() }));
  const now = new Date().toISOString();
  await page.route(/\/api\/tasks\/obs-e2e-1\/transcript/, (route) =>
    route.fulfill({
      json: {
        external_id: 'sess-e2e',
        available: true,
        events: [
          {
            chat_id: '',
            seq: 1,
            kind: 'user_message',
            turn_id: 'u1',
            message_id: 'u1',
            text: 'Why does the cache test fail?',
            at: now,
          },
          {
            chat_id: '',
            seq: 2,
            kind: 'message',
            turn_id: 'u1',
            message_id: 'a1',
            text: 'Looking at the eviction policy first.',
            at: now,
          },
        ],
      },
    }),
  );

  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect.poll(() => client !== null).toBe(true);

  push('fleet.update', {
    kind: 'task',
    task: {
      id: 'obs-e2e-1',
      sid: 'tobse2e',
      external_id: 'sess-e2e',
      worker_id: env.workerId,
      agent: 'claude',
      status: 'running',
      origin: 'external',
      session_kind: 'chat',
      mode: 'interactive',
      workdir: '/tmp/obs',
      prompt: '',
      title: 'Cache investigation',
      created_at: now,
      started_at: now,
    },
  });
  const line = page.locator('[data-work-item="tobse2e"] button').first();
  await expect(line).toBeVisible({ timeout: 10_000 });
  await line.click();

  const transcript = page.getByTestId('observed-transcript');
  await expect(transcript).toContainText('Why does the cache test fail?');
  await expect(transcript).toContainText('Looking at the eviction policy first.');
  // Live: the hub relays the daemon's new events.
  push('observed.events', {
    external_id: 'sess-e2e',
    task_id: 'obs-e2e-1',
    events: [
      {
        chat_id: '',
        seq: 3,
        kind: 'message',
        turn_id: 'u1',
        message_id: 'a2',
        text: 'Found it: the TTL is in seconds, not ms.',
        at: now,
      },
    ],
  });
  await expect(transcript).toContainText('Found it: the TTL is in seconds, not ms.');
  // Read-only: no composer in the tab, no broken managed controls (SYR-DP2K9), and Adopt is shown (SYR-JN03G).
  await expect(page.getByTestId('observed-transcript').locator('textarea')).toHaveCount(0);
  await expect(page.getByTestId('session-suspend')).toHaveCount(0);
  await expect(page.getByTestId('session-cancel')).toHaveCount(0);
  await expect(page.getByTestId('session-veto')).toHaveCount(0);
  await expect(page.getByTestId('session-hold-btn')).toHaveCount(0);
  await expect(page.getByTestId('session-adopt')).toBeVisible();
});

test('a /clear in an observed session replaces its open transcript with the new conversation', async ({ page }) => {
  const env = loadEnv();
  let client: WebSocketRoute | null = null;
  await page.routeWebSocket(/\/ws\/client/, (ws) => {
    const server = ws.connectToServer();
    ws.onMessage((m) => server.send(m));
    server.onMessage((m) => ws.send(m));
    client = ws;
  });
  const push = (type: string, payload: unknown) =>
    client?.send(JSON.stringify({ type, payload, ts: new Date().toISOString() }));
  const now = new Date().toISOString();
  // The earlier conversation, as the hub had it when the tab opened. The tab reads it once;
  // after that only the relayed events change it, so a refetch here would bring it back.
  let fetches = 0;
  await page.route(/\/api\/tasks\/obs-e2e-clear\/transcript/, (route) => {
    fetches++;
    return route.fulfill({
      json: {
        external_id: 'sess-e2e-clear',
        available: true,
        truncated: true,
        events: [
          { chat_id: '', seq: 41, kind: 'user_message', turn_id: 'u1', message_id: 'u1', text: 'Fix the sub-agent flicker', at: now },
          { chat_id: '', seq: 42, kind: 'message', turn_id: 'u1', message_id: 'a1', text: 'The tab remounts on every poll.', at: now },
        ],
      },
    });
  });

  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect.poll(() => client !== null).toBe(true);

  const task = {
    id: 'obs-e2e-clear',
    sid: 'tobsclear',
    external_id: 'sess-e2e-clear',
    worker_id: env.workerId,
    agent: 'agy',
    status: 'idle',
    origin: 'external',
    session_kind: 'chat',
    mode: 'interactive',
    workdir: '/tmp/obs',
    prompt: '',
    title: 'Fixing Sub-Agent Chat Flicker',
    created_at: now,
    started_at: now,
  };
  push('fleet.update', { kind: 'task', task });
  const line = page.locator('[data-work-item="tobsclear"] button').first();
  await expect(line).toBeVisible({ timeout: 10_000 });
  await line.click();
  const transcript = page.getByTestId('observed-transcript');
  await expect(transcript).toContainText('The tab remounts on every poll.');

  // /clear, then a prompt: the row keeps its id; the hub relays the reset with the new
  // conversation's first events, numbered from 1.
  push('fleet.update', { kind: 'task', task: { ...task, status: 'running', title: '' } });
  push('observed.events', {
    external_id: 'sess-e2e-clear',
    task_id: 'obs-e2e-clear',
    reset: true,
    events: [{ chat_id: '', seq: 1, kind: 'user_message', turn_id: 'n1', message_id: 'n1', text: 'Start over: why is the row idle?', at: now }],
  });
  await expect(transcript).toContainText('Start over: why is the row idle?');
  await expect(transcript).not.toContainText('Fix the sub-agent flicker');
  await expect(transcript).not.toContainText('The tab remounts on every poll.');
  // The new conversation goes on from seq 2.
  push('observed.events', {
    external_id: 'sess-e2e-clear',
    task_id: 'obs-e2e-clear',
    events: [{ chat_id: '', seq: 2, kind: 'message', turn_id: 'n1', message_id: 'b1', text: 'Its summary row was stale.', at: now }],
  });
  await expect(transcript).toContainText('Its summary row was stale.');
  await expect(transcript).toContainText('Start over: why is the row idle?');
  expect(fetches).toBe(1);
});

test('the machine list shows managed and observed sessions; an observed one opens read-only', async ({
  page,
}) => {
  const env = loadEnv();
  let client: WebSocketRoute | null = null;
  await page.routeWebSocket(/\/ws\/client/, (ws) => {
    const server = ws.connectToServer();
    ws.onMessage((m) => server.send(m));
    server.onMessage((m) => ws.send(m));
    client = ws;
  });
  const push = (type: string, payload: unknown) =>
    client?.send(JSON.stringify({ type, payload, ts: new Date().toISOString() }));
  const now = new Date().toISOString();
  await page.route(/\/api\/tasks\/obs-e2e-2\/transcript/, (route) =>
    route.fulfill({
      json: {
        external_id: 'sess-e2e-2',
        available: true,
        events: [
          {
            chat_id: '',
            seq: 1,
            kind: 'user_message',
            turn_id: 'u1',
            message_id: 'u1',
            text: 'Started in a terminal outside Syre',
            at: now,
          },
        ],
      },
    }),
  );

  await page.goto(`${env.baseURL}/fleet`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect.poll(() => client !== null).toBe(true);

  const task = (id: string, sid: string, title: string, origin: string) => ({
    kind: 'task',
    task: {
      id,
      sid,
      title,
      origin,
      worker_id: env.workerId,
      agent: 'claude',
      status: 'running',
      session_kind: 'chat',
      mode: 'interactive',
      workdir: '/tmp/obs',
      prompt: '',
      created_at: now,
      started_at: now,
      ...(origin === 'external' ? { external_id: 'sess-e2e-2' } : {}),
    },
  });
  push('fleet.update', task('obs-e2e-2', 'tobse2e2', 'Observed refactor', 'external'));
  push('fleet.update', task('man-e2e-2', 'tmane2e2', 'Managed migration', 'direct'));

  const list = page.getByRole('list', { name: `Sessions on ${env.workerName}` });
  await expect(list.locator('[data-session="tobse2e2"]')).toContainText('Observed refactor', {
    timeout: 10_000,
  });
  await expect(list.locator('[data-session="tmane2e2"]')).toContainText('Managed migration');

  await list.locator('[data-session="tobse2e2"]').click();
  const transcript = page.getByTestId('observed-transcript');
  await expect(transcript).toContainText('Started in a terminal outside Syre');
  await expect(transcript.locator('textarea')).toHaveCount(0);
});

test('observed session Adopt when idle switches to adopted chat and Release shows generic banner', async ({
  page,
}) => {
  const env = loadEnv();
  let client: WebSocketRoute | null = null;
  await page.routeWebSocket(/\/ws\/client/, (ws) => {
    const server = ws.connectToServer();
    ws.onMessage((m) => server.send(m));
    server.onMessage((m) => ws.send(m));
    client = ws;
  });
  const push = (type: string, payload: unknown) =>
    client?.send(JSON.stringify({ type, payload, ts: new Date().toISOString() }));
  const now = new Date().toISOString();

  await page.route(/\/api\/tasks\/obs-e2e-adopt\/transcript/, (route) =>
    route.fulfill({
      json: {
        external_id: 'sess-e2e-adopt',
        available: true,
        events: [
          { chat_id: '', seq: 1, kind: 'user_message', turn_id: 'u1', message_id: 'u1', text: 'Investigate lock contention', at: now },
        ],
      },
    }),
  );
  await page.route(/\/api\/tasks\/obs-e2e-adopt\/adopt$/, async (route) => {
    const body = route.request().postDataJSON() as { mode?: string } | null;
    if (body?.mode === 'when_idle') {
      await route.fulfill({
        status: 202,
        json: { ok: true, state: 'waiting', task_id: 'obs-e2e-adopt', live: true, pid: 7777, status: 'working', can_stop: true },
      });
      return;
    }
    await route.fulfill({
      status: 409,
      json: { ok: false, state: 'conflict', task_id: 'obs-e2e-adopt', live: true, pid: 7777, status: 'working', can_stop: true, reason: 'Session is working' },
    });
  });
  await page.route(/\/api\/chats\/chat-e2e-adopted\/events/, (route) =>
    route.fulfill({ json: { events: [], history: { first_seq: 0, last_seq: 0, total: 0 }, offset: 0 } }),
  );
  await page.route(/\/api\/chats\/chat-e2e-adopted\/release$/, (route) =>
    route.fulfill({
      json: {
        ok: true,
        chat_id: 'chat-e2e-adopted',
        chat_sid: 'cadopte2e',
        status: 'released',
        session_id: 'sess-e2e-adopt',
        cwd: '/tmp/obs',
        agent: 'claude',
        cli_command: 'cd /tmp/obs && claude --resume sess-e2e-adopt',
      },
    }),
  );

  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect.poll(() => client !== null).toBe(true);

  push('fleet.update', {
    kind: 'task',
    task: {
      id: 'obs-e2e-adopt',
      sid: 'tadopte2e',
      external_id: 'sess-e2e-adopt',
      worker_id: env.workerId,
      agent: 'claude',
      status: 'running',
      origin: 'external',
      session_kind: 'chat',
      mode: 'interactive',
      workdir: '/tmp/obs',
      prompt: '',
      title: 'Lock investigation',
      created_at: now,
      started_at: now,
    },
  });

  const line = page.locator('[data-work-item="tadopte2e"] button').first();
  await expect(line).toBeVisible({ timeout: 10_000 });
  await line.click();

  // Click Adopt -> live working popover -> click Adopt when idle -> armed Waiting to adopt…
  await page.getByTestId('session-adopt').click();
  await expect(page.getByTestId('adopt-popover')).toContainText('PID 7777');
  await expect(page.getByTestId('adopt-interrupt')).toBeVisible();
  await page.getByTestId('adopt-when-idle').click();
  await expect(page.getByTestId('adopt-waiting')).toBeVisible();

  // Hub pushes the adopted chat and completion update -> tab switches automatically.
  const adoptedChat = {
    id: 'chat-e2e-adopted',
    sid: 'cadopte2e',
    title: 'Lock investigation',
    backend: 'agent',
    provider: '',
    model: '',
    worker_id: env.workerId,
    agent: 'claude',
    account_id: 'claude',
    cwd: '/tmp/obs',
    agent_session_id: 'sess-e2e-adopt',
    status: 'idle',
    fleet_tools: false,
    suspended_by: '',
    keep: false,
    created_at: now,
    updated_at: now,
  };
  push('fleet.update', { kind: 'chat_session', chat_session: adoptedChat });
  push('fleet.update', {
    kind: 'observed_adopt',
    observed_adopt: { task_id: 'obs-e2e-adopt', state: 'adopted', chat_id: 'chat-e2e-adopted', chat_sid: 'cadopte2e' },
  });

  // The adopted chat shows in its session tab and in the chat pane: both offer Release.
  const release = page.getByTestId('session-release-chat').filter({ visible: true }).first();
  await expect(release).toBeVisible({ timeout: 10_000 });

  // Click Release -> hub pushes released status -> generic Released banner with CLI hint & Re-adopt.
  await release.click();
  push('fleet.update', { kind: 'chat_session', chat_session: { ...adoptedChat, status: 'released' } });
  const banner = page.getByTestId('chat-released-banner');
  await expect(banner).toBeVisible({ timeout: 10_000 });
  await expect(page.getByTestId('released-session-id')).toContainText('sess-e2e-adopt');
  await expect(page.getByTestId('released-cli-command')).toContainText('claude --resume sess-e2e-adopt');
  await expect(page.getByTestId('chat-readopt')).toBeVisible();
});
