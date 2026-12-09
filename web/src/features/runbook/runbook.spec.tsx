import { render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import { RunbookApprovalCard } from './RunbookApprovalCard';
import {
  type ApplicationState,
  type ApplicationView,
  type ProofState,
  type RunbookCard,
  type StepOutcome,
  applicationLive,
  applicationTone,
  diffStat,
  grantScopeText,
  parseUnifiedDiff,
  planLineKind,
  proofStateLabel,
  proofTone,
  reasonText,
  stepGlyph,
  stepSummary,
  stepTone,
} from './runbook.models';

const DIFF = `--- a/scripts/caddy.sh
+++ b/scripts/caddy.sh
@@ -1,3 +1,3 @@
 #!/bin/sh
-apt-get install -y caddy=2.7
+apt-get install -y caddy=2.8
 systemctl enable --now caddy
`;

function app(over: Partial<ApplicationView> = {}): ApplicationView {
  return {
    id: 'a1',
    sid: 'ap7qk3m',
    project_id: 'p1',
    repo_id: 'r1',
    revision_id: 'rev1',
    digest: 'sha256:' + 'ab'.repeat(32),
    environment_id: 'e1',
    state: 'awaiting_approval',
    reasons: ['privileged', 'unproven'],
    requester: 'bryan',
    created_at: '2026-12-07T10:00:00Z',
    updated_at: '2026-12-07T10:00:01Z',
    project: 'Factory',
    repo: 'infra',
    environment: 'production',
    production: true,
    sha: '1a2b3c4d5e6f7a8b',
    privileged: true,
    targets: [{ application_id: 'a1', machine_id: 'm1', machine: 'vps', image: 'docker.io/library/ubuntu:24.04', arch: 'amd64', state: 'waiting' }],
    proofs: [
      {
        id: 'g1',
        sid: 'gp7qk3m',
        project_id: 'p1',
        repo_id: 'r1',
        revision_id: 'rev1',
        digest: 'sha256:' + 'ab'.repeat(32),
        image: 'docker.io/library/ubuntu:24.04',
        arch: 'amd64',
        state: 'unavailable',
        error: 'no machine of the fleet can make a disposable guest',
        created_at: '2026-12-07T10:00:00Z',
      },
    ],
    ...over,
  };
}

describe('runbook models', () => {
  it('colors a unified diff by line and counts what it adds and removes', () => {
    const lines = parseUnifiedDiff(DIFF);
    expect(lines.map((l) => l.kind)).toEqual(['header', 'header', 'hunk', 'context', 'del', 'add', 'context']);
    expect(diffStat(lines)).toEqual({ added: 1, removed: 1 });
    expect(parseUnifiedDiff('')).toEqual([]);
  });

  it('reads what a tofu plan line does', () => {
    expect(planLineKind('  + resource "aws_instance" "web" {')).toBe('create');
    expect(planLineKind('  ~ resource "aws_dns_record" "a" {')).toBe('update');
    expect(planLineKind('  - resource "x" "y" {')).toBe('destroy');
    expect(planLineKind('-/+ resource "x" "y" {')).toBe('replace');
    expect(planLineKind('Plan: 1 to add, 0 to change, 0 to destroy.')).toBe('plain');
  });

  it('maps every step outcome, proof state and application state to a tone', () => {
    const outcomes: StepOutcome[] = ['pending', 'running', 'satisfied', 'applied', 'failed', 'skipped', 'planned'];
    expect(outcomes.map(stepTone)).toEqual(['muted', 'active', 'ok', 'ok', 'bad', 'muted', 'waiting']);
    expect(new Set(outcomes.map(stepGlyph)).size).toBe(outcomes.length);
    const proofs: ProofState[] = ['queued', 'running', 'passed', 'failed', 'error', 'unavailable'];
    expect(proofs.map(proofTone)).toEqual(['active', 'active', 'ok', 'bad', 'waiting', 'waiting']);
    expect(proofStateLabel('unavailable')).toContain('not proven');
    const states: ApplicationState[] = ['proving', 'planning', 'awaiting_approval', 'queued', 'applying', 'succeeded', 'failed', 'canceled'];
    expect(states.map(applicationTone)).toEqual(['active', 'active', 'waiting', 'active', 'active', 'ok', 'bad', 'muted']);
    expect(states.filter(applicationLive)).toEqual(['proving', 'planning', 'awaiting_approval', 'queued', 'applying']);
  });

  it('says why it waits and what approving grants', () => {
    expect(reasonText('privileged', 'production')).toContain('as root');
    expect(reasonText('environment', 'production')).toContain('production asks a person');
    expect(reasonText('unproven', 'production')).toContain('not proven');
    const g = grantScopeText(app());
    expect(g).toContain('production');
    expect(g).toContain('infra');
    expect(g).toContain('sha256:abababababab');
  });

  it('shows a tofu step by its module, a script step by its check and script', () => {
    expect(stepSummary({ name: 'dns', kind: 'tofu', tofu: { dir: 'infra/dns' }, timeout_ms: 0 })).toBe('tofu infra/dns');
    expect(stepSummary({ name: 'caddy', kind: 'script', check: 'caddy version', apply: 'scripts/caddy.sh', timeout_ms: 0 })).toBe(
      'check: caddy version · apply: scripts/caddy.sh',
    );
  });
});

describe('runbook store', () => {
  let container: AppContainer;
  beforeEach(() => {
    container = createAppContainer({ hostWindow: null });
  });
  afterEach(() => {
    container.dispose();
    vi.restoreAllMocks();
  });

  it('puts an application awaiting approval in Decisions, and takes it out once decided', () => {
    container.runbooks.applyUpdate({ application: app() });
    flush();
    expect(container.runbooks.awaiting().map((a) => a.id)).toEqual(['a1']);
    const entry = container.decisions.entries().find((e) => e.key === 'ap:a1');
    expect(entry?.kind).toBe('runbook');
    expect(entry?.title).toBe('Runbook infra@1a2b3c4d5e6f to production');
    container.runbooks.applyUpdate({ application: app({ state: 'queued', approver: 'bryan' }) });
    flush();
    expect(container.runbooks.awaiting()).toEqual([]);
    expect(container.decisions.entries().some((e) => e.key === 'ap:a1')).toBe(false);
  });

  it('follows a proof of the application’s digest', () => {
    container.runbooks.applyUpdate({ application: app() });
    flush();
    const passed = { ...app().proofs[0], state: 'passed' as const, error: undefined };
    container.runbooks.applyUpdate({ proof: passed });
    flush();
    expect(container.runbooks.application('a1')?.proofs.map((p) => p.state)).toEqual(['passed']);
  });
});

describe('runbook approval card', () => {
  let container: AppContainer;
  let request: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    container = createAppContainer({ hostWindow: null });
    request = vi.fn();
    vi.spyOn(container.api, 'request').mockImplementation(request as never);
  });
  afterEach(() => {
    container.dispose();
    vi.restoreAllMocks();
  });

  const open = (a: ApplicationView, onDecision = vi.fn()) =>
    render(() => (
      <AppContext value={container}>
        <RunbookApprovalCard application={a} pending={true} onDecision={onDecision} />
      </AppContext>
    ));

  it('shows the reasons, the unproven warning, and the scripts’ diff against the version last applied', async () => {
    const card: RunbookCard = {
      application: app(),
      reasons: ['privileged', 'unproven'],
      against: { ...({} as RunbookCard['against']), id: 'rev0', repo: 'infra', sha: '0f9e8d7c6b5a' } as RunbookCard['against'],
      unproven: 'Not proven on a disposable guest: ubuntu:24.04: no machine of the fleet can make a disposable guest.',
      files: [
        { path: '.syre/host.toml', change: 'unchanged' },
        { path: 'scripts/caddy.sh', change: 'changed', privileged: true, diff: DIFF },
      ],
    };
    request.mockImplementation(async (path: string) => {
      if (path === '/api/runbook-applications/a1/card') return card;
      throw new Error('unexpected ' + path);
    });
    const { unmount } = open(app());
    expect((await screen.findByTestId('runbook-unproven')).textContent).toContain('Not proven');
    expect(screen.getByTestId('runbook-reasons').textContent).toContain('as root');
    expect(screen.getByTestId('runbook-proof-state').textContent).toContain('unavailable');
    expect(screen.getByTestId('runbook-against').textContent).toContain('0f9e8d7c6b5a');
    expect(screen.getByTestId('runbook-grant').textContent).toContain('again with no new approval');
    const diff = await screen.findByTestId('runbook-diff');
    expect(diff.querySelector('[data-line="add"]')?.textContent).toBe('+apt-get install -y caddy=2.8');
    expect(diff.querySelector('[data-line="del"]')?.textContent).toBe('-apt-get install -y caddy=2.7');
    expect(screen.getByTestId('runbook-file-privileged').textContent).toBe('runs as root');
    const files = screen.getAllByTestId('runbook-file');
    expect(files.find((f) => f.dataset.path === '.syre/host.toml')?.hasAttribute('open')).toBe(false);
    unmount();
  });

  it('shows every file whole on a first apply, and approves', async () => {
    const onDecision = vi.fn();
    const card: RunbookCard = {
      application: app({ reasons: ['environment'], proofs: [] }),
      reasons: ['environment'],
      files: [{ path: 'scripts/ufw.sh', change: 'added', content: 'ufw allow 22\n' }],
    };
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/runbook-applications/a1/card') return card;
      if (path === '/api/runbook-applications/a1/approve' && init?.method === 'POST') return app({ state: 'queued', approver: 'bryan' });
      throw new Error('unexpected ' + path);
    });
    const { unmount } = open(app({ reasons: ['environment'], proofs: [] }), onDecision);
    expect((await screen.findByTestId('runbook-content')).textContent).toContain('ufw allow 22');
    expect(screen.getByTestId('runbook-against').textContent).toContain('first apply');
    const approve = screen.getByTestId('runbook-approve') as HTMLButtonElement;
    await waitFor(() => expect(approve.disabled).toBe(false));
    approve.click();
    await waitFor(() => expect(onDecision).toHaveBeenCalledWith('approve'));
    unmount();
  });
});
