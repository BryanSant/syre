import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { expect, Page, test } from '@playwright/test';
import { E2E_STATE_FILE } from './global-setup';

/**
 * Files from the chat (SYR-X0SMK), end to end against the suite's hub and syred: the mock
 * agent's "mock_edit_file" turn writes a file longer than the card's input cap into the
 * chat's folder (a git repo in the e2e workspace), then edits it. The cards show the path
 * from the repo (SYR-AGZBX); the Write opens whole in Monaco from the hub's full input and
 * snapshot (SYR-3K9GB, SYR-YKPXR); the Edit opens as a whole-file diff (SYR-QXT2B,
 * SYR-4BX4X); the current version comes from the machine; the viewer docks as a Command tab
 * that survives a reload (SYR-48ZVG).
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workdir: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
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

test.use({ serviceWorkers: 'block' });

test.skip(({ isMobile }) => isMobile, 'the file viewer is a desktop Work view');

test('a written and edited file opens in the viewer, as a diff, as it is now, and docked', async ({ page }) => {
  test.setTimeout(90_000);
  const env = loadEnv();
  const repo = path.join(env.workdir, 'fileviewer-repo');
  fs.rmSync(repo, { recursive: true, force: true });
  fs.mkdirSync(repo, { recursive: true });
  execFileSync('git', ['init', '-q', repo]);

  await page.goto(env.baseURL);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();

  const chat = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', {
    title: 'File viewer check',
    agent: 'mock',
    cwd: repo,
  });
  await page.goto(`${env.baseURL}/work/${chat.sid}`);
  const reply = page.locator('[data-testid="session-tab"]').getByTestId('composer-input');
  await reply.fill('mock_edit_file please');
  await reply.press('Enter');

  // A completed tool card in the session's tab (the orchestrator's hidden view may show the
  // same chat), by its title's verb.
  const card = (verb: string) =>
    page
      .locator('[data-testid="session-tab"] [data-testid="tool-call-card"]')
      .filter({ has: page.locator('[data-tool-status="completed"]') })
      .filter({ has: page.getByTestId('tool-title').filter({ hasText: new RegExp(`^${verb}\\b`) }) });
  const write = card('Write');
  const edit = card('Edit');
  // The turn's tool calls fold into its work trace once it ends.
  await page.locator('[data-testid="session-tab"]').getByRole('button', { name: 'Work trace', exact: true }).click({ timeout: 20_000 });
  await expect(write).toHaveCount(1, { timeout: 20_000 });
  await expect(edit).toHaveCount(1, { timeout: 20_000 });
  const file = path.join(repo, 'mock-notes', 'plan.go');
  expect(fs.readFileSync(file, 'utf8')).toContain('step 60: halfway there');

  // The header shows the path from the repo; hover gives the absolute path.
  const headerPath = write.getByTestId('tool-title').getByTestId('path-text');
  // In the machine's own form (the machine is this one): backslashes on Windows.
  await expect(headerPath).toHaveText(path.join('fileviewer-repo', 'mock-notes', 'plan.go'));
  await expect(headerPath).toHaveAttribute('title', file);

  // The Write opens whole: the hub holds the full input and the snapshot after it.
  await write.locator('button[aria-expanded]').click();
  await write.getByTestId('tool-open-file').click();
  const modal = page.getByTestId('file-viewer-modal');
  await expect(modal.getByTestId('file-viewer-bar')).toContainText('As written');
  await expect(modal.getByTestId('file-viewer-note')).toHaveCount(0);
  await expect(modal.locator('[data-testid="shiki-code-view"]')).toContainText('package notes', { timeout: 20_000 });
  await modal.locator('[data-testid="shiki-code-view"]').click();
  await page.keyboard.press(process.platform === 'darwin' ? 'Meta+ArrowDown' : 'Control+End');
  await expect(modal.locator('[data-testid="shiki-code-view"]')).toContainText('step 120: keep going');
  // The dialog title is the file name; its tooltip is the absolute path (SYR-0FSFF).
  const title = modal.getByTestId('file-viewer-title');
  await expect(title).toHaveText('plan.go');
  await title.hover();
  await expect(page.getByRole('tooltip')).toHaveText(file);
  await page.mouse.move(0, 0);
  await expect(page.getByRole('tooltip')).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(modal).toHaveCount(0);

  // The Edit opens as the change in the whole file (both sides snapshotted).
  await edit.locator('button[aria-expanded]').click();
  await edit.getByTestId('tool-open-file').click();
  await expect(modal.getByTestId('file-viewer-bar')).toContainText('The change, in the whole file');
  await expect(modal.locator('[data-testid="shiki-diff-view"]')).toBeVisible({ timeout: 20_000 });
  await expect(modal.locator('[data-testid="shiki-diff-view"]')).toContainText('halfway there');
  await page.screenshot({ path: test.info().outputPath('edit-diff.png') });

  // The file as it is now, read from the machine.
  fs.appendFileSync(file, '// appended after the edit\n');
  await modal.getByTestId('file-viewer-version').click();
  await expect(modal.getByTestId('file-viewer-bar')).toContainText('Current version');
  await expect(modal.locator('[data-testid="shiki-code-view"]')).toContainText('package notes');
  await modal.locator('[data-testid="shiki-code-view"]').click();
  await page.keyboard.press(process.platform === 'darwin' ? 'Meta+ArrowDown' : 'Control+End');
  await expect(modal.locator('[data-testid="shiki-code-view"]')).toContainText('appended after the edit');
  await modal.getByTestId('file-viewer-version').click();

  // Docked: a Command tab named for the file, kept across a reload, closable.
  await modal.getByTestId('file-viewer-dock').click();
  await expect(modal).toHaveCount(0);
  await expect(page).toHaveURL(/\/work\?file=/);
  const tabs = page.getByTestId('work-tabs');
  const fileTab = tabs.locator('[data-tab^="file-"] [role="tab"]');
  await expect(fileTab).toHaveAttribute('aria-selected', 'true');
  await expect(fileTab).toHaveText('plan.go');
  await fileTab.hover();
  await expect(page.getByRole('tooltip')).toHaveText(file);
  await expect(page.getByTestId('file-viewer-tab').locator('[data-testid="shiki-diff-view"]')).toBeVisible({ timeout: 20_000 });
  await page.reload();
  await expect(page.getByTestId('file-viewer-tab').locator('[data-testid="shiki-diff-view"]')).toContainText('halfway there', { timeout: 20_000 });

  // Opening the same call again selects the docked tab instead of a dialog.
  await tabs.locator(`[data-tab="${chat.sid}"] [role="tab"]`).click();
  await page.locator('[data-testid="session-tab"]').getByRole('button', { name: 'Work trace', exact: true }).click();
  const editAgain = card('Edit');
  await editAgain.locator('button[aria-expanded]').click();
  await editAgain.getByTestId('tool-open-file').click();
  await expect(page).toHaveURL(/\/work\?file=/);
  await expect(modal).toHaveCount(0);

  await page.locator('[data-testid^="close-tab-file-"]').click();
  await expect(fileTab).toHaveCount(0);
});

test('README previews render linked media, charts, and other file types', async ({ page }) => {
  test.setTimeout(90_000);
  const env = loadEnv();
  const repo = fs.mkdtempSync(path.join(env.workdir, 'file-previews-'));
  execFileSync('git', ['init', '-q', repo]);
  fs.writeFileSync(
    path.join(repo, 'README.md'),
    [
      '# Media guide',
      '',
      '| Format | Preview |',
      '| --- | --- |',
      '| SVG | Image |',
      '',
      '![Local icon](assets/icon.svg)',
      '',
      '[Open image](assets/icon.svg) · [Open archive](archive.zip) · [Open graph](graph.dot) · [Open guide](guide.adoc) · [Open chart](chart.mmd)',
      '',
      '~~~go',
      'package example',
      '~~~',
      '',
      '~~~mermaid',
      'pie',
      '  "Ready" : 2',
      '  "Queued" : 1',
      '~~~',
      '',
      '~~~dot',
      'digraph { Start -> Finish }',
      '~~~',
      '',
      '~~~dot',
      'digraph {',
      '~~~',
      '',
      '~~~unknown',
      'Readable fallback',
      '~~~',
    ].join('\n'),
  );
  fs.mkdirSync(path.join(repo, 'assets'));
  fs.writeFileSync(
    path.join(repo, 'assets', 'icon.svg'),
    '<svg xmlns="http://www.w3.org/2000/svg" width="160" height="100"><rect width="160" height="100" fill="blue"/></svg>',
  );
  const archive = Buffer.alloc(1_100_000, 0xab);
  archive.set([0x50, 0x4b, 3, 4]);
  fs.writeFileSync(path.join(repo, 'archive.zip'), archive);
  fs.writeFileSync(path.join(repo, 'graph.dot'), 'digraph { A -> B }');
  fs.writeFileSync(path.join(repo, 'chart.mmd'), 'flowchart LR\n  A --> B');
  fs.writeFileSync(
    path.join(repo, 'guide.adoc'),
    '= AsciiDoc guide\n\nimage::assets/icon.svg[AsciiDoc icon]\n',
  );

  await page.goto(env.baseURL);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();

  const chat = await api<{ id: string; sid: string }>(page, 'POST', '/api/chats', {
    title: 'File previews',
    agent: 'mock',
    cwd: repo,
  });
  await page.goto(`${env.baseURL}/work/${chat.sid}`);
  const reply = page.locator('[data-testid="session-tab"]').getByTestId('composer-input');
  await reply.fill('Read the media guide');
  await reply.press('Enter');
  // The turn's tool calls fold into its work trace once it ends.
  await page.locator('[data-testid="session-tab"]').getByRole('button', { name: 'Work trace', exact: true }).click({ timeout: 20_000 });
  const read = page
    .locator('[data-testid="session-tab"] [data-testid="tool-call-card"]')
    .filter({
      has: page.locator('[data-tool-status="completed"]'),
    })
    .filter({ hasText: 'README.md' });
  await read.locator('button[aria-expanded]').click();
  const modal = page.getByTestId('file-viewer-modal');
  const document = modal.locator('[data-testid="document-preview"]');
  const openReadme = async () => {
    await read.getByTestId('tool-open-file').click();
    await expect(document.getByRole('heading', { name: 'Syre' })).toBeVisible();
    await modal.getByRole('button', { name: 'Open current version' }).click();
    await expect(document.getByRole('heading', { name: 'Media guide' })).toBeVisible();
  };
  const imageLoaded = async (name: string) => {
    await expect
      .poll(() =>
        modal
          .getByRole('img', { name })
          .evaluate((element: HTMLImageElement) => element.naturalWidth),
      )
      .toBeGreaterThan(0);
  };

  await openReadme();
  await imageLoaded('Local icon');
  await imageLoaded('Mermaid diagram or chart');
  await imageLoaded('Graphviz diagram');
  await expect(document.locator('pre code[data-lang="go"] span[style*="color"]').first()).toHaveText('package');
  await expect(document.getByRole('table')).toContainText('SVG');
  await expect(document).toContainText('This diagram could not be rendered.');
  await expect(document).toContainText('Readable fallback');
  await modal.getByRole('button', { name: 'Source', exact: true }).click();
  await expect(modal.getByTestId('file-viewer-file')).toBeVisible();
  await modal.getByRole('button', { name: 'Preview', exact: true }).click();

  await document.getByRole('link', { name: 'Open image' }).click();
  await imageLoaded('icon.svg');
  await modal.getByRole('button', { name: 'Zoom in' }).click();
  await expect(modal.getByRole('img', { name: 'icon.svg' })).toHaveCSS('width', '200px');
  await modal.getByRole('button', { name: 'Actual size' }).click();
  await expect(modal.getByRole('img', { name: 'icon.svg' })).toHaveCSS('width', '160px');
  await expect(modal.getByRole('button', { name: 'Source', exact: true })).toHaveCount(0);
  await page.keyboard.press('Escape');

  await openReadme();
  await document.getByRole('link', { name: 'Open archive' }).click();
  await expect(modal.getByRole('table')).toContainText('application/zip');
  const downloadPromise = page.waitForEvent('download');
  await modal.getByRole('link', { name: 'Download' }).click();
  const download = await downloadPromise;
  expect(download.suggestedFilename()).toBe('archive.zip');
  expect(fs.readFileSync(await download.path())).toEqual(archive);
  await page.keyboard.press('Escape');

  for (const [link, image] of [
    ['Open graph', 'Graphviz diagram'],
    ['Open chart', 'Mermaid diagram or chart'],
    ['Open guide', 'AsciiDoc icon'],
  ]) {
    await openReadme();
    await document.getByRole('link', { name: link }).click();
    await imageLoaded(image);
    await expect(modal.getByRole('button', { name: 'Preview', exact: true })).toHaveAttribute(
      'aria-pressed',
      'true',
    );
    await page.keyboard.press('Escape');
  }
});
