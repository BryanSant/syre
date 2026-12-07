import fs from 'node:fs';
import path from 'node:path';
import { defineConfig, type Project } from '@playwright/test';

const localChrome =
  !process.env['CI'] && fs.existsSync('/Applications/Google Chrome.app/Contents/MacOS/Google Chrome')
    ? { channel: 'chrome' as const }
    : {};

const testDir = path.join(import.meta.dirname, 'e2e');

/**
 * Every project runs every spec file: no per-project allow-list that can drift from the
 * file names. A spec that only makes sense at one width says so itself, with
 * `test.skip(({ isMobile }) => isMobile, '<why>')` (or `!isMobile`).
 */
const SPEC = /\.spec\.ts$/;

const projects: Project[] = [
  {
    name: 'desktop',
    testMatch: SPEC,
    use: {
      browserName: 'chromium',
      viewport: { width: 1440, height: 900 },
    },
  },
  {
    name: 'mobile',
    testMatch: SPEC,
    use: {
      browserName: 'chromium',
      viewport: { width: 390, height: 844 },
      isMobile: true,
      hasTouch: true,
    },
  },
];

/** Fails the run when a test file under e2e/ would be run by no project. */
function assertEverySpecRuns(): void {
  const matches = (pattern: Project['testMatch'] | Project['testIgnore'], file: string): boolean => {
    if (pattern === undefined) return false;
    const list = Array.isArray(pattern) ? pattern : [pattern];
    return list.some((p) => {
      if (p instanceof RegExp) return p.test(file);
      throw new Error(`playwright.config.ts: use a RegExp for testMatch/testIgnore, got ${String(p)}`);
    });
  };
  const files = (fs.readdirSync(testDir, { recursive: true }) as string[])
    .map((f) => f.split(path.sep).join('/'))
    .filter((f) => /\.(spec|test)\.[cm]?[jt]sx?$/.test(f));
  const orphans = files.filter(
    (f) => !projects.some((p) => matches(p.testMatch, f) && !matches(p.testIgnore, f)),
  );
  if (orphans.length > 0) {
    throw new Error(`playwright.config.ts: no project runs ${orphans.join(', ')}`);
  }
}

assertEverySpecRuns();

export default defineConfig({
  testDir,
  timeout: 30_000,
  expect: {
    timeout: 10_000,
  },
  fullyParallel: false,
  workers: 1,
  retries: process.env['CI'] ? 1 : 0,
  reporter: [['list']],
  globalSetup: './e2e/global-setup.ts',
  use: {
    headless: true,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    ...localChrome,
  },
  projects,
});
