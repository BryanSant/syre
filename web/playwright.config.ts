import fs from 'node:fs';
import { defineConfig } from '@playwright/test';

const localChrome =
  !process.env['CI'] && fs.existsSync('/Applications/Google Chrome.app/Contents/MacOS/Google Chrome')
    ? { channel: 'chrome' as const }
    : {};

export default defineConfig({
  testDir: './e2e',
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
  projects: [
    {
      name: 'desktop',
      use: {
        browserName: 'chromium',
        viewport: { width: 1440, height: 900 },
      },
      testMatch: /(syre|autopilot|subscription-chat|human-control|questions|activity|modes|modes-first-run|shells|device-auth|machine-join|retention|shell-policy|fleet-layout|forges|deep-links|work-board|machine-resources|terminal-state|observed-transcript|machines-dialog|work-context|desktop-app|desktop-reload|context-menu|scrollback|terminal-scrollback|background-jobs|file-viewer|editor-settings|updates)\.spec\.ts/,
    },
    {
      name: 'mobile',
      use: {
        browserName: 'chromium',
        viewport: { width: 390, height: 844 },
        isMobile: true,
        hasTouch: true,
      },
      testMatch: /(syre|subscription-chat|questions|modes|modes-first-run|deep-links|work-context|work-context-phone)\.spec\.ts/,
    },
  ],
});
