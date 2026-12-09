import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * The hub serves the app with a strict Content-Security-Policy (internal/controller/embed.go):
 * the app shell, the file viewer (shiki, mermaid, Graphviz, AsciiDoc), a terminal (xterm)
 * and a toast all run under it without one violation, and the shell carries the policy
 * and the other security headers.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workdir: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

interface Violation {
  directive: string;
  blocked: string;
  source: string;
  sample: string;
}

declare global {
  interface Window {
    __cspViolations?: Violation[];
  }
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

/** Records every CSP violation of each document the page loads, from before its first script. */
async function recordViolations(page: Page): Promise<void> {
  await page.addInitScript(() => {
    window.__cspViolations = [];
    document.addEventListener('securitypolicyviolation', (e) => {
      window.__cspViolations!.push({
        directive: e.effectiveDirective,
        blocked: e.blockedURI,
        source: `${e.sourceFile}:${e.lineNumber}`,
        sample: e.sample,
      });
    });
  });
}

async function violations(page: Page): Promise<Violation[]> {
  return page.evaluate(() => window.__cspViolations ?? []);
}

async function signIn(page: Page, env: E2EEnv): Promise<void> {
  await page.goto(env.baseURL);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

test.use({ serviceWorkers: 'block' });

test('the app shell carries the Content-Security-Policy and the security headers', async ({ page }) => {
  const env = loadEnv();
  await recordViolations(page);
  const res = await page.goto(`${env.baseURL}/work`);
  expect(res?.status()).toBe(200);
  const headers = res!.headers();
  const csp = headers['content-security-policy'] ?? '';
  expect(csp).toContain("default-src 'self'");
  expect(csp).toMatch(/script-src 'self'(;| 'wasm-unsafe-eval';)/);
  expect(csp).toContain("frame-ancestors 'none'");
  expect(csp).toContain("object-src 'none'");
  expect(headers['x-content-type-options']).toBe('nosniff');
  expect(headers['referrer-policy']).toBe('same-origin');
  // The theme is applied before the app's bundle runs (theme-init.js, not an inline script).
  await expect(page.locator('html')).toHaveAttribute('data-theme', /^(dark|light)$/);
  await expect(page.getByRole('button', { name: 'Use recovery key' })).toBeVisible();
  expect(await violations(page)).toEqual([]);
});

test('the signed-in views run with no CSP violation', async ({ page }) => {
  const env = loadEnv();
  await recordViolations(page);
  await signIn(page, env);
  expect(await violations(page)).toEqual([]);
  // Each view in its own document load, so each one's violations are its own.
  for (const view of ['work', 'plan', 'ship', 'fleet', 'subscriptions', 'observe']) {
    await page.goto(`${env.baseURL}/${view}`);
    await expect(page.locator('#root')).not.toBeEmpty();
    // Its lazy chunks load and render (a violation is reported as it happens).
    await page.waitForTimeout(500);
    expect(await violations(page), view).toEqual([]);
  }
});

test('the file viewer (shiki, mermaid, Graphviz, AsciiDoc) runs with no CSP violation', async ({ page, isMobile }) => {
  test.skip(isMobile, 'the file viewer is a desktop Work view');
  test.setTimeout(90_000);
  const env = loadEnv();
  const repo = fs.mkdtempSync(path.join(env.workdir, 'csp-previews-'));
  execFileSync('git', ['init', '-q', repo]);
  fs.writeFileSync(
    path.join(repo, 'README.md'),
    [
      '# Media guide',
      '',
      '![Local icon](assets/icon.svg)',
      '',
      '[Open guide](guide.adoc)',
      '',
      '~~~go',
      'package example',
      '~~~',
      '',
      '~~~mermaid',
      'flowchart LR',
      '  A --> B',
      '~~~',
      '',
      '~~~dot',
      'digraph { Start -> Finish }',
      '~~~',
    ].join('\n'),
  );
  fs.mkdirSync(path.join(repo, 'assets'));
  fs.writeFileSync(
    path.join(repo, 'assets', 'icon.svg'),
    '<svg xmlns="http://www.w3.org/2000/svg" width="160" height="100"><rect width="160" height="100" fill="blue"/></svg>',
  );
  fs.writeFileSync(path.join(repo, 'guide.adoc'), '= AsciiDoc guide\n\nimage::assets/icon.svg[AsciiDoc icon]\n');

  await recordViolations(page);
  await signIn(page, env);
  const chat = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', {
    title: 'CSP previews',
    agent: 'mock',
    cwd: repo,
  });
  await page.goto(`${env.baseURL}/work/${chat.sid}`);
  const reply = page.locator('[data-testid="session-tab"]').getByTestId('composer-input');
  await reply.fill('Read the media guide');
  await reply.press('Enter');
  await page.locator('[data-testid="session-tab"]').getByRole('button', { name: 'Work trace', exact: true }).click({ timeout: 20_000 });
  const read = page
    .locator('[data-testid="session-tab"] [data-testid="tool-call-card"]')
    .filter({ has: page.locator('[data-tool-status="completed"]') })
    .filter({ hasText: 'README.md' });
  await read.locator('button[aria-expanded]').click();
  await read.getByTestId('tool-open-file').click();
  const modal = page.getByTestId('file-viewer-modal');
  const document = modal.locator('[data-testid="document-preview"]');
  await expect(document.getByRole('heading', { name: 'Syre' })).toBeVisible();
  await modal.getByRole('button', { name: 'Open current version' }).click();
  await expect(document.getByRole('heading', { name: 'Media guide' })).toBeVisible();
  const imageLoaded = async (name: string) => {
    await expect
      .poll(() => modal.getByRole('img', { name }).evaluate((element: HTMLImageElement) => element.naturalWidth), {
        message: `${name} loads (CSP violations: ${JSON.stringify(await violations(page))})`,
      })
      .toBeGreaterThan(0);
  };
  await imageLoaded('Local icon');
  await imageLoaded('Mermaid diagram or chart');
  await imageLoaded('Graphviz diagram');
  // shiki colored the Go block.
  await expect(document.locator('pre code[data-lang="go"] span[style*="color"]').first()).toHaveText('package');
  // The source view is shiki's code view.
  await modal.getByRole('button', { name: 'Source', exact: true }).click();
  await expect(modal.locator('[data-testid="shiki-code-view"]')).toContainText('Media guide', { timeout: 20_000 });
  await modal.getByRole('button', { name: 'Preview', exact: true }).click();
  await document.getByRole('link', { name: 'Open guide' }).click();
  await imageLoaded('AsciiDoc icon');
  expect(await violations(page)).toEqual([]);
});

test('a terminal (xterm) runs with no CSP violation', async ({ page, isMobile }) => {
  test.skip(isMobile, 'terminals are a desktop Work view');
  test.setTimeout(90_000);
  const env = loadEnv();
  await recordViolations(page);
  await signIn(page, env);
  const res = await api<{ task_id: string }>(page, 'POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'shell',
    session_kind: 'terminal',
    repo_path: env.workdir,
    prompt: '',
    mode: 'interactive',
  });
  try {
    const t = await api<{ task_sid: string }>(page, 'GET', `/api/tasks/${res.task_id}`);
    await page.goto(`${env.baseURL}/work/${t.task_sid}`);
    await expect(page.locator('.xterm-screen')).toBeVisible({ timeout: 20_000 });
    const vp = page.getByTestId('terminal-viewport');
    await api(page, 'POST', `/api/tasks/${res.task_id}/steer`, { input_text: 'echo csp-terminal-ok' });
    // The output reached the tab's xterm (its renderer draws on a canvas, not in the DOM).
    await expect
      .poll(async () => (await api<{ matches?: number[] }>(page, 'GET', `/api/tasks/${res.task_id}/scrollback?q=csp-terminal-ok`)).matches?.length ?? 0, {
        timeout: 20_000,
      })
      .toBeGreaterThanOrEqual(2);
    await expect.poll(async () => Number(await vp.getAttribute('data-buffer-lines')), { timeout: 15_000 }).toBeGreaterThan(1);
    expect(await violations(page)).toEqual([]);
  } finally {
    await api(page, 'POST', `/api/tasks/${res.task_id}/steer`, { input_text: 'exit' }).catch(() => undefined);
  }
});
