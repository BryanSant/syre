import { type Api, type E2EEnv, SIGNED_OUT, expect, signIn, test } from './fixtures';

async function dispatchWaiting(api: Api, env: E2EEnv, title: string): Promise<{ id: string; sid: string }> {
  const res = await api<{ task_id: string }>('POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'mock',
    repo_path: env.workdir,
    prompt: `${title}\nWAIT_INPUT`,
    mode: 'interactive',
    // A direct session: an Orchestrator dispatch to a chat-capable account (the mock)
    // runs as an agent chat, and this needs the mock's scripted terminal session.
    origin: 'direct',
  });
  let sid = '';
  await expect
    .poll(async () => {
      const t = await api<{ task_sid: string; status: string }>('GET', `/api/tasks/${res.task_id}`);
      sid = t.task_sid;
      return t.status;
    })
    .toBe('waiting_input');
  return { id: res.task_id, sid };
}

async function createAgentChat(api: Api, env: E2EEnv, title: string): Promise<{ id: string; sid: string }> {
  const res = await api<{ id: string; sid: string }>('POST', '/api/chats', {
    title,
    backend: 'agent',
    worker_id: env.workerId,
    agent: 'mock',
    cwd: env.workdir,
  });
  return { id: res.id, sid: res.sid };
}

test.describe('PWA deep links by sid (desktop)', () => {
  test.skip(({ isMobile }) => isMobile, 'desktop deep links');

  test('opens task, chat, and machine via /work/<sid>, /<sid>, reload, and unknown sid shows not-found', async ({ browser, page, env, api }) => {
    await page.goto('/');

    const task = await dispatchWaiting(api, env, 'Deep link task');
    const chat = await createAgentChat(api, env, 'Deep link chat');

    try {
      // Each fresh context is signed out on purpose: the deep link must survive sign-in.
      // 1. Fresh context (empty localStorage, signed out): /work/<taskSid> opens the tab after sign-in and survives reload.
      const ctx1 = await browser.newContext({ baseURL: env.baseURL, storageState: SIGNED_OUT, viewport: { width: 1440, height: 900 }, permissions: ['clipboard-read', 'clipboard-write'] });
      try {
        const p1 = await ctx1.newPage();
        await signIn(p1, `/work/${task.sid}`);
        await expect(p1).toHaveURL(new RegExp(`/work/${task.sid}$`));
        const tab = p1.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"] [role="tab"]`);
        await expect(tab).toBeVisible();
        await expect(tab).toHaveAttribute('aria-selected', 'true');
        await expect(p1.getByTestId('session-strip')).toContainText(task.sid.toUpperCase());

        // Copy link action on the session tab copies origin + '/' + sid.
        await p1.getByTestId('copy-session-link').click();
        const copiedSessionUrl = await p1.evaluate(() => navigator.clipboard.readText());
        expect(copiedSessionUrl).toBe(`${env.baseURL}/${task.sid}`);

        // Reload preserves the open tab.
        await p1.reload();
        await expect(p1).toHaveURL(new RegExp(`/work/${task.sid}$`));
        await expect(p1.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"] [role="tab"]`)).toHaveAttribute('aria-selected', 'true');
      } finally {
        await ctx1.close();
      }

      // 2. Fresh context: mode-agnostic /<taskSid> redirects to /work/<taskSid> and opens the tab.
      const ctx2 = await browser.newContext({ baseURL: env.baseURL, storageState: SIGNED_OUT, viewport: { width: 1440, height: 900 } });
      try {
        const p2 = await ctx2.newPage();
        await signIn(p2, `/${task.sid}`);
        await expect(p2).toHaveURL(new RegExp(`/work/${task.sid}$`));
        await expect(p2.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"] [role="tab"]`)).toHaveAttribute('aria-selected', 'true');
      } finally {
        await ctx2.close();
      }

      // 2b. IDs are shown uppercase (SYR-B98N4): a pasted /TXXXXX link and /work/TXXXXX
      // open the same session, the short link lands on the lowercase route, and the API
      // finds the task by its uppercase ID.
      const ctx2b = await browser.newContext({ baseURL: env.baseURL, storageState: SIGNED_OUT, viewport: { width: 1440, height: 900 } });
      try {
        const p2b = await ctx2b.newPage();
        const upper = task.sid.toUpperCase();
        await signIn(p2b, `/${upper}`);
        await expect(p2b).toHaveURL(new RegExp(`/work/${task.sid}$`));
        await expect(p2b.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"] [role="tab"]`)).toHaveAttribute('aria-selected', 'true');
        await p2b.goto(`/work/${upper}`);
        await expect(p2b.getByTestId('work-tabs').locator(`[data-tab="${task.sid}"] [role="tab"]`)).toHaveAttribute('aria-selected', 'true');
        await expect(p2b.getByTestId('session-strip')).toContainText(upper);
        const status = await p2b.evaluate(async (id) => (await fetch(`/api/tasks/${id}`, { credentials: 'same-origin' })).status, upper);
        expect(status).toBe(200);
      } finally {
        await ctx2b.close();
      }

      // 3. Fresh context: mode-agnostic /<chatSid> redirects to /work/<chatSid> and opens the chat tab.
      const ctx3 = await browser.newContext({ baseURL: env.baseURL, storageState: SIGNED_OUT, viewport: { width: 1440, height: 900 } });
      try {
        const p3 = await ctx3.newPage();
        await signIn(p3, `/${chat.sid}`);
        await expect(p3).toHaveURL(new RegExp(`/work/${chat.sid}$`));
        await expect(p3.getByTestId('work-tabs').locator(`[data-tab="${chat.sid}"] [role="tab"]`)).toHaveAttribute('aria-selected', 'true');
      } finally {
        await ctx3.close();
      }

      // 4. Fresh context: mode-agnostic /<workerSid> redirects to /fleet/<workerSid>, highlights the machine, and Copy link in machine detail works.
      const ctx4 = await browser.newContext({ baseURL: env.baseURL, storageState: SIGNED_OUT, viewport: { width: 1440, height: 900 }, permissions: ['clipboard-read', 'clipboard-write'] });
      try {
        const p4 = await ctx4.newPage();
        await signIn(p4, `/${env.workerSid}`);
        await expect(p4).toHaveURL(new RegExp(`/fleet/${env.workerSid}$`));
        const machineRow = p4.locator(`[data-machine="${env.workerSid}"]`);
        await expect(machineRow).toHaveClass(/sy-machine-selected/);

        await p4.getByTestId(`machine-details-${env.workerSid}`).click();
        await p4.getByTestId('copy-machine-link').click();
        const copiedMachineUrl = await p4.evaluate(() => navigator.clipboard.readText());
        expect(copiedMachineUrl).toBe(`${env.baseURL}/${env.workerSid}`);
      } finally {
        await ctx4.close();
      }

      // 5. Unknown sids show clear not-found states instead of silently dropping.
      await page.goto('/work/tnope99');
      await expect(page.getByTestId('work-not-found')).toContainText('TNOPE99');

      await page.goto('/fleet/mnope99');
      await expect(page.getByTestId('fleet-not-found')).toContainText('MNOPE99');

      await page.goto('/plan/tnope99');
      await expect(page.getByTestId('work-not-found')).toContainText('TNOPE99');
    } finally {
      await api('POST', `/api/tasks/${task.id}/cancel`).catch(() => undefined);
      await api('DELETE', `/api/chats/${chat.id}`).catch(() => undefined);
    }
  });
});

test.describe('PWA deep links by sid (mobile)', () => {
  test.skip(({ isMobile }) => !isMobile, 'mobile deep links');

  test('redirects /<taskSid> to /inbox/<taskSid> on phone width in a fresh context', async ({ browser, page, env, api }) => {
    await page.goto('/');

    const task = await dispatchWaiting(api, env, 'Mobile deep link task');

    try {
      const ctx = await browser.newContext({
        baseURL: env.baseURL,
        storageState: SIGNED_OUT,
        viewport: { width: 390, height: 844 },
        isMobile: true,
        hasTouch: true,
      });
      try {
        const p = await ctx.newPage();
        await signIn(p, `/${task.sid}`);
        await expect(p).toHaveURL(new RegExp(`/inbox/${task.sid}$`));
        await expect(p.getByRole('heading', { level: 1 })).toContainText('Mobile deep link task');
        await expect(p.getByText(task.sid).first()).toBeVisible();
      } finally {
        await ctx.close();
      }
    } finally {
      await api('POST', `/api/tasks/${task.id}/cancel`).catch(() => undefined);
    }
  });
});
