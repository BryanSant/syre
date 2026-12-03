import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ProjectDiscoveryClassifyResponse,
  ProjectDiscoveryResponse,
} from '../../core/models/discovery.models';
import { DEFAULT_PROJECT_ID } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../../core/state/project-discovery.store';
import { ProjectOnboardingModalComponent } from './project-onboarding-modal.component';

const sampleDiscovery: ProjectDiscoveryResponse = {
  workspace_roots: [
    { path: 'src', repos: 3, worker_ids: ['w1'], configured: false },
    { path: 'Documents/GitHub', repos: 1, worker_ids: ['w1'], configured: false },
  ],
  saved_workspace_roots: [],
  proposals: [
    {
      key: 'github.com/acme/billing-api',
      suggested_name: 'Billing API',
      summary: 'Payment service',
      remote_url: 'github.com/acme/billing-api',
      default_branch: 'main',
      paths: ['/home/dev/src/billing-api'],
      worker_ids: ['w1'],
    },
    {
      key: 'github.com/acme/billing-web',
      suggested_name: 'Billing Web',
      summary: 'Billing dashboard UI',
      remote_url: 'github.com/acme/billing-web',
      default_branch: 'develop',
      paths: ['/home/dev/src/billing-web'],
      worker_ids: ['w1'],
    },
    {
      key: 'github.com/acme/scratch',
      suggested_name: 'Scratch',
      remote_url: 'github.com/acme/scratch',
      paths: ['/home/dev/src/scratch'],
      worker_ids: ['w1'],
    },
  ],
  ignored: [],
  onboarding_recommended: true,
};

describe('ProjectOnboardingModalComponent', () => {
  let api: {
    getProjectDiscovery: ReturnType<typeof vi.fn>;
    applyProjectDiscovery: ReturnType<typeof vi.fn>;
    ignoreDiscoveredRepo: ReturnType<typeof vi.fn>;
    unignoreDiscoveredRepo: ReturnType<typeof vi.fn>;
    classifyProjectDiscovery: ReturnType<typeof vi.fn>;
  };
  let discovery: ProjectDiscoveryStore;
  let fleet: FleetStore;

  beforeEach(() => {
    sessionStorage.clear();
    api = {
      getProjectDiscovery: vi.fn().mockResolvedValue(sampleDiscovery),
      applyProjectDiscovery: vi.fn().mockResolvedValue({
        projects: [{ id: 'p-bill', sid: 'p-111', name: 'Billing', is_default: false, created_at: '' }],
        repos: [],
        ignored: 1,
        workspace_roots: ['src', 'Documents/GitHub', 'code'],
      }),
      ignoreDiscoveredRepo: vi.fn().mockResolvedValue({ ok: true, key: '' }),
      unignoreDiscoveredRepo: vi.fn().mockResolvedValue({ ok: true, key: '' }),
      classifyProjectDiscovery: vi.fn(),
    };
    TestBed.configureTestingModule({
      imports: [ProjectOnboardingModalComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    fleet = TestBed.inject(FleetStore);
    fleet.projects.set([{ id: DEFAULT_PROJECT_ID, sid: 'p-00000', name: 'Ad-hoc', is_default: true, created_at: '' }]);
    discovery = TestBed.inject(ProjectDiscoveryStore);
    discovery.data.set(sampleDiscovery);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    sessionStorage.clear();
  });

  it('walks through Step 1 roots and Step 2 inline merge + ignore + batch confirm', async () => {
    const fixture = TestBed.createComponent(ProjectOnboardingModalComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    // Step 1 shows inferred roots and allows adding a custom root.
    expect(fixture.nativeElement.textContent).toContain('~/src (3 repos)');
    comp.customRootInput.set('~/code');
    comp.addCustomRoot();
    fixture.detectChanges();
    expect(comp.selectedRoots()).toEqual(['src', 'Documents/GitHub', 'code']);

    // Advance to Step 2.
    comp.step.set(2);
    fixture.detectChanges();
    expect(comp.rows().length).toBe(3);

    // Merge billing-api and billing-web into "Billing", and uncheck scratch so it is ignored.
    comp.setRowProjectName(0, 'Billing');
    comp.setRowProjectName(1, 'Billing');
    comp.setRowIncluded(2, false);
    fixture.detectChanges();

    expect(comp.uniqueProjectCount()).toBe(1);
    const mergedBadges = fixture.nativeElement.querySelectorAll('[data-testid="merged-project-badge"]');
    expect(mergedBadges.length).toBe(2);

    await comp.confirm();
    expect(api.applyProjectDiscovery).toHaveBeenCalledTimes(1);
    const payload = api.applyProjectDiscovery.mock.calls[0][0];
    expect(payload.workspace_roots).toEqual(['src', 'Documents/GitHub', 'code']);
    expect(payload.items).toHaveLength(2);
    expect(payload.items[0].project_name).toBe('Billing');
    expect(payload.items[1].project_name).toBe('Billing');
    expect(payload.ignore).toEqual([
      {
        key: 'github.com/acme/scratch',
        remote_url: 'github.com/acme/scratch',
        path: '/home/dev/src/scratch',
      },
    ]);
  });

  it('Smart-group with AI updates proposal preview without mutating saved projects until confirm', async () => {
    const aiResp: ProjectDiscoveryClassifyResponse = {
      mode: 'ai',
      model: 'claude-haiku-4-5',
      effort: 'low',
      groups: [
        {
          project_name: 'Acme Billing',
          rationale: 'API and web dashboard for Acme billing',
          repos: [sampleDiscovery.proposals[0], sampleDiscovery.proposals[1]],
        },
        {
          project_name: 'Scratch',
          rationale: 'Standalone scratch repo',
          repos: [sampleDiscovery.proposals[2]],
        },
      ],
    };
    api.classifyProjectDiscovery.mockResolvedValueOnce(aiResp);

    const fixture = TestBed.createComponent(ProjectOnboardingModalComponent);
    fixture.componentRef.setInput('initialStep', 2);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    await comp.smartGroupWithAI();
    fixture.detectChanges();

    // Proposals updated in preview, rationale rendered, and apply NOT called yet.
    expect(api.classifyProjectDiscovery).toHaveBeenCalledTimes(1);
    expect(api.applyProjectDiscovery).not.toHaveBeenCalled();
    expect(comp.rows()[0].projectName).toBe('Acme Billing');
    expect(comp.rows()[1].projectName).toBe('Acme Billing');
    expect(comp.rows()[0].rationale).toBe('API and web dashboard for Acme billing');
    const notice = fixture.nativeElement.querySelector('[data-testid="ai-classify-notice"]') as HTMLElement;
    expect(notice.textContent).toContain('claude-haiku-4-5');
  });

  it('gracefully falls back to deterministic proposals when AI classifier is unavailable', async () => {
    api.classifyProjectDiscovery.mockResolvedValueOnce({
      mode: 'deterministic',
      fallback_reason: 'no classifier agent or model is configured',
      groups: [],
    });

    const fixture = TestBed.createComponent(ProjectOnboardingModalComponent);
    fixture.componentRef.setInput('initialStep', 2);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    await comp.smartGroupWithAI();
    fixture.detectChanges();

    expect(comp.rows()[0].projectName).toBe('Billing API');
    const notice = fixture.nativeElement.querySelector('[data-testid="ai-classify-notice"]') as HTMLElement;
    expect(notice.textContent).toContain('AI grouping unavailable');
    expect(api.applyProjectDiscovery).not.toHaveBeenCalled();
  });
});
