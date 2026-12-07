import fs from 'node:fs';
import path from 'node:path';
import { expect, type Locator, type Page, test } from '@playwright/test';
import { api, loadEnv, runIssue, signIn, type E2EEnv, type IssueRun } from './changes-fixture';

/**
 * The desktop test's issue, for the phone test: the mobile project runs after the desktop
 * one, whose usage-limit tests leave both mock subscriptions exhausted, so no new issue
 * run could start then (subscription-chat.spec.ts).
 */
const runFile = (env: E2EEnv) => path.join(env.tmpDir, 'review-drawer-run.json');

/**
 * The review drawer (D2, docs/design/review.md), end to end: an issue's work in review,
 * its diff from the hub's shadow repo with this person's seen files, an inline comment on
 * a line, Request changes (1) delivered as the next turn of the issue's chat, and that turn
 * making the file it changed unseen again (the comment on it outdated) while the file it
 * left alone stays seen. On a phone the drawer is a full-screen sheet with the files as a
 * list.
 */

test.use({ serviceWorkers: 'block' });

const file = (drawer: Locator, path: string) => drawer.locator(`[data-testid="changes-file"][data-path="${path}"]`);

async function openReviewOn(page: Page, env: E2EEnv, run: IssueRun, phone: boolean): Promise<Locator> {
  if (phone) {
    await page.goto(`${env.baseURL}/inbox/${run.chat.sid}`);
    await page.getByTestId('mobile-review-changes').click();
  } else {
    await page.goto(`${env.baseURL}/work/${run.chat.sid}`);
    await page.locator('[data-testid="session-tab"]').getByTestId('session-review').click();
  }
  const drawer = page.getByTestId('review-drawer');
  await expect(drawer).toBeVisible();
  return drawer;
}

test('comment on a line, Request changes, and the next turn makes the changed file unseen', async ({ page, isMobile }) => {
  test.skip(isMobile, 'the phone test below covers the sheet; this one is the desktop drawer');
  test.setTimeout(240_000);
  const env = loadEnv();
  await signIn(page, env, '/work');
  const run = await runIssue(page, env, {
    name: 'review',
    body: 'mock_write notes.md turn one',
    acceptance: ['mock_write keep.txt keep'],
  });
  fs.writeFileSync(runFile(env), JSON.stringify(run));
  const drawer = await openReviewOn(page, env, run, false);
  await expect(drawer.getByTestId('changes-file')).toHaveCount(2);
  await expect(drawer.getByTestId('review-seen-progress')).toHaveText('0/2 seen');
  await expect(drawer.getByTestId('review-drawer-request-changes')).toHaveText('Request changes');
  await expect(drawer.getByTestId('review-delivery-preview')).toContainText('Approve');

  // Everything seen, then a comment on notes.md's line 1.
  await drawer.getByTestId('review-mark-all-seen').click();
  await expect(drawer.getByTestId('review-seen-progress')).toHaveText('2/2 seen');
  await file(drawer, 'notes.md').locator('[data-rail-file]').click();
  const pane = drawer.getByTestId('changes-file-pane');
  await expect(pane).toHaveAttribute('data-path', 'notes.md');
  await expect(pane.getByTestId('shiki-diff-view')).toContainText('turn one');
  const line = pane.locator('[data-testid="code-line-action"][data-side="new"][data-line="1"]');
  await line.hover();
  await line.click();
  await pane.getByTestId('comment-body').fill('Say turn two.\nmock_write notes.md turn two');
  await pane.getByTestId('comment-save').click();
  const thread = pane.getByTestId('review-comment');
  await expect(thread).toHaveCount(1);
  await expect(thread).toHaveAttribute('data-status', 'open');
  await expect(file(drawer, 'notes.md').getByTestId('changes-file-open-comments')).toHaveText('1');
  await expect(drawer.getByTestId('review-drawer-request-changes')).toHaveText('Request changes (1)');

  // Request changes (1): one turn of the issue's own chat.
  await drawer.getByTestId('review-drawer-request-changes').click();
  await drawer.getByTestId('review-send-changes').click();
  await expect(drawer.getByTestId('review-drawer-message')).toContainText('changes requested with 1 comments', { timeout: 30_000 });
  await expect(drawer.getByTestId('review-drawer-message')).toContainText('next turn');

  // Turn 2 rewrote notes.md: unseen again, its comment outdated; keep.txt stays seen.
  await expect
    .poll(async () => (await api<{ issue: { status: string } }>(page, 'GET', `/api/issues/${run.issue.id}`)).issue.status, { timeout: 90_000 })
    .toBe('review');
  await expect(file(drawer, 'notes.md')).toHaveAttribute('data-seen', 'false', { timeout: 60_000 });
  await expect(file(drawer, 'keep.txt')).toHaveAttribute('data-seen', 'true');
  await expect(drawer.getByTestId('review-seen-progress')).toHaveText('1/2 seen');
  await file(drawer, 'notes.md').locator('[data-rail-file]').click();
  await expect(pane.getByTestId('changes-changed-since-seen')).toBeVisible();
  await expect(pane.getByTestId('shiki-diff-view')).toContainText('turn two');
  await expect(pane.locator('[data-testid="review-comment"][data-status="outdated"]')).toHaveCount(1, { timeout: 30_000 });
  await expect(drawer.getByTestId('review-rounds')).toContainText('1 round');

  // Keyboard: Alt+Y marks the file seen.
  await pane.getByTestId('code-view-viewport').focus();
  await page.keyboard.press('Alt+KeyY');
  await expect(drawer.getByTestId('review-seen-progress')).toHaveText('2/2 seen');
});

test('on a phone the review is a full-screen sheet with the files as a list', async ({ page, isMobile }) => {
  test.skip(!isMobile, 'the phone layout');
  test.setTimeout(180_000);
  const env = loadEnv();
  await signIn(page, env, '/inbox');
  const run: IssueRun = fs.existsSync(runFile(env))
    ? (JSON.parse(fs.readFileSync(runFile(env), 'utf8')) as IssueRun)
    : await runIssue(page, env, { name: 'review-phone', body: 'mock_write notes.md turn one', acceptance: ['mock_write keep.txt keep'] });
  const drawer = await openReviewOn(page, env, run, true);
  const viewport = page.viewportSize()!;
  // The whole screen (a sheet, not a centred dialog), once its opening animation is done.
  await expect
    .poll(async () => {
      const box = await drawer.boundingBox();
      return !!box && box.x <= 1 && box.width >= viewport.width - 4 && box.height >= viewport.height * 0.95;
    })
    .toBe(true);
  await expect(drawer.getByTestId('changes-file')).toHaveCount(2);
  const notes = file(drawer, 'notes.md');
  const wasSeen = (await notes.getAttribute('data-seen')) === 'true';
  // A file opens over the list, with a way back.
  await notes.locator('[data-rail-file]').click();
  const pane = drawer.getByTestId('changes-file-pane');
  await expect(pane.getByTestId('shiki-diff-view')).toContainText(/turn (one|two)/);
  await expect(pane.getByTestId('shiki-diff-view')).toHaveAttribute('data-shiki-mode', 'diff-unified');
  await expect(drawer.getByTestId('changes-file-rail')).toHaveCount(0);
  await pane.getByTestId('changes-pane-seen').setChecked(!wasSeen);
  await pane.getByTestId('changes-back').click();
  await expect(drawer.getByTestId('changes-file-rail')).toBeVisible();
  await expect(notes).toHaveAttribute('data-seen', wasSeen ? 'false' : 'true');
  await expect(drawer.getByTestId('review-drawer-approve')).toBeVisible();
});
