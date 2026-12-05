import fs from 'node:fs';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * Infinite terminal scrollback (SYR-HXACJ), against the suite's hub and syred: a shell
 * prints 100,000 lines, the tab's xterm holds only its budget of them, and the older
 * ones page in from the worker: jump to start shows line 1, the wheel scrolls back from
 * xterm into history, and search finds a line long gone from xterm.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workdir: string;
}

const LINES = 100_000;
/** TERMINAL_SCROLLBACK_BUDGET plus a generous screen. */
const BUFFER_BUDGET = 2000 + 200;

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

async function api<T>(page: Page, method: string, path: string, body?: unknown): Promise<T> {
  return page.evaluate(
    async ({ method, path, body }) => {
      const res = await fetch(path, {
        method,
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${await res.text()}`);
      return res.json();
    },
    { method, path, body },
  ) as Promise<T>;
}

/** The JS heap in use after a full GC, in MB (Chromium only). */
async function heapMB(page: Page): Promise<number> {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('HeapProfiler.enable');
  await cdp.send('HeapProfiler.collectGarbage');
  const u = (await cdp.send('Runtime.getHeapUsage')) as { usedSize: number; backingStorageSize?: number; embedderHeapUsedSize?: number };
  await cdp.detach();
  return (u.usedSize + (u.backingStorageSize ?? 0) + (u.embedderHeapUsedSize ?? 0)) / 1048576;
}

/** The shell command that prints 1..n, one per line, then SEQ-DONE (a Windows terminal runs PowerShell). */
function printLines(n: number): string {
  return process.platform === 'win32' ? `1..${n} | ForEach-Object { $_ }; echo SEQ-DONE` : `seq 1 ${n}; echo SEQ-DONE`;
}

test.skip(({ isMobile }) => isMobile, 'terminals are a desktop Work view');

test('a 100k-line terminal keeps a bounded window and pages the rest in', async ({ page }) => {
  test.setTimeout(180_000);
  await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
  const env = loadEnv();
  await page.goto(`${env.baseURL}/work`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();

  const res = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'shell',
    session_kind: 'terminal',
    repo_path: env.workdir,
    prompt: '',
    mode: 'interactive',
  });
  const t = await api<{ task_sid: string }>(page, 'GET', `/api/tasks/${res.task_id}`);
  try {
    await expect
      .poll(async () => (await api<{ activity?: Array<{ task_id?: string; state: string }> }>(page, 'GET', '/api/fleet')).activity?.find((a) => a.task_id === res.task_id)?.state, { timeout: 20_000 })
      .toBe('done');
    await page.goto(`${env.baseURL}/work/${t.task_sid}`);
    const vp = page.getByTestId('terminal-viewport');
    await expect(vp).toBeVisible();
    await expect(page.getByTestId('terminal-scrollbar')).toBeVisible({ timeout: 15_000 });
    const heapBefore = await heapMB(page);

    await api(page, 'POST', `/api/tasks/${res.task_id}/steer`, { input_text: printLines(LINES) });
    // The output streams in live; the worker has all of it, xterm only its budget.
    // (The worker's own search: the command line and its last output line both match.)
    await expect
      .poll(async () => (await api<{ matches?: number[] }>(page, 'GET', `/api/tasks/${res.task_id}/scrollback?q=SEQ-DONE`)).matches?.length ?? 0, {
        timeout: 90_000,
      })
      .toBeGreaterThanOrEqual(2);
    await expect
      .poll(async () => Number(await vp.getAttribute('data-history-lines')), { timeout: 15_000 })
      .toBeGreaterThan(LINES - BUFFER_BUDGET);
    const bufferLines = Number(await vp.getAttribute('data-buffer-lines'));
    const total = Number(await vp.getAttribute('data-total-lines'));
    const heapAfter = await heapMB(page);
    console.log(
      `scrollback: xterm buffer ${bufferLines} lines of ${total}; JS heap ${heapBefore.toFixed(1)} MB before, ${heapAfter.toFixed(1)} MB after ${LINES} lines`,
    );
    expect(bufferLines).toBeLessThanOrEqual(BUFFER_BUDGET);
    expect(total).toBeGreaterThan(LINES);

    // The scrollbar's thumb is sized by the whole history: a sliver at the bottom.
    const rail = await page.getByTestId('terminal-scrollbar').boundingBox();
    const thumb = await page.getByTestId('terminal-scroll-thumb').boundingBox();
    expect(rail && thumb).toBeTruthy();
    expect(thumb!.height).toBeLessThan(rail!.height / 10);
    expect(thumb!.y + thumb!.height).toBeGreaterThan(rail!.y + rail!.height - 4);

    // Jump to start: the first retained line, paged in from the worker. On Unix that is the
    // output's 1; a Windows terminal's stream starts with ConPTY repainting the screen at the
    // tab's size (a cursor home and an erased row per screen line), so its 1 comes a screen
    // or so further down.
    await vp.hover();
    await page.getByTestId('term-jump-start').click();
    const history = page.getByTestId('terminal-history');
    await expect(history).toBeVisible();
    await expect(history.locator('.sy-hrow').first()).toHaveAttribute('data-line', '0', { timeout: 10_000 });
    const thumbTop = await page.getByTestId('terminal-scroll-thumb').boundingBox();
    expect(thumbTop!.y).toBeLessThanOrEqual(rail!.y + 1);
    const one = history.locator('.sy-hrow').filter({ hasText: /^1$/ });
    await history.focus();
    for (let i = 0; i < 20; i++) {
      await expect(history.locator('.sy-hrow-loading')).toHaveCount(0, { timeout: 10_000 });
      if ((await one.count()) > 0) break;
      await page.keyboard.press('PageDown');
    }
    await expect(one).toHaveCount(1, { timeout: 10_000 });

    // Back to live, then scroll back with the wheel from xterm's top into history.
    await page.getByTestId('term-to-live').click();
    await expect(history).toBeHidden();
    // xterm's own scrollback first (Shift+PageUp pages it), to its top row…
    await page.locator('.xterm-screen').click();
    // The seam is where xterm's buffer starts. It is read each time: lining up history by
    // text (after jump to start) may still move it, by a screen where the stream starts
    // with ConPTY's repaint (rows it rewrote in place count as lines but never scrolled).
    const seamNow = async () => Number(await vp.getAttribute('data-history-lines'));
    for (let i = 0; i < 100 && Number(await vp.getAttribute('data-pos')) > (await seamNow()); i++) {
      await page.keyboard.press('Shift+PageUp');
    }
    const seam = await seamNow();
    expect(Number(await vp.getAttribute('data-pos'))).toBe(seam);
    expect(await vp.getAttribute('data-mode')).toBe('live');
    // …then the wheel carries on past it into the paged-in history.
    await page.locator('.xterm-screen').hover();
    await page.mouse.wheel(0, -120);
    await expect(vp).toHaveAttribute('data-mode', 'history');
    for (let i = 0; i < 10; i++) await page.mouse.wheel(0, -400);
    await expect(history.locator('.sy-hrow-loading')).toHaveCount(0, { timeout: 10_000 });
    const firstShown = Number(await history.locator('.sy-hrow').first().innerText());
    expect(firstShown).toBeGreaterThan(0);
    expect(firstShown).toBeLessThan(seam);
    // Rows run on in order, so nothing jumped or went missing.
    const shown = (await history.locator('.sy-hrow[data-line]:not([data-line="-1"])').allInnerTexts()).map(Number);
    shown.forEach((n, i) => expect(n).toBe(firstShown + i));

    // Search the whole history: a line long gone from xterm is found and shown.
    await page.keyboard.press(process.platform === 'darwin' ? 'Meta+f' : 'Control+Shift+F');
    await page.getByTestId('term-find-input').fill('4242');
    await page.getByTestId('term-find-input').press('Enter');
    // 20 of 1..100,000 contain "4242" (4242, 14242, 24242, 34242, 42420-42429, …).
    await expect(page.getByTestId('term-find-count')).toHaveText(/^\d+\/20$/);
    await expect(history.locator('.sy-hrow-hit')).toContainText('4242');
    // Enter steps to the next match, still found in paged-out history.
    const hitBefore = await history.locator('.sy-hrow-hit').innerText();
    await page.getByTestId('term-find-input').press('Enter');
    await expect(history.locator('.sy-hrow-hit')).not.toHaveText(hitBefore);
    await expect(history.locator('.sy-hrow-hit')).toContainText('4242');

    // Copy all is replaced by Save: writes the whole retained scrollback (ANSI stripped)
    // as .txt on the hub, shows a toast with the path, and opens it in the Monaco viewer.
    await expect(page.getByTestId('term-copy-all')).toHaveCount(0);
    await page.getByTestId('term-save').click();
    const toast = page.getByTestId('session-saved-toast');
    await expect(toast).toBeVisible({ timeout: 30_000 });
    await expect(toast.getByTestId('toast-title')).toHaveText('Session saved');
    const savedPath = (await toast.getByTestId('toast-open-file').innerText()).trim();
    expect(savedPath).toMatch(/\.txt$/);
    const savedLines = fs.readFileSync(savedPath, 'utf8').split('\n');
    expect(savedLines.some((l) => l.includes('SEQ-DONE'))).toBe(true);
    const nums = savedLines.filter((l) => /^\d+$/.test(l)).map(Number);
    console.log(`scrollback: save gave ${savedLines.length} lines, ${(savedLines.join('\n').length / 1048576).toFixed(2)} MB`);
    if (process.platform === 'win32') {
      // ConPTY repaints the screen when it redraws (a resize, for one), and the save is the
      // stream as written: every number is there in order, with a repainted screen of them
      // repeated here and there.
      let next = 1;
      for (const n of nums) if (n === next) next++;
      expect(next).toBe(LINES + 1);
    } else {
      expect(nums.length).toBe(LINES);
      nums.forEach((n, i) => {
        if (n !== i + 1) throw new Error(`saved line ${i} is ${n}, want ${i + 1}`);
      });
    }
    await toast.getByTestId('toast-open-file').click();
    await expect(page.getByTestId('file-viewer-title')).toBeVisible();
    await page.getByTestId('file-viewer-close').click();

    // Memory stays within budget after paging around.
    expect(Number(await vp.getAttribute('data-buffer-lines'))).toBeLessThanOrEqual(BUFFER_BUDGET);
    expect(Number(await vp.getAttribute('data-cached-lines'))).toBeLessThanOrEqual(8 * 256);
  } finally {
    await api(page, 'POST', `/api/tasks/${res.task_id}/steer`, { input_text: 'exit' }).catch(() => undefined);
  }
});
