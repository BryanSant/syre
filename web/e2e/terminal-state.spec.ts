import fs from 'node:fs';
import path from 'node:path';
import { type Api, type E2EEnv, test, expect } from './fixtures';

/**
 * A user terminal (SYR-4GBB5) is idle at its prompt and working only while a command
 * runs: the real syred's shell integration marks (or its process-table fallback) drive
 * the activity the hub reports for it, which Work reads when the terminal's tab closes
 * (a running command asks first). Terminals are utility tabs (SYR-82KQ8): no Fleet card
 * and no Queue line. On Windows the terminal's shell is PowerShell.
 */

test.skip(({ isMobile }) => isMobile, 'terminals are a desktop Work view');

const WINDOWS = process.platform === 'win32';

/** The hub's activity for a terminal: "done" at its prompt, "working" while a command runs. */
async function terminalActivity(api: Api, id: string): Promise<{ state?: string; label?: string }> {
  const fleet = await api<{ activity?: Array<{ task_id?: string; state: string; label?: string }> }>('GET', '/api/fleet');
  return fleet.activity?.find((a) => a.task_id === id) ?? {};
}

test('a terminal is idle at its prompt and working while a command runs', async ({ env, api }) => {
  test.setTimeout(90_000);
  const term = await openTerminal(api, env); // at its prompt
  try {
    // `sleep` is also PowerShell's alias of Start-Sleep.
    await api('POST', `/api/tasks/${term.id}/steer`, { input_text: 'sleep 4' });
    await expect
      .poll(() => terminalActivity(api, term.id), { timeout: 10_000 })
      .toMatchObject({ state: 'working', label: expect.stringContaining('sleep 4') });
    await expect.poll(async () => (await terminalActivity(api, term.id)).state, { timeout: 15_000 }).toBe('done');
  } finally {
    await api('POST', `/api/tasks/${term.id}/steer`, { input_text: 'exit' }).catch(() => undefined);
  }
});

function alive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

async function openTerminal(api: Api, env: E2EEnv): Promise<{ id: string; sid: string }> {
  const res = await api<{ task_id: string }>('POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'shell',
    session_kind: 'terminal',
    repo_path: env.workdir,
    prompt: '',
    mode: 'interactive',
  });
  const t = await api<{ task_sid: string }>('GET', `/api/tasks/${res.task_id}`);
  // Input sent before the shell draws its prompt is lost: wait until it is idle there.
  await expect
    .poll(async () => (await api<{ activity?: Array<{ task_id?: string; state: string }> }>('GET', '/api/fleet')).activity?.find((a) => a.task_id === res.task_id)?.state, { timeout: 20_000 })
    .toBe('done');
  return { id: res.task_id, sid: t.task_sid };
}

async function readPid(file: string): Promise<number> {
  await expect.poll(() => (fs.existsSync(file) ? fs.readFileSync(file, 'utf8').trim() : ''), { timeout: 10_000 }).not.toBe('');
  return Number(fs.readFileSync(file, 'utf8').trim());
}

async function taskStatus(api: Api, id: string): Promise<string> {
  return (await api<{ status: string }>('GET', `/api/tasks/${id}`)).status;
}

test('closing an idle terminal ends its shell; a running command asks first', async ({ page, env, api }) => {
  test.setTimeout(90_000);

  // Idle at its prompt: closing the tab ends the shell, no question asked.
  const idle = await openTerminal(api, env);
  const shellPidFile = path.join(env.workdir, `.e2e-shell-${idle.sid}`);
  await api('POST', `/api/tasks/${idle.id}/steer`, {
    input_text: WINDOWS ? `Set-Content -Encoding ascii -Path ${path.basename(shellPidFile)} -Value $PID` : `echo $$ > ${shellPidFile}`,
  });
  const shellPid = await readPid(shellPidFile);
  expect(alive(shellPid)).toBe(true);
  await page.goto(`/work/${idle.sid}`);
  // Close decides from the terminal's activity, which can lag the shell: the command
  // above may still show as running (SYR-DPP7A).
  await expect.poll(async () => (await terminalActivity(api, idle.id)).state, { timeout: 15_000 }).toBe('done');
  await page.getByTestId(`close-tab-${idle.sid}`).click();
  await expect(page.getByTestId('close-terminal-command')).toHaveCount(0);
  await expect.poll(() => taskStatus(api, idle.id), { timeout: 15_000 }).toBe('canceled');
  await expect.poll(() => alive(shellPid), { timeout: 10_000 }).toBe(false);

  // A command running: closing asks, naming it; Terminate ends the command and shell.
  const busy = await openTerminal(api, env);
  const jobPidFile = path.join(env.workdir, `.e2e-job-${busy.sid}`);
  await api('POST', `/api/tasks/${busy.id}/steer`, {
    input_text: WINDOWS
      ? // The terminal starts in the workspace: a short relative path keeps the command short.
        `powershell -NoProfile -Command { Set-Content -Encoding ascii -Path ${path.basename(jobPidFile)} -Value $PID; Start-Sleep 120 }`
      : `sh -c 'echo $$ > ${jobPidFile}; exec sleep 120'`,
  });
  const jobPid = await readPid(jobPidFile);
  await page.goto(`/work/${busy.sid}`);
  await expect.poll(async () => (await terminalActivity(api, busy.id)).state, { timeout: 15_000 }).toBe('working');
  await page.getByTestId(`close-tab-${busy.sid}`).click();
  await expect(page.getByTestId('close-terminal-command')).toContainText(/sleep 120/i);
  await page.getByTestId('close-terminal-cancel').click();
  expect(alive(jobPid)).toBe(true);
  await page.getByTestId(`close-tab-${busy.sid}`).click();
  await page.getByTestId('close-terminal-confirm').click();
  await expect.poll(() => taskStatus(api, busy.id), { timeout: 15_000 }).toBe('canceled');
  await expect.poll(() => alive(jobPid), { timeout: 10_000 }).toBe(false);
  fs.rmSync(shellPidFile, { force: true });
  fs.rmSync(jobPidFile, { force: true });
});

test('a task says why it runs where it does (SYR-QY2TG)', async ({ page, env, api }) => {
  // An agent session: a terminal is a utility tab, without the session strip.
  const res = await api<{ task_id: string }>('POST', '/api/tasks', {
    worker_selector: { worker_id: env.workerId },
    agent: 'mock',
    repo_path: env.workdir,
    prompt: 'Explain the placement\nWAIT_INPUT',
    mode: 'interactive',
    origin: 'direct',
  });
  const task = { id: res.task_id, sid: (await api<{ task_sid: string }>('GET', `/api/tasks/${res.task_id}`)).task_sid };
  try {
    await page.goto(`/work/${task.sid}`);
    await page.getByTestId('placement-why').click();
    const panel = page.getByTestId('placement-explanation');
    await expect(panel.getByTestId('placement-summary')).toContainText(/Placed on .+ by you/);
    // Whether it fits depends on the host's real free memory and on launches in the
    // last seconds (each reserves memory until the machine reports the session): the
    // line says one or the other, with the score.
    await expect(panel.getByTestId('placement-candidate').first()).toContainText(/(fits|doesn't fit) · fit/);
  } finally {
    await api('POST', `/api/tasks/${task.id}/cancel`).catch(() => undefined);
  }
});
