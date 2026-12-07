import { expect, test } from '@playwright/test';
import { api, loadEnv, runIssue, signIn } from './changes-fixture';

/**
 * Turn snapshots in the transcript (D1, docs/design/snapshots.md), end to end against the
 * suite's hub and syred: the mock agent's turn writes two files in the issue's Syre
 * checkout; the turn's badge shows its change and opens its diff from the hub's shadow
 * repo; "Fork from here" starts a new chat on a machine at the end of that turn.
 */

test.use({ serviceWorkers: 'block' });
test.skip(({ isMobile }) => isMobile, 'the transcript with its turn badges is the desktop Work view');

test('a turn’s badge opens its diff, and Fork from here starts a chat at that turn', async ({ page }) => {
  test.setTimeout(180_000);
  const env = loadEnv();
  await signIn(page, env, '/work');
  const run = await runIssue(page, env, {
    name: 'turns',
    body: 'mock_write notes.md turn one',
    acceptance: ['mock_write keep.txt keep'],
  });

  await page.goto(`${env.baseURL}/work/${run.chat.sid}`);
  const tab = page.locator('[data-testid="session-tab"]');
  const badge = tab.getByTestId('turn-change-badge').first();
  await expect(badge).toContainText('2 files', { timeout: 30_000 });
  await expect(badge).toContainText('+2');

  // View turn diff: the drawer lists the turn's files and shows a file from the hub.
  await badge.click();
  const drawer = page.getByTestId('changes-drawer');
  await expect(drawer.getByTestId('changes-title')).toHaveText('Turn 1');
  const files = drawer.getByTestId('changes-file');
  await expect(files).toHaveCount(2);
  await drawer.locator('[data-testid="changes-file"][data-path="notes.md"] [data-rail-file]').click();
  const pane = drawer.getByTestId('changes-file-pane');
  await expect(pane).toHaveAttribute('data-path', 'notes.md');
  await expect(pane.getByTestId('shiki-diff-view')).toContainText('turn one');
  await expect(pane.locator('[data-op="add"]')).toHaveCount(1);
  // The same range as the whole change: one turn, so the same files.
  await drawer.getByTestId('changes-scope-merge_base').click();
  await expect(files).toHaveCount(2);
  await drawer.getByTestId('changes-close').click();
  await expect(drawer).toHaveCount(0);

  // The turn's menu: Revert lists the files (and is cancelled); Fork picks a machine.
  await tab.getByTestId('turn-actions').first().click();
  await page.getByTestId('turn-revert').click();
  const revert = page.getByTestId('revert-dialog');
  await expect(revert.getByTestId('revert-files')).toContainText('notes.md');
  await expect(revert.getByTestId('revert-files')).toContainText('keep.txt');
  await revert.getByRole('button', { name: 'Cancel' }).click();
  await expect(revert).toHaveCount(0);

  await tab.getByTestId('turn-actions').first().click();
  await page.getByTestId('turn-fork').click();
  const fork = page.getByTestId('fork-dialog');
  await expect(fork.getByTestId('fork-machine')).toContainText(env.workerName);
  await fork.getByTestId('fork-submit').click();
  await expect(fork).toHaveCount(0, { timeout: 60_000 });

  // The new chat opens, says where it came from, and its checkout is the turn's end.
  await expect(page).not.toHaveURL(new RegExp(`/work/${run.chat.sid}$`), { timeout: 20_000 });
  const forkSid = new URL(page.url()).pathname.split('/').pop()!;
  await expect(page.locator('[data-testid="session-tab"]').getByTestId('transcript-forked-from')).toContainText('turn 1', { timeout: 20_000 });
  const view = await api<{ fork?: { from_chat_id: string; from_seq: number } }>(page, 'GET', `/api/chats/${forkSid}/snapshots`);
  expect(view.fork).toMatchObject({ from_chat_id: run.chat.id, from_seq: 1 });
});
