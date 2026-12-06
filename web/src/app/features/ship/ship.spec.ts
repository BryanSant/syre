import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Issue } from '../../core/models/syre.models';
import { DecisionsStore } from '../../core/state/decisions.store';
import { FleetStore } from '../../core/state/fleet.store';
import { DeployApiService } from '../deploy/deploy-api.service';
import { DeployState, DeployView, Environment, Release, deployTone, shortDigest } from '../deploy/deploy.models';
import { DeployStore } from '../deploy/deploy.store';
import { IncidentApiService } from '../incident/incident-api.service';
import { Incident, IncidentView, incidentDecisionLabel, incidentTitle } from '../incident/incident.models';
import { IncidentStore } from '../incident/incident.store';
import { ShipApiService } from './ship-api.service';
import { ShipViewComponent, deployGlyph, incidentIssueLink } from './ship-view.component';
import { DecisionSummary, ago, decisionTimingLine, firstLookPercent, shortDuration } from './ship.models';
import { SUMMARY_DEBOUNCE_MS, ShipStore } from './ship.store';

const staging: Environment = {
  id: 'e1',
  sid: 'en1abcd',
  project_id: 'p1',
  name: 'staging',
  kind: 'staging',
  requires_approval: false,
  position: 0,
  targets: [{ id: 'w1', name: 'stage-box', role: 'dedicated', allows_deploy: true }],
  secret_sets: [],
  current_release_id: 'r1',
  current_release_sid: 'rl1abcd',
  created_at: '',
  updated_at: '',
};

const production: Environment = {
  ...staging,
  id: 'e2',
  sid: 'en2abcd',
  name: 'production',
  kind: 'production',
  requires_approval: true,
  position: 1,
  targets: [{ id: 'w2', name: 'prod-1', role: 'serving', allows_deploy: true }],
  current_release_id: undefined,
  current_release_sid: undefined,
};

const release: Release = {
  id: 'r1',
  sid: 'rl1abcd',
  project_id: 'p1',
  repos: [{ repo_id: 'repo-1', repo: 'api', sha: '1111aaaa2222bbbb3333', run_id: 'run-1', run_sid: 'pl1abcd' }],
  services: [{ name: 'api', kind: 'binary', repo: 'api', sha: '1111aaaa2222bbbb3333', artifact: { name: 'api-linux', digest: 'sha256:1a2b3c4d5e6f7a8b9c0d', size: 10 } }],
  created_at: '',
};

function deploy(id: string, state: DeployState, created: string, extra: Partial<DeployView> = {}): DeployView {
  return {
    id,
    sid: 'dp' + id + 'abcd',
    project_id: 'p1',
    release_id: 'r1',
    environment_id: 'e1',
    state,
    trigger: 'release',
    requester: 'syre',
    created_at: created,
    updated_at: created,
    project: 'Factory',
    environment: 'staging',
    environment_kind: 'staging',
    release_sid: 'rl1abcd',
    commits: [],
    services: [],
    targets: [],
    ...extra,
  };
}

const incident: IncidentView = {
  id: 'n1',
  sid: 'nc1abcd',
  fingerprint: 'f1',
  project_id: 'p1',
  environment_id: 'e1',
  environment: 'staging',
  service: 'api',
  kind: 'health',
  state: 'open',
  count: 3,
  opens: 1,
  detail: 'GET /healthz: 503',
  interval_ms: 30000,
  decision: 'capped',
  rolled_back_id: 'd1',
  rolled_back_sid: 'dp1abcd',
  first_seen: '2026-12-06T10:00:00Z',
  last_seen: '2026-12-06T10:05:00Z',
  opened_at: '2026-12-06T10:00:00Z',
  updated_at: '2026-12-06T10:05:00Z',
  project: 'Factory',
};

const summary = (s: Partial<DecisionSummary>): DecisionSummary => ({
  since: '2026-11-06T00:00:00Z',
  decisions: 0,
  approved: 0,
  rejected: 0,
  first_looks: 0,
  approved_first_look: 0,
  median_seconds: 0,
  ...s,
});

describe('ship models', () => {
  it('formats durations and first-look percentages', () => {
    expect(shortDuration(42)).toBe('42s');
    expect(shortDuration(240)).toBe('4m');
    expect(shortDuration(3900)).toBe('1h 5m');
    expect(shortDuration(7200)).toBe('2h');
    expect(shortDuration(2 * 86400 + 3 * 3600)).toBe('2d 3h');
    expect(firstLookPercent(summary({ first_looks: 12, approved_first_look: 10 }))).toBe('83%');
    expect(firstLookPercent(summary({ first_looks: 0 }))).toBe('—');
  });

  it('says how people decided, leaving out a summary the hub did not give', () => {
    const review = summary({ decisions: 12, first_looks: 12, approved_first_look: 10, median_seconds: 240 });
    const deploys = summary({ decisions: 5, first_looks: 5, approved_first_look: 5, median_seconds: 120 });
    expect(decisionTimingLine(review, deploys)).toBe(
      'Last 30 days · Review: 12 decisions, median 4m, 83% approved without changes · Deploy approvals: 5, median 2m, 100% approved',
    );
    expect(decisionTimingLine(null, deploys)).toBe('Last 30 days · Deploy approvals: 5, median 2m, 100% approved');
    expect(decisionTimingLine(summary({ decisions: 1, first_looks: 0 }), summary({}))).toBe(
      'Last 30 days · Review: 1 decision, median 0s, — approved without changes · Deploy approvals: none',
    );
    expect(decisionTimingLine(null, null)).toBe('');
  });

  it('shows relative times', () => {
    const now = Date.parse('2026-12-06T12:00:00Z');
    expect(ago('2026-12-06T11:59:30Z', now)).toBe('just now');
    expect(ago('2026-12-06T11:45:00Z', now)).toBe('15 min ago');
    expect(ago('2026-12-05T11:00:00Z', now)).toBe('yesterday');
    expect(ago(undefined, now)).toBe('');
  });

  it('reads a deploy state, a digest and an incident at a glance', () => {
    expect(shortDigest('sha256:1a2b3c4d5e6f7a8b9c0d')).toBe('sha256:1a2b3c4d5e6f');
    const states: DeployState[] = ['awaiting_approval', 'queued', 'applying', 'health_check', 'succeeded', 'failed', 'rolled_back', 'canceled'];
    expect(states.map(deployTone)).toEqual(['waiting', 'active', 'active', 'active', 'ok', 'bad', 'bad', 'muted']);
    expect(new Set(states.map(deployGlyph)).size).toBeGreaterThan(4);
    expect(incidentTitle(incident)).toBe('api health check in staging');
    expect(incidentDecisionLabel('capped')).toContain('cap of open incident issues');
    expect(incidentDecisionLabel(undefined)).toBe('');
  });

  it('links an incident’s issue to Plan', () => {
    const issue = { id: 'iss-1', sid: 'i7qk3m' } as Issue;
    expect(incidentIssueLink({ issue_id: 'iss-1', issue_ref: 'I7QK3M' }, [issue])).toEqual({ route: ['/plan', 'i7qk3m'], issue });
    expect(incidentIssueLink({ issue_id: 'iss-2', issue_ref: 'I8ABCD' }, [issue])).toEqual({ route: ['/plan', 'i8abcd'] });
    expect(incidentIssueLink({ issue_id: 'iss-3', issue_ref: 'PLAT-1043' }, [])).toEqual({ route: ['/plan'] });
    expect(incidentIssueLink({}, [])).toBeNull();
  });
});

describe('ship stores', () => {
  let deployApi: Record<string, ReturnType<typeof vi.fn>>;
  let incidentApi: Record<string, ReturnType<typeof vi.fn>>;
  let shipApi: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    deployApi = {
      listEnvironments: vi.fn(async (id: string) => (id === 'p1' ? [production, staging] : [])),
      listDeploys: vi.fn(async (f: { state?: string }) =>
        f.state === 'awaiting_approval'
          ? [deploy('3', 'awaiting_approval', '2026-12-06T11:00:00Z', { environment_id: 'e2', environment: 'production', environment_kind: 'production' })]
          : [deploy('1', 'rolled_back', '2026-12-06T09:00:00Z', { finished_at: '2026-12-06T09:10:00Z', approver: 'bryan' }), deploy('2', 'succeeded', '2026-12-06T10:00:00Z')],
      ),
      getRelease: vi.fn(async () => release),
    };
    incidentApi = {
      list: vi.fn(async () => [incident]),
      fileIssue: vi.fn(async () => ({ ...incident, decision: '', issue_id: 'iss-1', issue_ref: 'I7QK3M' })),
    };
    shipApi = {
      reviewDecisions: vi.fn(async () => summary({ decisions: 12, first_looks: 12, approved_first_look: 10, median_seconds: 240 })),
      deployDecisions: vi.fn(async () => {
        throw Object.assign(new Error('not found'), { status: 404 });
      }),
    };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: DeployApiService, useValue: deployApi },
        { provide: IncidentApiService, useValue: incidentApi },
        { provide: ShipApiService, useValue: shipApi },
      ],
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  it('merges incident frames by id, keeps the project name, and drops a resolved one', async () => {
    const store = TestBed.inject(IncidentStore);
    await store.loadOpen('p1');
    expect(incidentApi['list']).toHaveBeenCalledWith({ project: 'p1', state: 'open' });
    const frame: Incident = { ...incident, count: 9, last_seen: '2026-12-06T10:09:00Z' };
    delete (frame as Partial<IncidentView>).project;
    store.apply(frame);
    expect(store.openFor('p1')).toEqual([{ ...incident, count: 9, last_seen: '2026-12-06T10:09:00Z' }]);
    store.apply({ ...frame, id: 'n2', sid: 'nc2abcd', opened_at: '2026-12-06T11:00:00Z' });
    expect(store.openFor('p1').map((i) => [i.sid, i.project])).toEqual([
      ['nc2abcd', ''],
      ['nc1abcd', 'Factory'],
    ]);
    store.apply({ ...frame, state: 'resolved' });
    expect(store.openFor('p1').map((i) => i.sid)).toEqual(['nc2abcd']);
    expect(store.incident('n1')).toBeUndefined();
  });

  it('keeps a project’s recent deploys and environments live, and fetches a release once', async () => {
    const store = TestBed.inject(DeployStore);
    await store.loadEnvironments('p1');
    await store.loadDeploys('p1', 10);
    expect(store.environmentsFor('p1').map((e) => e.name)).toEqual(['staging', 'production']);
    expect(store.deploysFor('p1', 10).map((d) => d.sid)).toEqual(['dp2abcd', 'dp1abcd']);
    store.applyDeploy(deploy('4', 'applying', '2026-12-06T12:00:00Z'));
    store.applyDeploy({ ...deploy('2', 'succeeded', '2026-12-06T10:00:00Z'), finished_at: '2026-12-06T10:05:00Z' });
    expect(store.deploysFor('p1', 2).map((d) => d.sid)).toEqual(['dp4abcd', 'dp2abcd']);
    store.applyEnvironment({ ...staging, deleted: true });
    expect(store.environmentsFor('p1').map((e) => e.name)).toEqual(['production']);
    await Promise.all([store.ensureRelease('r1'), store.ensureRelease('r1')]);
    await store.ensureRelease('r1');
    expect(deployApi['getRelease']).toHaveBeenCalledTimes(1);
    expect(store.release('r1')?.sid).toBe('rl1abcd');
  });

  it('hides a summary the hub does not answer and reloads them, debounced, only while Ship is open', async () => {
    vi.useFakeTimers();
    const ship = TestBed.inject(ShipStore);
    await ship.loadSummaries();
    expect(shipApi['reviewDecisions']).toHaveBeenCalledWith(30);
    expect(ship.reviewSummary()?.decisions).toBe(12);
    expect(ship.deploySummary()).toBeNull();

    ship.decisionsChanged();
    await vi.advanceTimersByTimeAsync(SUMMARY_DEBOUNCE_MS * 2);
    expect(shipApi['reviewDecisions']).toHaveBeenCalledTimes(1); // not open

    const stop = ship.watch();
    ship.decisionsChanged();
    ship.decisionsChanged();
    await vi.advanceTimersByTimeAsync(SUMMARY_DEBOUNCE_MS);
    expect(shipApi['reviewDecisions']).toHaveBeenCalledTimes(2);
    stop();
    ship.decisionsChanged();
    await vi.advanceTimersByTimeAsync(SUMMARY_DEBOUNCE_MS);
    expect(shipApi['reviewDecisions']).toHaveBeenCalledTimes(2);
  });

  it('renders environments, deploys, incidents and approvals per project', async () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.projects.set([
      { id: 'p1', sid: 'p1abcd', name: 'Factory', is_default: false, created_at: '' },
      { id: 'p2', sid: 'p2abcd', name: 'Docs', is_default: false, created_at: '' },
    ]);
    await TestBed.inject(DeployStore).loadAwaiting();
    const fixture = TestBed.createComponent(ShipViewComponent);
    fixture.detectChanges();
    for (let i = 0; i < 4; i++) {
      await fixture.whenStable();
      fixture.detectChanges();
    }
    const el = fixture.nativeElement as HTMLElement;
    const text = (sel: string) => el.querySelector(sel)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

    expect(text('[data-testid="ship-decision-timing"]')).toBe('Last 30 days · Review: 12 decisions, median 4m, 83% approved without changes');
    expect(Array.from(el.querySelectorAll('[data-testid="ship-project"]')).map((s) => s.getAttribute('data-project'))).toEqual(['Factory']);
    expect(incidentApi['list']).toHaveBeenCalledTimes(1); // Docs has no environments

    expect(Array.from(el.querySelectorAll('[data-env]')).map((e) => e.getAttribute('data-env'))).toEqual(['staging', 'production']);
    expect(text('[data-env="staging"] [data-testid="env-machines"]')).toBe('On stage-box');
    expect(text('[data-env="production"] [data-testid="env-approval"]')).toBe('Approval required');
    expect(text('[data-env="staging"] [data-service="api"]')).toBe('api · api at 1111aaaa2222 · api-linux sha256:1a2b3c4d5e6f');
    expect(text('[data-env="production"] [data-testid="env-release"]')).toBe('Runs nothing yet');

    const rows = Array.from(el.querySelectorAll('[data-testid="ship-deploys"] [data-deploy]'));
    expect(rows.map((r) => r.getAttribute('data-state'))).toEqual(['awaiting_approval', 'succeeded', 'rolled_back']);
    expect(rows[2].textContent).toContain('↩ Rolled back');
    expect(rows[2].textContent).toContain('approved by bryan');

    expect(text('[data-incident="nc1abcd"]')).toContain('api health check');
    expect(text('[data-incident="nc1abcd"]')).toContain('×3');
    expect(text('[data-incident="nc1abcd"] [data-testid="incident-rolled-back"]')).toBe('Rolled back deploy DP1ABCD');
    (el.querySelector('[data-testid="incident-file"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(incidentApi['fileIssue']).toHaveBeenCalledWith('n1');
    expect(el.querySelector('[data-testid="incident-file"]')).toBeNull();
    expect(text('[data-testid="incident-issue"]')).toBe('Issue I7QK3M');

    const decisions = TestBed.inject(DecisionsStore);
    const open = vi.spyOn(decisions, 'open');
    (el.querySelector('[data-testid="ship-awaiting"] button') as HTMLButtonElement).click();
    expect(open).toHaveBeenCalledWith('d:3');
  });

  it('points to Settings → Environments when no project has any', async () => {
    deployApi['listEnvironments'].mockResolvedValue([]);
    TestBed.inject(FleetStore).projects.set([{ id: 'p1', sid: 'p1abcd', name: 'Factory', is_default: false, created_at: '' }]);
    const fixture = TestBed.createComponent(ShipViewComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    expect(deployApi['listEnvironments'].mock.calls).toEqual([['p1']]);
    await new Promise((r) => setTimeout(r, 0));
    expect(TestBed.inject(ShipStore).loaded()).toBe(true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="ship-empty"]')?.textContent).toContain('Settings → Environments');
  });
});
