import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import type { Page } from '@playwright/test';
import { SIGNED_OUT, expect, test } from './fixtures';

/**
 * The hub serves the app with a strict Content-Security-Policy (internal/controller/embed.go):
 * the app shell, the file viewer (shiki, mermaid, Graphviz, AsciiDoc), a terminal (xterm)
 * and a toast all run under it without one violation, and the shell carries the policy
 * and the other security headers.
 */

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

test.use({ serviceWorkers: 'block' });

test.describe('signed out', () => {
  test.use({ storageState: SIGNED_OUT });

  test('the app shell carries the Content-Security-Policy and the security headers', async ({ page }) => {
    await recordViolations(page);
    const res = await page.goto('/work');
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
});

test('the signed-in views run with no CSP violation', async ({ page }) => {
  await recordViolations(page);
  await page.goto('/');
  await expect(page.locator('#root')).not.toBeEmpty();
  expect(await violations(page)).toEqual([]);
  // Each view in its own document load, so each one's violations are its own.
  for (const view of ['work', 'plan', 'ship', 'fleet', 'subscriptions', 'observe']) {
    await page.goto(`/${view}`);
    await expect(page.locator('#root')).not.toBeEmpty();
    // Kept on purpose: this proves nothing is reported, so it gives the view's lazy chunks
    // a window to load and render (a violation is reported as it happens).
    await page.waitForTimeout(500);
    expect(await violations(page), view).toEqual([]);
  }
});

// What each renderer shows is file-viewer.spec.ts's to check; this only drives each one
// (shiki, mermaid, Graphviz, AsciiDoc, a local image) and asserts the policy let it run.
test('the file viewer (shiki, mermaid, Graphviz, AsciiDoc) runs with no CSP violation', async ({ page, isMobile, env, api }) => {
  test.skip(isMobile, 'the file viewer is a desktop Work view');
  test.setTimeout(90_000);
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
  const chat = await api<{ id: string; sid: string }>('POST', '/api/chats', {
    title: 'CSP previews',
    agent: 'mock',
    cwd: repo,
  });
  await page.goto(`/work/${chat.sid}`);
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
  // shiki ran (it colors the Go block).
  await expect(document.locator('pre code[data-lang="go"] span[style*="color"]').first()).toBeVisible();
  await document.getByRole('link', { name: 'Open guide' }).click();
  await imageLoaded('AsciiDoc icon');
  expect(await violations(page)).toEqual([]);
});

test('a terminal (xterm) runs with no CSP violation', async ({ page, isMobile, env, api }) => {
  test.skip(isMobile, 'terminals are a desktop Work view');
  test.setTimeout(90_000);
  await recordViolations(page);
  await page.goto('/');
  const res = await api<{ task_id: string }>('POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'shell',
    session_kind: 'terminal',
    repo_path: env.workdir,
    prompt: '',
    mode: 'interactive',
  });
  try {
    const t = await api<{ task_sid: string }>('GET', `/api/tasks/${res.task_id}`);
    await page.goto(`/work/${t.task_sid}`);
    await expect(page.locator('.xterm-screen')).toBeVisible({ timeout: 20_000 });
    const vp = page.getByTestId('terminal-viewport');
    await api('POST', `/api/tasks/${res.task_id}/steer`, { input_text: 'echo csp-terminal-ok' });
    // The output reached the tab's xterm (its renderer draws on a canvas, not in the DOM).
    await expect
      .poll(async () => (await api<{ matches?: number[] }>('GET', `/api/tasks/${res.task_id}/scrollback?q=csp-terminal-ok`)).matches?.length ?? 0, {
        timeout: 20_000,
      })
      .toBeGreaterThanOrEqual(2);
    await expect.poll(async () => Number(await vp.getAttribute('data-buffer-lines')), { timeout: 15_000 }).toBeGreaterThan(1);
    expect(await violations(page)).toEqual([]);
  } finally {
    await api('POST', `/api/tasks/${res.task_id}/steer`, { input_text: 'exit' }).catch(() => undefined);
  }
});
