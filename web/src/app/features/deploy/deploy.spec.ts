import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Worker } from '../../core/models/syre.models';
import { DecisionsStore } from '../../core/state/decisions.store';
import { FleetStore } from '../../core/state/fleet.store';
import { DeployApiService } from './deploy-api.service';
import { DeployApprovalCardComponent } from './deploy-approval-card.component';
import { DeployView, Environment, changedServices, commitRange } from './deploy.models';
import { DeployStore } from './deploy.store';
import { EnvironmentsSettingsComponent, targetOptions } from './environments-settings.component';

const awaiting: DeployView = {
  id: 'd1',
  sid: 'dp1abcd',
  project_id: 'p1',
  release_id: 'r2',
  environment_id: 'e2',
  state: 'awaiting_approval',
  trigger: 'promote',
  requester: 'syre',
  created_at: '2026-12-06T10:00:00Z',
  updated_at: '2026-12-06T10:00:00Z',
  project: 'Factory',
  environment: 'production',
  environment_kind: 'production',
  release_sid: 'rl2abcd',
  from_release_sid: 'rl1abcd',
  commits: [{ repo_id: 'repo-1', repo: 'api', from: '1111aaaa2222bbbb', to: '9999aaaa8888bbbb', run_id: 'run-2', run_sid: 'pl2abcd' }],
  services: [
    { name: 'api', repo: 'api', change: 'changed', from: 'sha256:aa', to: 'sha256:bb' },
    { name: 'worker', repo: 'api', change: 'unchanged', from: 'sha256:cc', to: 'sha256:cc' },
  ],
  targets: [],
};

function worker(id: string, name: string, policy?: Worker['policy']): Worker {
  return { id, sid: 'm' + id, name, policy } as Worker;
}

const production: Environment = {
  id: 'e2',
  sid: 'en2abcd',
  project_id: 'p1',
  name: 'production',
  kind: 'production',
  requires_approval: true,
  position: 1,
  targets: [{ id: 'w-prod', name: 'prod', role: 'serving', allows_deploy: true }],
  secret_sets: [{ id: 's1', environment_id: 'e2', name: 'api', keys: ['DB_PASSWORD'], updated_at: '' }],
  current_release_sid: 'rl1abcd',
  created_at: '',
  updated_at: '',
};

describe('deploy models', () => {
  it('shows a commit range and the services that change', () => {
    expect(commitRange(awaiting.commits[0])).toBe('1111aaaa2222..9999aaaa8888');
    expect(commitRange({ ...awaiting.commits[0], from: undefined })).toBe('9999aaaa8888');
    expect(changedServices(awaiting).map((s) => s.name)).toEqual(['api']);
  });

  it('offers only serving machines that allow deploy work to production, and agent machines to staging', () => {
    const workers = [
      worker('w-dev', 'dev'),
      worker('w-serve', 'serve', { role: 'serving' } as Worker['policy']),
      worker('w-ctl', 'ctl', { role: 'control_only' } as Worker['policy']),
      worker('w-prod', 'prod', { role: 'serving' } as Worker['policy']),
    ];
    const prod = targetOptions(production, workers);
    expect(prod.map((o) => o.name)).toEqual(['serve', 'ctl', 'dev']); // prod is a target already
    expect(prod[0].refusal).toBe('');
    expect(prod.find((o) => o.name === 'dev')!.refusal).toContain('takes only serving machines');
    const staging = targetOptions({ kind: 'staging', targets: [] }, workers);
    expect(staging.find((o) => o.name === 'dev')!.refusal).toBe('');
    expect(staging.find((o) => o.name === 'ctl')!.refusal).toContain('does not allow deploy work');
  });
});

describe('deploys in Decisions', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    api = {
      listDeploys: vi.fn().mockResolvedValue([awaiting]),
      approve: vi.fn().mockResolvedValue({ ...awaiting, state: 'queued', approver: 'bryan' }),
      deny: vi.fn().mockResolvedValue({ ...awaiting, state: 'canceled' }),
      listEnvironments: vi.fn().mockResolvedValue([production]),
      putSecretSet: vi.fn().mockResolvedValue(production.secret_sets[0]),
      createEnvironment: vi.fn().mockRejectedValue(new Error('the project has an environment called production')),
      addTarget: vi.fn().mockRejectedValue(new Error('dev is a dedicated machine, and a production environment accepts only serving machines')),
    };
    TestBed.configureTestingModule({ providers: [{ provide: DeployApiService, useValue: api }] });
  });

  afterEach(() => TestBed.resetTestingModule());

  it('lists a deploy awaiting approval as a decision until it is decided', async () => {
    const store = TestBed.inject(DeployStore);
    const decisions = TestBed.inject(DecisionsStore);
    await store.loadAwaiting();
    const entry = decisions.entries().find((e) => e.kind === 'deploy');
    expect(entry?.key).toBe('d:d1');
    expect(entry?.title).toBe('Deploy RL2ABCD to production');
    expect(entry?.ownership).toBe('waiting_on_you');
    expect(await decisions.decideDeploy(awaiting, 'approve')).toBe(true);
    expect(api['approve']).toHaveBeenCalledWith('d1');
    expect(decisions.entries().some((e) => e.kind === 'deploy')).toBe(false);
  });

  it('renders the approval card: commits, the pipeline that passed them, the services that change', async () => {
    const fixture = TestBed.createComponent(DeployApprovalCardComponent);
    fixture.componentRef.setInput('deploy', awaiting);
    const emitted: string[] = [];
    fixture.componentInstance.decision.subscribe((d) => emitted.push(d));
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const text = (id: string) => el.querySelector(`[data-testid="${id}"]`)?.textContent?.replace(/\s+/g, ' ').trim();
    expect(text('deploy-title')).toBe('Release RL2ABCD of Factory to production');
    expect(text('deploy-from')).toBe('Release RL1ABCD');
    expect(text('deploy-commits')).toContain('api 1111aaaa2222..9999aaaa8888 · pipeline PL2ABCD passed');
    expect(text('deploy-services')).toBe('api (new build)');
    (el.querySelector('[data-testid="deploy-approve"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api['approve']).toHaveBeenCalledWith('d1');
    expect(emitted).toEqual(['approve']);
  });

  it('keeps secret values write-only and shows the hub’s refusals', async () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.projects.set([{ id: 'p1', sid: 'p1abcd', name: 'Factory', is_default: false, created_at: '' }]);
    fleet.workers.set([worker('w-dev', 'dev'), worker('w-prod', 'prod', { role: 'serving' } as Worker['policy'])]);
    const fixture = TestBed.createComponent(EnvironmentsSettingsComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(api['listEnvironments']).toHaveBeenCalledWith('p1');
    expect(el.querySelector('[data-env="production"] [data-key="DB_PASSWORD"]')).not.toBeNull();

    const cmp = fixture.componentInstance;
    const env = cmp.environments()[0];
    cmp.setDraft(env, 'key', 'API_TOKEN');
    cmp.setDraft(env, 'value', 'tok-s3cr3t');
    await cmp.saveSecret(env);
    expect(api['putSecretSet']).toHaveBeenCalledWith('e2', 'api', { API_TOKEN: 'tok-s3cr3t' }, []);
    expect(cmp.draft(env)).toEqual({ set: 'api', key: '', value: '' });
    fixture.detectChanges();
    expect(el.textContent).not.toContain('tok-s3cr3t');

    await TestBed.inject(DeployStore).addTarget('e2', 'w-dev');
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="env-error"]')?.textContent).toContain('accepts only serving machines');
  });
});
