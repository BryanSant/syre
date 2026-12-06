import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DEFAULT_PROJECT_ID, Project, Repo } from '../../core/models/syre.models';
import { ApiClientService, ApiError } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../../core/state/project-discovery.store';
import { ProjectsDialogComponent, formatProjectError } from './projects-dialog.component';

const proj = (id: string, name: string, extra: Partial<Project> = {}): Project => ({
  id,
  sid: `p${id}`,
  name,
  is_default: false,
  created_at: '',
  ...extra,
});

const repo = (id: string, projectId: string, name: string, remoteUrl: string, projectIds?: string[]): Repo => ({
  id,
  sid: `r${id}`,
  project_ids: projectIds ?? [projectId],
  name,
  identity: 'remote', remote_url: remoteUrl,
  created_at: '',
});

describe('ProjectsDialogComponent', () => {
  let fleet: FleetStore;
  let api: {
    createProject: ReturnType<typeof vi.fn>;
    updateProject: ReturnType<typeof vi.fn>;
    createRepo: ReturnType<typeof vi.fn>;
    updateRepo: ReturnType<typeof vi.fn>;
    deleteRepo: ReturnType<typeof vi.fn>;
    getProjectDiscovery: ReturnType<typeof vi.fn>;
    applyProjectDiscovery: ReturnType<typeof vi.fn>;
    ignoreDiscoveredRepo: ReturnType<typeof vi.fn>;
    unignoreDiscoveredRepo: ReturnType<typeof vi.fn>;
  };

  beforeEach(() => {
    api = {
      createProject: vi.fn(),
      updateProject: vi.fn(),
      createRepo: vi.fn(),
      updateRepo: vi.fn(),
      deleteRepo: vi.fn(),
      getProjectDiscovery: vi.fn().mockResolvedValue({
        workspace_roots: [],
        saved_workspace_roots: [],
        proposals: [],
        ignored: [],
        onboarding_recommended: false,
      }),
      applyProjectDiscovery: vi.fn().mockResolvedValue({ projects: [], repos: [], ignored: 0, workspace_roots: [] }),
      ignoreDiscoveredRepo: vi.fn().mockResolvedValue({ ok: true, key: '' }),
      unignoreDiscoveredRepo: vi.fn().mockResolvedValue({ ok: true, key: '' }),
    };
    TestBed.configureTestingModule({
      imports: [ProjectsDialogComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    fleet = TestBed.inject(FleetStore);
    fleet.projects.set([
      proj(DEFAULT_PROJECT_ID, 'Ad-hoc', { is_default: true }),
      proj('p1', 'Syre'),
      proj('p2', 'Billing'),
    ]);
  });

  afterEach(() => TestBed.resetTestingModule());

  it('labels the default project as built-in', () => {
    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    fixture.detectChanges();
    const adHocHeading = fixture.nativeElement.querySelector('li[data-project="Ad-hoc"] h3') as HTMLElement;
    expect(adHocHeading.textContent).toContain('built-in');
    expect(adHocHeading.textContent).not.toContain('default');
  });

  it('renders a clear error when creating a project hits 409 Conflict', async () => {
    api.createProject.mockRejectedValueOnce(new ApiError('duplicate record: project "Syre" already exists', 409));
    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    comp.startForm('project', '');
    comp.name.set('Syre');
    await comp.submit();
    fixture.detectChanges();

    const alert = fixture.nativeElement.querySelector('[role="alert"]') as HTMLElement;
    expect(alert?.textContent?.trim()).toBe('Project "Syre" already exists');
    expect(comp.form()).toBe('project');
  });

  it('formats 409 Conflict errors cleanly for create and rename', () => {
    expect(formatProjectError(new ApiError('duplicate record: project "Syre" already exists', 409), 'Could not save', 'Syre')).toBe(
      'Project "Syre" already exists',
    );
    expect(formatProjectError(new ApiError('HTTP 409', 409), 'Could not save', 'Syre')).toBe(
      'A project named "Syre" already exists.',
    );
    expect(formatProjectError(new ApiError('HTTP 409', 409), 'Could not save')).toBe(
      'A project with that name already exists.',
    );
  });

  it('shows a shared badge for repos linked to >1 project and allows attaching an existing repo', async () => {
    const rShared = repo('r1', 'p1', 'shared-lib', 'https://github.com/acme/shared.git', ['p1', 'p2']);
    const rSolo = repo('r2', 'p1', 'syre-core', 'https://github.com/acme/syre.git', ['p1']);
    fleet.repos.set([rShared, rSolo]);

    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    // Shared repo renders under both p1 and p2 with a "shared" badge; solo repo has no badge.
    expect(comp.reposOf('p1').map((r) => r.id)).toEqual(['r1', 'r2']);
    expect(comp.reposOf('p2').map((r) => r.id)).toEqual(['r1']);
    const badges = fixture.nativeElement.querySelectorAll('[data-testid="repo-shared-badge"]');
    expect(badges.length).toBe(2);

    // Attach r2 to p2 via picker.
    expect(comp.attachableRepos('p2').map((r) => r.id)).toEqual(['r2']);
    const updatedR2 = { ...rSolo, project_ids: ['p1', 'p2'] };
    api.createRepo.mockResolvedValueOnce(updatedR2);

    comp.startForm('repo', 'p2');
    comp.attachRepoId.set('r2');
    await comp.submit();

    expect(api.createRepo).toHaveBeenCalledWith('p2', { repo_id: 'r2' });
    expect(comp.reposOf('p2').map((r) => r.id)).toEqual(['r1', 'r2']);
  });

  it('creates a repo hosted by Syre and offers it no PR delivery', async () => {
    const hosted: Repo = {
      ...repo('r9', 'p1', 'api', ''),
      identity: 'hosted',
      clone_url: 'http://hub.example:8420/git/Syre/api.git',
    };
    api.createRepo.mockResolvedValueOnce(hosted);
    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    comp.startForm('repo', 'p1');
    comp.hosted.set(true);
    expect(comp.canSubmitRepo()).toBe(false);
    comp.name.set('api');
    comp.importUrl.set('https://github.com/acme/api.git');
    expect(comp.canSubmitRepo()).toBe(true);
    await comp.submit();
    fixture.detectChanges();

    expect(api.createRepo).toHaveBeenCalledWith('p1', {
      hosted: true,
      name: 'api',
      default_branch: undefined,
      import_url: 'https://github.com/acme/api.git',
    });
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="repo-hosted-badge-rr9"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="repo-location-rr9"]')?.textContent).toContain('http://hub.example:8420/git/Syre/api.git');
    expect(el.querySelector('[data-testid="repo-clone-help-rr9"]')?.textContent).toContain('!syre git-credential');
    expect(comp.repoDeliveryChoices(hosted).map((o) => o.value)).toEqual(['direct', 'keep_branch']);
  });

  it('detaches a shared repo from one project without removing it from other projects', async () => {
    const rShared = repo('r1', 'p1', 'shared-lib', 'https://github.com/acme/shared.git', ['p1', 'p2']);
    fleet.repos.set([rShared]);

    const p2 = fleet.projects().find((p) => p.id === 'p2')!;
    const afterDetach = { ...rShared, project_ids: ['p1'] };
    api.deleteRepo.mockResolvedValueOnce({ ok: true, id: 'r1', deleted: false, repo: afterDetach });

    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    await comp.deleteRepo(p2, rShared);

    expect(api.deleteRepo).toHaveBeenCalledWith('p2', 'r1');
    expect(comp.reposOf('p1').map((r) => r.id)).toEqual(['r1']);
    expect(comp.reposOf('p2')).toEqual([]);
  });

  it('surfaces ongoing discovered repo suggestions with add, new project, ignore, and restore', async () => {
    const discovery = TestBed.inject(ProjectDiscoveryStore);
    const prop = {
      key: 'github.com/acme/payments',
      suggested_name: 'Payments',
      summary: 'Payment gateway',
      remote_url: 'github.com/acme/payments',
      default_branch: 'main',
      paths: ['/src/payments'],
      worker_ids: ['w1'],
    };
    const discResp = {
      workspace_roots: [{ path: 'src', repos: 1, worker_ids: ['w1'], configured: true }],
      saved_workspace_roots: ['src'],
      proposals: [prop],
      ignored: [{ key: 'github.com/acme/old', remote_url: 'github.com/acme/old', created_at: '' }],
      onboarding_recommended: false,
    };
    api.getProjectDiscovery.mockResolvedValue(discResp);
    discovery.data.set(discResp);

    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    expect(fixture.nativeElement.querySelector('[data-testid="discovered-repos-section"]')).toBeTruthy();
    expect(fixture.nativeElement.querySelector('[data-testid="projects-smart-group-ai"]')).toBeTruthy();
    expect(fixture.nativeElement.querySelector('[data-testid="ignored-repos-section"]')).toBeTruthy();

    // Add to existing project.
    comp.setTargetProject(prop.key, 'p2');
    await comp.addDiscoveredToProject(prop);
    expect(api.applyProjectDiscovery).toHaveBeenCalledWith({
      items: [
        {
          project_id: 'p2',
          repo_name: 'Payments',
          remote_url: 'github.com/acme/payments',
          default_branch: 'main',
          path: '/src/payments',
        },
      ],
    });

    // Ignore discovered repo.
    await comp.ignoreDiscovered(prop);
    expect(api.ignoreDiscoveredRepo).toHaveBeenCalledWith({
      key: prop.key,
      remote_url: prop.remote_url,
      path: '/src/payments',
    });

    // Restore ignored repo.
    await comp.unignoreRepo('github.com/acme/old');
    expect(api.unignoreDiscoveredRepo).toHaveBeenCalledWith('github.com/acme/old');
  });

  it("edits a repo's hub-stored pipeline and shows the parser's error", async () => {
    const r = repo('r1', 'p1', 'upstream-lib', 'https://github.com/other/lib.git');
    fleet.repos.set([r]);
    const p1 = fleet.projects().find((p) => p.id === 'p1')!;
    const fixture = TestBed.createComponent(ProjectsDialogComponent);
    const comp = fixture.componentInstance;
    fixture.detectChanges();

    const summary = fixture.nativeElement.querySelector('[data-testid="repo-pipeline-rr1"] summary') as HTMLElement;
    expect(summary.textContent).toContain('.syre/pipeline.toml');
    expect(comp.pipelineDirty(r)).toBe(false);

    const text = '[[step]]\nname = "test"\nrun = "make check"\n';
    comp.setPipelineDraft(r, text);
    expect(comp.pipelineDirty(r)).toBe(true);
    api.updateRepo.mockRejectedValueOnce(new ApiError('invalid pipeline: step "test" has an empty run', 400));
    await comp.saveRepoPipeline(p1, r);
    fixture.detectChanges();
    expect((fixture.nativeElement.querySelector('[role="alert"]') as HTMLElement).textContent).toContain('empty run');
    expect(comp.pipelineDirty(r)).toBe(true);

    api.updateRepo.mockResolvedValueOnce({ ...r, pipeline: text });
    await comp.saveRepoPipeline(p1, r);
    fixture.detectChanges();
    expect(api.updateRepo).toHaveBeenLastCalledWith('p1', 'r1', { pipeline: text });
    const saved = fleet.repos().find((x) => x.id === 'r1')!;
    expect(saved.pipeline).toBe(text);
    expect(comp.pipelineDirty(saved)).toBe(false);
    expect((fixture.nativeElement.querySelector('[data-testid="repo-pipeline-rr1"] summary') as HTMLElement).textContent).toContain('stored in Syre');
  });
});
