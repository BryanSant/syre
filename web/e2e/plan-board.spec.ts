import type { Locator, Page } from '@playwright/test';
import { test, expect } from './fixtures';

/**
 * Work board on issues: an epic and two issues, B blocked by A, then A marked done
 * from the detail panel so B is no longer blocked.
 */

async function createIssue(page: Page, opts: { kind: string; title: string; parent?: string; blocker?: string; repo?: boolean }): Promise<void> {
  await page.getByTestId('new-issue').click();
  const dialog = page.getByTestId('new-issue-dialog');
  await expect(dialog).toBeVisible();
  await expect(dialog.getByTestId('nt-project').locator('option').first()).toBeAttached();
  await dialog.getByTestId('nt-kind').selectOption(opts.kind);
  if (opts.parent) {
    const parent = dialog.getByTestId('nt-parent');
    const option = parent.locator('option', { hasText: opts.parent });
    await expect(option).toBeAttached();
    await parent.selectOption((await option.getAttribute('value')) ?? '');
  }
  await dialog.getByTestId('nt-title').fill(opts.title);
  if (opts.repo) {
    const repo = dialog.getByTestId('nt-repos').locator('input').first();
    await expect(repo).toBeVisible();
    await repo.check();
  }
  if (opts.blocker) {
    await dialog.getByTestId('nt-blockers').locator('label', { hasText: opts.blocker }).locator('input').check();
  }
  await dialog.getByTestId('nt-submit').click();
  await expect(dialog).toBeHidden();
}

test.skip(({ isMobile }) => isMobile, 'the board is a desktop view');

test('Work board: an issue blocked by another stays dimmed until that blocker is done', async ({ page, api }) => {
  await page.goto('/plan');
  const stamp = Date.now().toString(36);
  const epicTitle = `Checkout ${stamp}`;
  const titleA = `Schema ${stamp}`;
  const titleB = `Store ${stamp}`;

  // Binding a repo before the issue is ready keeps it off the decomposition
  // pulse, so the shared orchestrator is free for the rest of the suite.
  const projects = await api<{ projects: Array<{ id: string; is_default?: boolean }> }>('GET', '/api/projects');
  const project = projects.projects.find((p) => p.is_default) ?? projects.projects[0];
  await api('POST', `/api/projects/${project.id}/repos`, {
    name: `board-${stamp}`,
    remote_url: `https://example.invalid/board-${stamp}.git`,
    default_branch: 'main',
  });

  await createIssue(page, { kind: 'epic', title: epicTitle });
  await createIssue(page, { kind: 'feature', title: titleA, parent: epicTitle, repo: true });
  await createIssue(page, { kind: 'feature', title: titleB, parent: epicTitle, blocker: titleA, repo: true });

  const board = page.getByTestId('work-board');
  const cardA = board.locator('[data-card]').filter({ hasText: titleA });
  const cardB = board.locator('[data-card]').filter({ hasText: titleB });
  await expect(cardA).toBeVisible();
  await expect(cardB).toBeVisible();
  const sidA = await cardA.getAttribute('data-card');
  expect(sidA).toBeTruthy();

  const columnOf = (card: Locator) => card.evaluate((el) => el.closest('[data-cell]')?.getAttribute('data-cell') ?? '');
  await expect.poll(() => columnOf(cardB)).toBe('queued');
  await expect(cardB).toHaveAttribute('data-blocked', 'true');
  await expect(cardB).toHaveClass(/sy-work-card-blocked/);
  // An issue is named by its reference: the ID shown uppercase, then its slug.
  const a = await api<{ issue: { slug: string } }>('GET', `/api/issues/${sidA}`);
  await expect(cardB.getByTestId('blocker-chip')).toHaveText(`blocked by ${sidA!.toUpperCase()}-${a.issue.slug}`);

  await cardA.click();
  const panel = page.locator('aside[aria-label="Review"]').getByTestId('issue-panel');
  await expect(panel).toBeVisible();
  await expect(panel).toHaveAttribute('data-issue', sidA!);
  await panel.getByTestId('issue-status').selectOption('done');
  await panel.getByTestId('issue-move').click();

  await expect.poll(() => columnOf(cardA)).toBe('done');
  await expect(cardB).not.toHaveAttribute('data-blocked');
  await expect(cardB.getByTestId('blocker-chip')).toHaveCount(0);
  await expect.poll(() => columnOf(cardB)).toBe('queued');
});

test('an issue shows its external tracker ID, live, and either ID finds it (SYR-0Q9FS)', async ({ page, env, api }) => {
  await page.goto('/plan');
  const created = await api<{ id: string; sid: string; slug: string } | { issue: { id: string; sid: string; slug: string } }>('POST', '/api/issues', {
    kind: 'feature',
    title: 'Label by tracker ID',
    priority: 'P2',
    status: 'ready',
  });
  const issue = 'issue' in created ? created.issue : created;
  const card = page.locator(`[data-card="${issue.sid}"]`);
  // Its reference: the ID shown uppercase, then the slug the hub derived from the title.
  expect(issue.slug).toBe('label-tracker-id');
  await expect(card.getByTestId('card-label')).toHaveText(`${issue.sid.toUpperCase()}-${issue.slug}`);

  // The tracker links it: the open board shows the tracker's ID without a reload.
  await api('POST', `/api/issues/${issue.id}/refs`, { tracker: 'ka', external_id: 'SYR-E2E01', url: 'https://example.com/SYR-E2E01' });
  await expect(card.getByTestId('card-label')).toHaveText(`SYR-E2E01-${issue.slug}`);
  // <sy-issue-id> carries the note on the ID it renders.
  await expect(card.getByTestId('card-label').locator('.sy-issue-id')).toHaveAttribute('title', `Syre ${issue.sid.toUpperCase()} · ka`);

  // /plan/<external ID> opens it, and the panel names it by the tracker's ID.
  await page.goto('/plan/SYR-E2E01');
  const panel = page.getByRole('complementary', { name: 'Review' }).getByTestId('issue-panel');
  await expect(panel).toHaveAttribute('data-issue', issue.sid);
  await expect(panel.getByTestId('issue-label')).toHaveText(`SYR-E2E01-${issue.slug}`);
  await expect(panel.getByTestId('issue-internal-id')).toContainText(issue.sid.toUpperCase());

  // Renamed in the tracker: the new ID replaces the old one.
  await api('DELETE', `/api/issues/${issue.id}/refs?tracker=ka&external_id=SYR-E2E01`);
  await api('POST', `/api/issues/${issue.id}/refs`, { tracker: 'ka', external_id: 'SYR-E2E02' });
  await expect(page.locator(`[data-card="${issue.sid}"]`).getByTestId('card-label')).toHaveText(`SYR-E2E02-${issue.slug}`);
});
