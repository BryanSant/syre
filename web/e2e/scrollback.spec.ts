import fs from 'node:fs';
import path from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { expect, Locator, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * Infinite scrollback for chats (SYR-HXACJ): a 5,000-event chat keeps only a window of
 * its history in browser memory. Scrolling to the top and back, a thumb drag, jump to
 * the first message, Copy and live replies all work, while the resident events and the
 * rendered event nodes stay under the budget and loading a page does not move the view.
 *
 * The long history is written straight into the hub's SQLite file (WAL allows a second
 * process). Prints the in-memory event count and JS heap at the tail and after the round
 * trip; set SYRE_SHOTS_DIR to save screenshots.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workdir: string;
  tmpDir: string;
}

/** CHAT_MAX_RESIDENT in chat-window.ts, plus one live page of slack. */
const BUDGET = 600 + 100;
const TURNS = 1667; // 3 events each: 5,001 events

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function signIn(page: Page, env: E2EEnv): Promise<void> {
  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
  await expect(page.locator('[data-testid="chat-view"]')).toBeVisible();
}

async function api<T>(page: Page, method: string, p: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, p, body }) => {
      const res = await fetch(p, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, p, body },
  ) as Promise<T>;
}

async function shot(page: Page, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name) });
}

function hubTime(d: Date): string {
  return d.toISOString().replace(/\.(\d{3})Z$/, '.$1000000Z');
}

/** Writes TURNS finished turns (prompt, reply of varying length, turn end) into the chat. */
function seedHistory(env: E2EEnv, chatId: string): number {
  const db = new DatabaseSync(path.join(env.tmpDir, 'syre.db'));
  db.exec('PRAGMA busy_timeout = 5000');
  const insert = db.prepare(
    'INSERT INTO chat_events (chat_id, seq, turn_id, kind, json, created_at) VALUES (?, ?, ?, ?, ?, ?)',
  );
  const start = Date.now() - TURNS * 60_000;
  let seq = 0;
  db.exec('BEGIN');
  for (let t = 0; t < TURNS; t++) {
    const turn = `seed-${t}`;
    const at = new Date(start + t * 60_000);
    const iso = at.toISOString();
    const reply =
      `Answer ${t}. ` + 'The quick brown fox jumps over the lazy dog. '.repeat(1 + (t % 6) * 3);
    const rows: Array<[string, Record<string, unknown>]> = [
      ['user_message', { text: t === 0 ? 'The very first question' : `Question ${t}` }],
      ['message', { message_id: `seed-m${t}`, text: reply }],
      ['turn_end', { stop_reason: 'end_turn' }],
    ];
    for (const [kind, fields] of rows) {
      seq++;
      const json = JSON.stringify({
        chat_id: chatId,
        turn_id: turn,
        seq,
        kind,
        at: iso,
        ...fields,
      });
      insert.run(chatId, seq, turn, kind, json, hubTime(at));
    }
  }
  db.exec('COMMIT');
  db.close();
  return seq;
}

interface Probe {
  resident: number;
  before: number;
  after: number;
  nodes: number;
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

async function probe(transcript: Locator): Promise<Probe> {
  return transcript.evaluate((host) => {
    const s = host.querySelector('[role="log"]') as HTMLElement;
    return {
      resident: Number(host.getAttribute('data-resident-events')),
      before: Number(host.getAttribute('data-paged-before')),
      after: Number(host.getAttribute('data-paged-after')),
      nodes: host.querySelectorAll('[data-key]').length,
      scrollTop: s.scrollTop,
      scrollHeight: s.scrollHeight,
      clientHeight: s.clientHeight,
    };
  });
}

async function heapMB(page: Page): Promise<number> {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('HeapProfiler.collectGarbage');
  const { usedSize } = (await cdp.send('Runtime.getHeapUsage')) as { usedSize: number };
  await cdp.detach();
  return Math.round((usedSize / 1024 / 1024) * 10) / 10;
}

test.describe('Chat scrollback', () => {
  test.skip(({ isMobile }) => isMobile, 'desktop scroll surface');
  test.setTimeout(120_000);

  test('a 5,000-event chat pages its history in and out and stays under its budget', async ({
    page,
    context,
  }) => {
    const env = loadEnv();
    await context.grantPermissions(['clipboard-read', 'clipboard-write']);
    await signIn(page, env);

    const created = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', {
      title: 'Long history',
      backend: 'agent',
      worker_id: env.workerId,
      agent: 'mock',
      cwd: env.workdir,
    });
    const id = created.id;
    const total = seedHistory(env, id);
    const span = await api<{ history: { total: number }; events: unknown[]; offset: number }>(
      page,
      'GET',
      `/api/chats/${id}/events?before_seq=0&limit=10`,
    );
    expect(span.history.total).toBe(total);
    expect(span.offset).toBe(total - 10);

    // An agent chat on a machine opens as its own Work tab.
    await page.goto(`${env.baseURL}/work/${created.sid}`);
    const chat = page.locator('[data-testid="session-tab"]');
    await expect(chat).toBeVisible();
    const transcript = chat.locator('[data-testid="chat-transcript"]');
    const scroller = transcript.locator('[role="log"]');
    await expect(
      chat.getByTestId('user-bubble').filter({ hasText: `Question ${TURNS - 1}` }),
    ).toBeVisible();

    const atTail = await probe(transcript);
    expect(atTail.after).toBe(0);
    expect(atTail.before).toBeGreaterThan(total - BUDGET);
    expect(atTail.resident).toBeLessThanOrEqual(BUDGET);
    // The scrollbar spans the whole history, not just the loaded window.
    expect(atTail.scrollHeight).toBeGreaterThan(atTail.clientHeight * 50);
    const heapTail = await heapMB(page);

    // The reader scrolls up with the wheel: the transcript lets go of the live tail (a
    // scroll no person made, like setting scrollTop, keeps it pinned there).
    await scroller.hover();
    await page.mouse.wheel(0, -800);
    await expect
      .poll(() => scroller.evaluate((s) => s.scrollHeight - s.scrollTop - s.clientHeight))
      .toBeGreaterThan(400);

    // A page loading above the viewport does not move what the user is reading.
    const anchor = await scroller.evaluate((s) => {
      const content = s.querySelector<HTMLElement>('[data-transcript-content]')!;
      const top = content.getBoundingClientRect().top - s.getBoundingClientRect().top + s.scrollTop;
      s.scrollTop = top + 900; // within the prefetch distance of the loaded top
      const first = Array.from(content.querySelectorAll<HTMLElement>('[data-key]')).find(
        (e) => e.getBoundingClientRect().bottom > s.getBoundingClientRect().top,
      )!;
      return { key: first.dataset['key']!, y: first.getBoundingClientRect().top };
    });
    await expect.poll(async () => (await probe(transcript)).before).toBeLessThan(atTail.before);
    const moved = await scroller.evaluate((s, key) => {
      const el = s.querySelector<HTMLElement>(`[data-key="${CSS.escape(key)}"]`);
      return el ? el.getBoundingClientRect().top : null;
    }, anchor.key);
    expect(moved).not.toBeNull();
    expect(Math.abs((moved ?? 0) - anchor.y)).toBeLessThanOrEqual(2);

    // Scroll to the top like a reader would, a screen and a half at a time.
    let max = { resident: 0, nodes: 0 };
    for (let i = 0; i < 2000; i++) {
      const p = await probe(transcript);
      max = { resident: Math.max(max.resident, p.resident), nodes: Math.max(max.nodes, p.nodes) };
      if (p.before === 0 && p.scrollTop === 0) break;
      await scroller.evaluate((s) => s.scrollBy(0, -s.clientHeight * 1.5));
      await page.waitForTimeout(20);
    }
    await expect(chat.getByTestId('user-bubble').first()).toHaveText('The very first question');
    await expect(
      chat.getByTestId('user-bubble').filter({ hasText: 'The very first question' }),
    ).toBeInViewport();
    const atTop = await probe(transcript);
    expect(atTop.before).toBe(0);
    expect(atTop.after).toBeGreaterThan(total - BUDGET);
    expect(max.resident).toBeLessThanOrEqual(BUDGET);
    expect(max.nodes).toBeLessThanOrEqual(BUDGET);
    await shot(page, 'scrollback-top.png');

    // A thumb drag to the middle fetches that range directly; something is on screen.
    await scroller.evaluate((s) => (s.scrollTop = s.scrollHeight / 2));
    await expect
      .poll(async () => {
        const p = await probe(transcript);
        return p.before > total / 4 && p.before < (total * 3) / 4;
      })
      .toBe(true);
    // No blank screen: some loaded event is in the viewport.
    await expect
      .poll(() =>
        scroller.evaluate((s) => {
          const r = s.getBoundingClientRect();
          return Array.from(s.querySelectorAll('[data-key]')).some((e) => {
            const b = e.getBoundingClientRect();
            return b.bottom > r.top && b.top < r.bottom;
          });
        }),
      )
      .toBe(true);
    expect((await probe(transcript)).resident).toBeLessThanOrEqual(BUDGET);

    // Back down to the live tail.
    await chat.getByTestId('jump-latest').click();
    await expect(
      chat.getByTestId('user-bubble').filter({ hasText: `Question ${TURNS - 1}` }),
    ).toBeInViewport();
    const back = await probe(transcript);
    expect(back.after).toBe(0);
    expect(back.resident).toBeLessThanOrEqual(BUDGET);
    const heapBack = await heapMB(page);

    // Find in chat searches the whole 5,001-event history (SYR-FHWRV): finding a turn
    // near the start from the tail pages it in, scrolls it into view, highlights it, and
    // stays under the chat budget.
    await scroller.focus();
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+f' : 'Control+f');
    const findInput = transcript.getByTestId('chat-find-input');
    await expect(findInput).toBeVisible();
    await findInput.fill('Answer 3.');
    await findInput.press('Enter');
    await expect(transcript.getByTestId('chat-find-count')).toHaveText('1/1');
    const earlyHit = transcript.locator('[data-find-hit="true"]');
    await expect(earlyHit).toContainText('Answer 3.');
    await expect(earlyHit).toBeInViewport();
    const afterFindEarly = await probe(transcript);
    expect(afterFindEarly.before).toBe(0);
    expect(afterFindEarly.resident).toBeLessThanOrEqual(BUDGET);

    // Multi-match search across the whole conversation steps with Enter and Shift+Enter.
    // "Question 10" matches 10, 100..109, 1000..1099 = 111 turns.
    await findInput.fill('Question 10');
    await findInput.press('Enter');
    await expect(transcript.getByTestId('chat-find-count')).toHaveText('1/111');
    await expect(transcript.locator('[data-find-hit="true"]')).toContainText('Question 1099');
    await findInput.press('Enter');
    await expect(transcript.getByTestId('chat-find-count')).toHaveText('2/111');
    await expect(transcript.locator('[data-find-hit="true"]')).toContainText('Question 1098');
    await findInput.press('Shift+Enter');
    await expect(transcript.getByTestId('chat-find-count')).toHaveText('1/111');
    await expect(transcript.locator('[data-find-hit="true"]')).toContainText('Question 1099');
    expect((await probe(transcript)).resident).toBeLessThanOrEqual(BUDGET);
    await findInput.press('Escape');
    await expect(transcript.getByTestId('chat-find-bar')).toBeHidden();
    await expect(transcript.locator('[data-find-hit="true"]')).toHaveCount(0);

    // Back to the tail before testing Jump to the first message.
    await chat.getByTestId('jump-latest').click();
    await expect(
      chat.getByTestId('user-bubble').filter({ hasText: `Question ${TURNS - 1}` }),
    ).toBeInViewport();

    // Jump to the first message from the tail.
    await transcript.getByTestId('jump-start').click();
    await expect(
      chat.getByTestId('user-bubble').filter({ hasText: 'The very first question' }),
    ).toBeInViewport();
    expect((await probe(transcript)).before).toBe(0);

    // Whole-conversation Copy is gone; Save streams the Markdown on the hub without
    // loading events into the browser, shows a toast with the path, and opens it in Monaco.
    await expect(transcript.getByTestId('copy-conversation')).toHaveCount(0);
    const beforeSave = await probe(transcript);
    await transcript.getByTestId('save-session').click();
    const toast = page.getByTestId('session-saved-toast');
    await expect(toast).toBeVisible();
    await expect(toast.getByTestId('toast-title')).toHaveText('Session saved');
    const savedPath = (await toast.getByTestId('toast-open-file').innerText()).trim();
    expect(savedPath).toMatch(/\.md$/);
    const savedMd = fs.readFileSync(savedPath, 'utf8');
    expect(savedMd).toContain('## You\n\nThe very first question');
    expect(savedMd).toContain(`## You\n\nQuestion ${TURNS - 1}`);
    expect(savedMd.split('## You\n').length - 1).toBe(TURNS);
    // Browser memory stayed unchanged across Save.
    expect((await probe(transcript)).resident).toBe(beforeSave.resident);
    // Clicking the toast path opens the saved file in the Monaco viewer.
    await toast.getByTestId('toast-open-file').click();
    await expect(page.getByTestId('file-viewer-title')).toBeVisible();
    await page.getByTestId('file-viewer-close').click();
    // Re-saving overwrites the same file and reports "(updated)".
    await transcript.getByTestId('save-session').click();
    await expect(toast.getByTestId('toast-title')).toHaveText('Session saved (updated)');
    expect((await toast.getByTestId('toast-open-file').innerText()).trim()).toBe(savedPath);
    await toast.getByTestId('toast-dismiss').click();

    // Live replies still stream in at the bottom of a paged chat.
    await chat.getByTestId('jump-latest').click();
    await chat.getByTestId('composer-input').fill('One more after the long history');
    await chat.getByTestId('send-button').click();
    await expect(chat.getByTestId('user-bubble').last()).toHaveText(
      'One more after the long history',
    );
    await expect(chat.getByTestId('turn-end').last()).toBeAttached({ timeout: 20_000 });
    await expect(chat.getByTestId('assistant-message').last()).toBeInViewport();
    const live = await probe(transcript);
    expect(live.after).toBe(0);
    expect(live.resident).toBeLessThanOrEqual(BUDGET);
    await shot(page, 'scrollback-live.png');

    const report = {
      events: total,
      residentAtTail: atTail.resident,
      maxResident: max.resident,
      maxEventNodes: max.nodes,
      heapAtTailMB: heapTail,
      heapAfterRoundTripMB: heapBack,
    };
    console.log(`scrollback: ${JSON.stringify(report)}`);
    test.info().annotations.push({ type: 'scrollback', description: JSON.stringify(report) });
  });
});
