import { ChildProcess, execFileSync, spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { request } from '@playwright/test';

// One state file per checkout, so suites running in two checkouts at once never read each
// other's hub.
const E2E_STATE_KEY = createHash('sha256').update(import.meta.dirname).digest('hex').slice(0, 12);
export const E2E_STATE_FILE = path.join(os.tmpdir(), `syre-playwright-e2e-${E2E_STATE_KEY}.json`);
/** The browser state of a session signed in with the recovery key (fixtures.ts's storageState). */
export const E2E_AUTH_FILE = path.join(os.tmpdir(), `syre-playwright-e2e-${E2E_STATE_KEY}-auth.json`);

/** The path of a binary built into <repo>/bin (`bin/syre`, `bin/syre.exe` on Windows). */
export function repoBinary(repoRoot: string, name: 'syre' | 'syred'): string {
  return path.join(repoRoot, 'bin', process.platform === 'win32' ? `${name}.exe` : name);
}

/** The processes below pid (transitively), from one process table snapshot (Windows). */
function windowsDescendants(pid: number): number[] {
  let rows: Array<{ ProcessId: number; ParentProcessId: number }> = [];
  try {
    const out = execFileSync(
      'powershell',
      ['-NoProfile', '-Command', 'Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId | ConvertTo-Json -Compress'],
      { encoding: 'utf8' },
    );
    rows = JSON.parse(out) as typeof rows;
  } catch {
    return [];
  }
  const found: number[] = [];
  const queue = [pid];
  while (queue.length) {
    const parent = queue.shift()!;
    for (const r of rows) {
      if (r.ParentProcessId === parent && r.ProcessId !== parent && !found.includes(r.ProcessId)) {
        found.push(r.ProcessId);
        queue.push(r.ProcessId);
      }
    }
  }
  return found;
}

/**
 * Stops a process the suite started and waits for it to exit. On Unix, SIGTERM lets syre
 * and syred shut down (a hub ends the daemon it runs as its child), then SIGKILL after
 * the grace period. Windows has no SIGTERM: Node ends the process outright and its
 * children live on, so there the process goes first (a hub must not start its daemon
 * again) and then everything it had started.
 */
export async function stopProcess(proc: ChildProcess, graceMs = 8000): Promise<void> {
  if (proc.pid === undefined || proc.exitCode !== null || proc.signalCode !== null) return;
  const exited = new Promise<void>((resolve) => proc.once('exit', () => resolve()));
  if (process.platform === 'win32') {
    const below = windowsDescendants(proc.pid);
    proc.kill();
    await Promise.race([exited, new Promise((r) => setTimeout(r, graceMs))]);
    for (const pid of below) {
      try {
        execFileSync('taskkill', ['/PID', String(pid), '/T', '/F'], { stdio: 'ignore' });
      } catch {
        // already gone
      }
    }
    return;
  }
  proc.kill('SIGTERM');
  await Promise.race([exited, new Promise((r) => setTimeout(r, graceMs))]);
  if (proc.exitCode === null && proc.signalCode === null) proc.kill('SIGKILL');
}

export function getFreePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      if (!addr || typeof addr === 'string') {
        srv.close(() => reject(new Error('unable to allocate ephemeral port')));
        return;
      }
      const port = addr.port;
      srv.close(() => resolve(port));
    });
  });
}

export async function waitFor(
  predicate: () => Promise<boolean>,
  timeoutMs: number,
  label: string,
): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      if (await predicate()) return;
    } catch {
      // retry
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`Timed out waiting for ${label}`);
}

/** The last lines each process printed, for the error when setup fails. */
const outputTails = new Map<string, string[]>();

/**
 * Drains a child's stdout and stderr into a rolling tail. An unread pipe fills up and
 * then blocks the process on its next log write, and its output is what explains a
 * setup that times out (a syred that never registers).
 */
export function keepOutput(proc: ChildProcess, label: string, maxLines = 200): ChildProcess {
  const tail: string[] = [];
  outputTails.set(label, tail);
  const take = (chunk: Buffer) => {
    for (const line of chunk.toString().split('\n')) {
      if (!line) continue;
      tail.push(line);
      if (tail.length > maxLines) tail.shift();
    }
  };
  proc.stdout?.on('data', take);
  proc.stderr?.on('data', take);
  proc.on('exit', (code, signal) =>
    take(Buffer.from(`[${label} exited: code=${code} signal=${signal}]`)),
  );
  return proc;
}

/** waitFor, but a timeout carries the tail of every process's output. */
async function waitForWithOutput(
  predicate: () => Promise<boolean>,
  timeoutMs: number,
  label: string | (() => string),
): Promise<void> {
  try {
    await waitFor(predicate, timeoutMs, typeof label === 'string' ? label : 'setup');
  } catch {
    const what = typeof label === 'string' ? label : label();
    const tails = [...outputTails].map(
      ([name, lines]) => `--- ${name} (last ${lines.length} lines) ---\n${lines.join('\n')}`,
    );
    throw new Error(`e2e global setup timed out waiting for ${what}\n${tails.join('\n')}`);
  }
}

/**
 * The e2e stack must prove the subscription-first promise: nothing may work because an API
 * key happens to be in the developer's or CI runner's environment. Strip every provider key
 * and orchestrator LLM override before spawning syre and syred.
 */
const API_KEY_ENV =
  /^(ANTHROPIC_|OPENAI_|GEMINI_|GOOGLE_API_KEY$|GOOGLE_GENAI_|XAI_|GROK_|MISTRAL_|COHERE_|OPENROUTER_|SYRE_LLM_|CLAUDE_CODE_OAUTH_TOKEN$|CURSOR_API_KEY$|GH_TOKEN$|GITHUB_TOKEN$|COPILOT_)/;

/**
 * Where syre and syred keep per-user files (the Syre home, SYR-EBTWV). Each spawned process
 * gets its own SYRE_HOME in a temp dir; one inherited from the developer's shell must not
 * leak in, and the narrower overrides would split a test's home. A hub never passes its own
 * SYRE_HOME to the syred it runs on its machine (SYR-9CXHJ): each hub sets SYRED_HOME too,
 * or its `syred id` would create an identity in the developer's ~/.syre.
 */
const HOME_ENV = /^(SYRE_HOME|SYRE_CONFIG_DIR|SYRE_STATE_DIR|SYRED_HOME)$/;

export function subscriptionOnlyEnv(
  extra: Record<string, string> = {},
): Record<string, string | undefined> {
  const env: Record<string, string | undefined> = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (!API_KEY_ENV.test(k) && !HOME_ENV.test(k)) env[k] = v;
  }
  return { ...env, ...extra };
}

/**
 * The suite machine's policy. The mock agent's sessions hold next to no memory or CPU,
 * but the hub's measured admission sizes each unprofiled task at 3 GB and waits out the
 * load of the browser, the hub and the specs' own git: on a CI runner it held issue runs
 * and pipeline runs for minutes. The machine admits work by its policy's limits only.
 * A spec that changes the policy puts this one back.
 */
export const E2E_MACHINE_POLICY = { admission: 'limits' } as const;

/**
 * The only git config every process of the suite reads (GIT_CONFIG_GLOBAL, no system
 * config): an identity, which Syre needs to commit a delivery and which a CI runner does
 * not have, and nothing from the developer's or the runner's own config.
 */
function writeGitConfig(dir: string): string {
  const file = path.join(dir, 'gitconfig');
  const lines = [
    '[user]',
    '\tname = Syre E2E',
    '\temail = e2e@syre.invalid',
    '[core]',
    '\tautocrlf = false',
    '[init]',
    '\tdefaultBranch = main',
  ];
  fs.writeFileSync(file, lines.join('\n') + '\n');
  return file;
}

/** Creates a join code with an authenticated session cookie. */
export async function createJoinCode(baseURL: string, cookie: string): Promise<string> {
  const res = await fetch(`${baseURL}/api/machines/join-codes`, {
    method: 'POST',
    headers: { Cookie: cookie, 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
    body: '{}',
  });
  if (!res.ok) throw new Error(`create join code: ${res.status} ${await res.text()}`);
  return ((await res.json()) as { code: string }).code;
}

function flagValue(args: string[], name: string): string {
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === name && i + 1 < args.length) return args[i + 1];
    if (a.startsWith(name + '=')) return a.slice(name.length + 1);
  }
  return '';
}

/**
 * Runs `syred join <hub> <code> --foreground` with its own state dir. Its identity and
 * credential stay out of the developer's ~/.syre, and it never runs (or reads the
 * logins of) the host's real agent CLIs: only mock accounts.
 * Workdir and checkout roots point at a temp directory so issue checkouts and clones
 * are not created under the developer's ~/src. Pass --allowed-roots to override. env adds
 * to (or replaces in) the daemon's environment, e.g. a PATH with a stub agent CLI.
 */
export function spawnJoin(
  syredBin: string,
  cwd: string,
  baseURL: string,
  code: string,
  stateDir: string,
  extra: string[],
  env: Record<string, string> = {},
): ChildProcess {
  const args = ['join', baseURL, code, '--foreground', ...extra];
  let allowed = flagValue(extra, '--allowed-roots');
  if (!allowed) {
    allowed = path.join(stateDir, 'work');
    fs.mkdirSync(allowed, { recursive: true });
    args.push('--allowed-roots', allowed);
  }
  let checkouts = flagValue(extra, '--checkout-roots');
  if (!checkouts) {
    checkouts = allowed;
    args.push('--checkout-roots', checkouts);
  }
  const proc = spawn(syredBin, args, {
    cwd,
    stdio: ['ignore', 'pipe', 'pipe'],
    env: subscriptionOnlyEnv({
      // The daemon's whole Syre home (state, credential, config) is this test dir.
      SYRE_HOME: stateDir,
      SYRE_DISABLE_AGENT_DISCOVERY: '1',
      SYRE_ALLOWED_ROOTS: allowed,
      SYRE_CHECKOUT_ROOTS: checkouts,
      ...env,
    }),
  });
  return keepOutput(proc, `syred join ${flagValue(extra, '--name') || path.basename(stateDir)}`);
}

export default async function globalSetup(): Promise<() => Promise<void>> {
  const repoRoot = path.resolve(import.meta.dirname, '..', '..');
  const syreBin = repoBinary(repoRoot, 'syre');
  const syredBin = repoBinary(repoRoot, 'syred');

  if (!fs.existsSync(syreBin) || !fs.existsSync(syredBin)) {
    throw new Error(
      `Compiled binaries not found at ${syreBin} and ${syredBin}. Run 'make web && make build' first.`,
    );
  }

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'syre-e2e-'));
  // Set before anything starts: syre, syred, the hubs some specs start and the specs' own
  // git commands (Playwright's workers inherit this process's environment).
  process.env['GIT_CONFIG_GLOBAL'] = writeGitConfig(tmpDir);
  process.env['GIT_CONFIG_NOSYSTEM'] = '1';
  const dbPath = path.join(tmpDir, 'syre.db');
  // The worker's only checkout root: empty, so the hub discovers no repositories and a
  // fresh hub never opens the project onboarding wizard over the page, whatever is in
  // the machine's temp directory.
  const workdir = path.join(tmpDir, 'workspace');
  fs.mkdirSync(workdir, { recursive: true });
  // Git repositories that specs create and dispatch tasks into: an allowed root, but not
  // a checkout root, so they are never offered as projects.
  const reposDir = path.join(tmpDir, 'repos');
  fs.mkdirSync(reposDir, { recursive: true });

  const port = await getFreePort();
  const baseURL = `http://127.0.0.1:${port}`;
  const adminToken = 'e2e-admin-secret-token';
  const workerName = 'e2e-box';

  const procs: ChildProcess[] = [];
  const teardown = async () => {
    // The daemon first, then the hub.
    for (const p of [...procs].reverse()) await stopProcess(p);
    try {
      await fs.promises.rm(tmpDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
      fs.rmSync(E2E_STATE_FILE, { force: true });
      fs.rmSync(E2E_AUTH_FILE, { force: true });
    } catch {
      // ignore cleanup errors
    }
  };
  // A setup that fails stops what it started.
  const failed = async (err: unknown): Promise<never> => {
    await teardown();
    throw err;
  };

  const controller = spawn(
    syreBin,
    ['serve', '--listen', `127.0.0.1:${port}`, '--db', dbPath, '--recovery-key', adminToken],
    {
      cwd: repoRoot,
      stdio: ['ignore', 'pipe', 'pipe'],
      // GET /api/setup runs `syred id`, and adding this machine would run `syred
      // install`: keep the identity out of ~/.syre and never register a real service.
      // Its own Syre home: a hub records where it listens (local-hub.json), and the
      // developer's own CLI and `syre open` must not end up pointing at this test hub.
      env: subscriptionOnlyEnv({
        SYRE_HOME: path.join(tmpDir, 'hub-home'),
        // The hub's own syred (`syred id`, `syred install --dry-run`, the child daemon).
        SYRED_HOME: path.join(tmpDir, 'hub-home'),
        SYRE_INSTALL_DRY_RUN: '1',
        SYRE_DISABLE_AGENT_DISCOVERY: '1',
        // Check for Updates reads an empty local release site, never syre.dev.
        SYRE_DOWNLOAD_URL: pathToFileURL(path.join(tmpDir, 'releases')).href,
        // One stall-settings minute lasts 5 s: stall.spec.ts runs the ladder in seconds.
        SYRE_STALL_MINUTE: '5s',
      }),
    },
  );
  procs.push(keepOutput(controller, 'syre serve'));

  await waitForWithOutput(
    async () => {
      const res = await fetch(`${baseURL}/api/health`);
      return res.ok;
    },
    30_000,
    `syre serve to answer GET ${baseURL}/api/health within 30s`,
  ).catch(failed);

  const loginRes = await fetch(`${baseURL}/api/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token: adminToken }),
  });
  const setCookie = loginRes.headers.get('set-cookie') || '';
  const cookieHeader = setCookie.split(';')[0] || '';

  // The worker joins like a manual machine: a one-time code buys its own credential
  // (SYR-RK9YD); --foreground runs it here instead of installing a service.
  const code = await createJoinCode(baseURL, cookieHeader).catch(failed);
  // The e2e workspace is the only checkout root (issue checkouts and clones land there);
  // the specs' repositories are an allowed root too. Nothing here is the developer's ~/src
  // or the machine's temp directory.
  const worker = spawnJoin(syredBin, repoRoot, baseURL, code, path.join(tmpDir, 'state'), [
    '--name',
    workerName,
    '--host-group',
    'e2e-lab',
    '--enable-mock-driver',
    '--allowed-roots',
    [workdir, reposDir].join(','),
    '--checkout-roots',
    workdir,
  ]);
  procs.push(worker);

  // syred registers with its own persisted UUIDv7 identity; the hub mints its m- sid.
  let workerId = '';
  let workerSid = '';
  let lastSeen = 'no answer from GET /api/fleet yet';
  const registerSecs = 30;
  await waitForWithOutput(
    async () => {
      const res = await fetch(`${baseURL}/api/fleet`, {
        headers: { Cookie: cookieHeader },
      });
      if (!res.ok) {
        lastSeen = `GET /api/fleet answered ${res.status}`;
        return false;
      }
      const body = (await res.json()) as {
        workers?: Array<{ id: string; sid: string; name: string; status: string }>;
      };
      const workers = body.workers ?? [];
      lastSeen = workers.length
        ? `the fleet lists ${workers.map((w) => `${w.name} (${w.status})`).join(', ')}`
        : 'the fleet lists no machine';
      const w = workers.find((w) => w.name === workerName && w.status === 'online');
      if (!w) return false;
      workerId = w.id;
      workerSid = w.sid;
      return true;
    },
    // A cold CI runner can take longer than 10s to start and register syred.
    registerSecs * 1000,
    () =>
      `syred "${workerName}" (syred join --foreground) to register with the hub and show ` +
      `online in GET /api/fleet within ${registerSecs}s; last seen: ${lastSeen}`,
  ).catch(failed);
  if (
    !/^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(workerId) ||
    !/^m[0-9a-z]{5,12}$/.test(workerSid)
  ) {
    await failed(
      new Error(`worker registered as id=${workerId} sid=${workerSid}; want a UUIDv7 id and an m sid`),
    );
  }
  await setMachinePolicy(baseURL, adminToken, workerId, E2E_MACHINE_POLICY).catch(failed);

  // One signed-in session for every test (fixtures.ts): its cookie, as a browser keeps it.
  const auth = await request.newContext({ baseURL });
  const signIn = await auth.post('/api/auth/login', { data: { token: adminToken } });
  if (!signIn.ok()) await failed(new Error(`POST /api/auth/login: ${signIn.status()} ${await signIn.text()}`));
  await auth.storageState({ path: E2E_AUTH_FILE });
  await auth.dispose();

  fs.writeFileSync(
    E2E_STATE_FILE,
    JSON.stringify({
      baseURL,
      adminToken,
      workerName,
      workerId,
      workerSid,
      workdir,
      reposDir,
      syredBin,
      repoRoot,
      tmpDir,
    }),
  );

  return teardown;
}

/** Replaces a machine's policy, with the admin token. */
export async function setMachinePolicy(
  baseURL: string,
  adminToken: string,
  workerId: string,
  policy: object,
): Promise<void> {
  const res = await fetch(`${baseURL}/api/workers/${workerId}/policy`, {
    method: 'PUT',
    headers: { Authorization: `Bearer ${adminToken}`, 'Content-Type': 'application/json', 'X-Syre-Request': '1' },
    body: JSON.stringify(policy),
  });
  if (!res.ok) throw new Error(`PUT /api/workers/${workerId}/policy: ${res.status} ${await res.text()}`);
}

/**
 * Resumes the fleet if a test left it paused (a failed pause test would otherwise fail
 * every test after it). Uses the admin token, so it works whatever the page shows.
 */
export async function resumeFleetIfPaused(baseURL: string, adminToken: string): Promise<void> {
  const headers = {
    Authorization: `Bearer ${adminToken}`,
    'Content-Type': 'application/json',
    'X-Syre-Request': '1',
  };
  const res = await fetch(`${baseURL}/api/fleet/pause`, { headers });
  if (!res.ok) throw new Error(`GET /api/fleet/pause: ${res.status}`);
  const st = (await res.json()) as { paused?: boolean };
  if (!st.paused) return;
  const r = await fetch(`${baseURL}/api/fleet/resume`, { method: 'POST', headers, body: '{}' });
  if (!r.ok) throw new Error(`POST /api/fleet/resume: ${r.status} ${await r.text()}`);
}
