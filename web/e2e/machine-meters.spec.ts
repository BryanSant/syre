import fs from 'node:fs';
import path from 'node:path';
import { expect, Locator, Page, test } from '@playwright/test';
import { E2E_MACHINE_POLICY, E2E_STATE_FILE, setMachinePolicy } from './global-setup';

/**
 * The machine meters (cell meters): the Fleet header's pool meters with their legend, the
 * machine rows' compact meters, the card on hover (desktop) or tap (phone), machine
 * detail's meters and the policy editor's preview, which the hub computes for the draft
 * policy. The real machine's heartbeats feed them. Set SYRE_SHOTS_DIR to save screenshots
 * of each place in dark and light, at 1440 and 390 px.
 */

interface E2EEnv {
  baseURL: string;
  adminToken: string;
  workerId: string;
  workerSid: string;
}

function loadEnv(): E2EEnv {
  return JSON.parse(fs.readFileSync(E2E_STATE_FILE, 'utf8')) as E2EEnv;
}

const RESOURCES = ['cpu', 'memory', 'disk'] as const;
type Theme = 'dark' | 'light';

async function signIn(page: Page, env: E2EEnv, theme: Theme = 'dark'): Promise<void> {
  await page.addInitScript((t) => {
    if (!localStorage.getItem('syre.theme')) localStorage.setItem('syre.theme', t);
  }, theme);
  await page.goto(`${env.baseURL}/fleet`);
  await page.getByRole('button', { name: 'Use recovery key' }).click();
  await page.locator('#token').fill(env.adminToken);
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.locator('#token')).toBeHidden();
}

async function setTheme(page: Page, theme: Theme): Promise<void> {
  await page.evaluate((t) => localStorage.setItem('syre.theme', t), theme);
  await page.reload();
  await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
}

async function shot(target: Locator, name: string): Promise<void> {
  const dir = process.env['SYRE_SHOTS_DIR'];
  if (!dir) return;
  fs.mkdirSync(dir, { recursive: true });
  await target.screenshot({ path: path.join(dir, `${name}.png`) });
}

/** The box is wholly inside the viewport (nothing clipped). */
async function expectInViewport(page: Page, target: Locator): Promise<void> {
  const box = (await target.boundingBox())!;
  const vp = page.viewportSize()!;
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(vp.width + 0.5);
  expect(box.y + box.height).toBeLessThanOrEqual(vp.height + 0.5);
}

/** Every meter in root has its 20 cells, and the heartbeat's figures have arrived. */
async function expectMeters(root: Locator): Promise<void> {
  for (const r of RESOURCES) {
    const m = root.getByTestId(`meter-${r}`);
    await expect(m).toHaveAttribute('role', 'img');
    await expect(m.locator('.sy-meter-cell')).toHaveCount(20);
  }
  await expect(root.getByTestId('meter-memory')).not.toHaveAttribute('aria-label', /no data yet/, { timeout: 30_000 });
  await expect(root.getByTestId('meter-disk')).not.toHaveAttribute('aria-label', /no data yet/, { timeout: 30_000 });
}

/** The agents' share of CPU and memory has arrived (the first process sample). */
/**
 * Work shows the fleet's meters once, as the Work Queue panel's last section: pinned to
 * its foot (outside the list's scroll), with a card that opens upward; its Fleet header
 * carries the fleet's load circle. The tab bar has no meters, and the footer lists only
 * its machines (each one's meters are in its hover card), without the fleet's.
 */
async function expectQueueMeters(page: Page): Promise<void> {
  const section = page.getByTestId('queue-fleet-meters');
  await expectMeters(section);
  await expect(page.getByTestId('work-tabs').locator('.sy-meters')).toHaveCount(0);
  await expect(section.getByTestId('queue-fleet-link')).toContainText('Fleet');
  await expect(page.getByTestId('footer-fleet-capacity')).toHaveCount(0);
  await expect(page.getByTestId('footer-machine').first()).toBeVisible();
  await expect(page.getByTestId('queue').getByTestId('queue-fleet-meters')).toHaveCount(0);
  const panel = page.getByRole('complementary', { name: 'Work Queue' });
  const [s, p] = await Promise.all([section.boundingBox(), panel.boundingBox()]);
  expect(s && p && Math.abs(s.y + s.height - (p.y + p.height))).toBeLessThanOrEqual(1);
  const trigger = section.getByTestId('queue-meters');
  await trigger.click();
  const card = page.getByTestId('machine-meters-card');
  await expect(card).toContainText('Memory: ');
  await expectInViewport(page, card);
  await expect(page.getByRole('tooltip')).toHaveCount(0); // no hover card on top of it
  const [c, t] = await Promise.all([card.boundingBox(), trigger.boundingBox()]);
  expect(c && t && c.y + c.height).toBeLessThanOrEqual((t?.y ?? 0) + 1); // it opens upward
  await page.keyboard.press('Escape');
  await expect(card).toHaveCount(0); // its close animation is over too
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  await page.mouse.move(700, 300);
  await expect(page.getByRole('tooltip')).toHaveCount(0);
  await expect(page.getByText(/Room for new work/).and(page.locator(':not(.sy-sr-only)'))).toHaveCount(0); // faded out, not fading
  await expect(section.getByTestId('queue-fleet-link')).toBeVisible();
}

async function waitForSplit(root: Locator): Promise<void> {
  await expect(root.getByTestId('meter-cpu')).toHaveAttribute('aria-label', /^CPU: agents /, { timeout: 30_000 });
  await expect(root.getByTestId('meter-memory')).toHaveAttribute('aria-label', /^Memory: agents /);
}

test.use({ serviceWorkers: 'block' });

test('the Fleet header and machine rows show cell meters with a legend and a card', async ({ page, isMobile }) => {
  test.setTimeout(90_000);
  const env = loadEnv();
  // Fleet updates about the suite machine, to check its row outlives them.
  let machineUpdates = 0;
  page.on('websocket', (ws) => {
    ws.on('framereceived', (f) => {
      if (typeof f.payload === 'string' && f.payload.includes('"fleet.update"') && f.payload.includes(env.workerId)) {
        machineUpdates++;
      }
    });
  });
  await signIn(page, env);
  const header = page.getByTestId('fleet-capacity');
  const pool = header.getByTestId('fleet-meters');
  await expectMeters(pool);
  // The suite machine admits by its limits: the disk floor is its only rule, so only the
  // disk meter has an admission limit.
  await expect(pool.getByTestId('meter-disk-limit')).toBeVisible();
  await expect(pool.getByTestId('meter-cpu-limit')).toHaveCount(0);
  await expect(pool.getByTestId('meter-memory-room')).toHaveText(/free for work$/);
  const legend = header.getByTestId('meter-legend');
  await expect(legend).toBeVisible();
  for (const part of ['Syre agents', 'Other programs', 'Free', 'Held back for you', 'New work starts only left of this line']) {
    await expect(legend).toContainText(part);
  }
  await expectInViewport(page, legend);

  const row = page.locator(`[data-machine="${env.workerSid}"]`);
  const compact = row.getByTestId('machine-meters');
  await expect(compact).toBeVisible();
  await expect(compact).toContainText(/CPU\s*\d+%/);
  await expect(compact).toContainText(/Mem\s*\d+%/);
  await expect(compact).toContainText(/Disk\s*\d+%/);

  // The row is the same element after the machine reports again: an open meter card
  // or hover is not torn down by each update.
  await row.evaluate((el) => Object.assign(el, { syreMark: true }));
  const seen = machineUpdates;
  await expect.poll(() => machineUpdates, { timeout: 45_000 }).toBeGreaterThan(seen);
  expect(await row.evaluate((el) => (el as HTMLElement & { syreMark?: boolean }).syreMark === true)).toBe(true);

  // The short card for one resource: hover on desktop, tap on a phone; never cut off.
  if (isMobile) {
    await pool.getByTestId('meter-memory-trigger').tap();
    const card = page.getByTestId('meter-memory-card');
    await expect(card).toBeVisible();
    await expect(card).toContainText(/^Memory: .* Room for new work: /);
    await expectInViewport(page, card);
    await page.keyboard.press('Escape');
    await expect(card).toBeHidden();
    await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  } else {
    await pool.getByTestId('meter-memory-trigger').hover();
    const tip = page.getByRole('tooltip');
    await expect(tip).toContainText(/^Memory: .* Room for new work: /);
    await expectInViewport(page, tip);
    await page.mouse.move(0, 0);
    await expect(tip).toBeHidden();
  }

  const prefix = isMobile ? 'phone' : 'desktop';
  for (const theme of ['dark', 'light'] as const) {
    if (theme === 'light') {
      await setTheme(page, 'light');
      await expectMeters(page.getByTestId('fleet-meters'));
    }
    await waitForSplit(page.getByTestId('fleet-meters'));
    await shot(page.getByTestId('fleet-capacity'), `${prefix}-${theme}-fleet-header`);
    await shot(page.locator(`[data-machine="${env.workerSid}"]`), `${prefix}-${theme}-machine-row`);
    if (!isMobile) {
      await shot(page.getByTestId('fleet-strip'), `${prefix}-${theme}-footer`);
      await page.getByRole('navigation', { name: 'Views' }).locator('[data-view="work"]').click();
      await expectQueueMeters(page);
      await shot(page.getByTestId('queue-fleet-meters'), `${prefix}-${theme}-work-queue`);
      await shot(page.getByRole('complementary', { name: 'Work Queue' }), `${prefix}-${theme}-work-queue-panel`);
      await page.getByRole('navigation', { name: 'Views' }).locator('[data-view="fleet"]').click();
    }
  }
});

test("machine detail and the policy preview draw the gate's limits", async ({ page, isMobile }) => {
  test.skip(isMobile, 'machine details is a desktop dialog (shot at 390 px below)');
  test.setTimeout(120_000);
  const env = loadEnv();
  // The measured admission (the default): RAM and load hold bands, so CPU and memory
  // have limits, and the Syre Share holds memory back.
  await setMachinePolicy(env.baseURL, env.adminToken, env.workerId, {});
  try {
    await signIn(page, env);
    const openDetail = async () => {
      await page.locator(`[data-machine="${env.workerSid}"]`).getByTestId(`machine-details-${env.workerSid}`).click();
      const modal = page.getByTestId('machine-detail-modal');
      await expect(modal).toBeVisible();
      return modal;
    };
    let modal = await openDetail();
    const detail = modal.getByTestId('machine-detail-meters');
    await expectMeters(detail);
    await expect(detail.getByTestId('meter-cpu-limit')).toBeVisible({ timeout: 30_000 });
    await expect(detail.getByTestId('meter-memory-limit')).toBeVisible();
    await expect(detail.getByTestId('meter-legend')).toBeVisible();
    // syred's first walk of Syre's own files (30 s after it starts) splits the disk too.
    await expect(detail.getByTestId('meter-disk')).toHaveAttribute('aria-label', /^Disk: agents /, { timeout: 60_000 });

    const section = modal.getByTestId('machine-policy-section');
    await section.locator('summary').filter({ hasText: 'Policy: limits, quiet hours, allowed work' }).click();
    const editor = section.getByTestId('machine-policy');
    const preview = editor.getByTestId('policy-meters-preview');
    await expectMeters(preview);
    const heldAt100 = await preview.getByTestId('meter-memory').getAttribute('aria-label');
    // A lighter share holds more memory back, as the hub computes it for the draft.
    await editor.getByTestId('policy-share-preset-light').click();
    await expect(preview.getByTestId('meter-memory')).not.toHaveAttribute('aria-label', heldAt100!, { timeout: 10_000 });
    const tick = await preview.getByTestId('meter-memory').getAttribute('data-limit');
    const live = await detail.getByTestId('meter-memory').getAttribute('data-limit');
    expect(Number(tick)).toBeLessThan(Number(live));

    for (const width of [1440, 390] as const) {
      await page.setViewportSize({ width, height: width === 390 ? 844 : 900 });
      for (const theme of ['dark', 'light'] as const) {
        if (theme === 'light' || width === 390) {
          await setTheme(page, theme);
          modal = await openDetail();
          await section.locator('summary').filter({ hasText: 'Policy: limits, quiet hours, allowed work' }).click();
          await editor.getByTestId('policy-share-preset-light').click();
          await expectMeters(modal.getByTestId('machine-detail-meters'));
        }
        const prefix = width === 390 ? 'phone' : 'desktop';
        await waitForSplit(modal.getByTestId('machine-detail-meters'));
        await modal.getByTestId('machine-detail-meters').scrollIntoViewIfNeeded();
        await shot(modal.getByTestId('machine-resources'), `${prefix}-${theme}-machine-detail`);
        await preview.scrollIntoViewIfNeeded();
        await shot(editor.getByTestId('policy-share-section'), `${prefix}-${theme}-policy-editor`);
      }
    }
  } finally {
    await setMachinePolicy(env.baseURL, env.adminToken, env.workerId, E2E_MACHINE_POLICY);
  }
});
