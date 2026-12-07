import { expect, test } from '@playwright/test';
import { api, loadEnv, runIssue, signIn } from './changes-fixture';

/**
 * Agent Blame (D5, docs/design/provenance.md), end to end: an issue's work is approved
 * and lands (direct delivery into the bare origin); the hub records the merge and its
 * hunks; in the changes drawer the Blame toggle labels the file's lines with the issue,
 * the agent and the turn (the snapshot's lines match the merge by fingerprint: shown as
 * probable), the label's detail shows the review comment on the line's change, and it
 * jumps to the chat at that turn.
 */

test.use({ serviceWorkers: 'block' });
test.skip(({ isMobile }) => isMobile, 'the jump to the chat turn lands in the desktop transcript');

test('Blame labels a file’s lines with the work that wrote them and jumps to the turn', async ({ page }) => {
  test.setTimeout(240_000);
  const env = loadEnv();
  await signIn(page, env, '/work');
  const run = await runIssue(page, env, { name: 'blame', body: 'mock_write notes.md turn one written by the agent' });
  const diff = await api<{ repos: { to: string; repo_id: string }[] }>(page, 'GET', `/api/tasks/${run.task.id}/review/diff?scope=merge_base`);
  const to = diff.repos[0].to;

  // A reviewer's comment on the line, resolved: it lands with the merge.
  const comment = await api<{ id: string }>(page, 'POST', `/api/tasks/${run.task.id}/review/comments`, {
    repo: 'api',
    path: 'notes.md',
    side: 'new',
    line_start: 1,
    line_end: 1,
    commit: to,
    to,
    body: 'Say who wrote this line.',
  });
  await api(page, 'PATCH', `/api/review-comments/${comment.id}`, { status: 'resolved' });

  // Approve: direct delivery lands the work; the merge is recorded on the hub.
  const decided = await api<{ review?: { delivery_status?: string } }>(page, 'POST', `/api/tasks/${run.task.id}/review`, {
    decision: 'approved',
    note: '',
  });
  expect(decided.review?.delivery_status).toBe('delivered');
  await expect
    .poll(
      async () => {
        const b = await api<{ ranges: { confidence: string }[] }>(
          page,
          'GET',
          `/api/provenance/repos/${run.repo.id}/blame-file?path=notes.md&commit=${to}`,
        ).catch(() => ({ ranges: [] }));
        return b.ranges.some((r) => r.confidence !== 'none');
      },
      { timeout: 90_000, message: 'the merge recorded with its hunks' },
    )
    .toBe(true);

  // The chat's changes, Blame on.
  await page.goto(`${env.baseURL}/work/${run.chat.sid}`);
  await page.locator('[data-testid="session-tab"]').getByTestId('session-changes').click();
  const drawer = page.getByTestId('changes-drawer');
  await drawer.locator('[data-testid="changes-file"][data-path="notes.md"] [data-rail-file]').click();
  const pane = drawer.getByTestId('changes-file-pane');
  await expect(pane.getByTestId('shiki-diff-view')).toContainText('turn one written by the agent');
  await expect(pane.getByTestId('blame-cell')).toHaveCount(0);
  await drawer.getByTestId('changes-blame').click();
  const cell = pane.getByTestId('blame-cell').first();
  await expect(cell).toBeVisible({ timeout: 20_000 });
  // The snapshot's line matches the landed merge by its fingerprint: probable, drawn so.
  await expect(cell).toHaveAttribute('data-confidence', 'fingerprint');
  const label = pane.getByTestId('blame-label').first();
  await expect(label).toContainText(run.issue.sid.toUpperCase());
  await expect(label).toContainText('turn 1');

  // The detail: confidence in words, then the jump to the chat at that turn.
  await label.click();
  const detail = page.getByTestId('blame-detail');
  await expect(detail.getByTestId('blame-confidence')).toHaveText('probable');
  // The review comment on the line's change came along with the merge.
  const said = detail.getByTestId('blame-comment');
  await expect(said).toHaveCount(1);
  await expect(said).toContainText('Say who wrote this line.');
  await expect(said).toContainText('resolved');
  await expect(said).toHaveAttribute('data-anchor', 'hunk');
  await expect(detail.getByTestId('blame-open-issue')).toBeVisible();
  await detail.getByTestId('blame-open-turn').click();
  await expect(page).toHaveURL(new RegExp(`/work/${run.chat.sid}\\?turn=`), { timeout: 10_000 });
  const turnId = new URL(page.url()).searchParams.get('turn')!;
  await expect(page.locator(`[data-testid="session-tab"] [data-testid="turn"][data-turn-id="${turnId}"]`)).toBeVisible();
});
