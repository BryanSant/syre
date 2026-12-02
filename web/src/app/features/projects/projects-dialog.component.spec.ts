import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DEFAULT_PROJECT_ID, Project, Repo } from '../../core/models/syre.models';
import { ApiClientService, ApiError } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectsDialogComponent, formatProjectError } from './projects-dialog.component';

const proj = (id: string, name: string, extra: Partial<Project> = {}): Project => ({
  id,
  sid: `p-${id}`,
  name,
  is_default: false,
  created_at: '',
  ...extra,
});

const repo = (id: string, projectId: string, name: string, remoteUrl: string, projectIds?: string[]): Repo => ({
  id,
  sid: `r-${id}`,
  project_id: projectId,
  project_ids: projectIds ?? [projectId],
  name,
  remote_url: remoteUrl,
  created_at: '',
});

describe('ProjectsDialogComponent', () => {
  let fleet: FleetStore;
  let api: {
    createProject: ReturnType<typeof vi.fn>;
    updateProject: ReturnType<typeof vi.fn>;
    createRepo: ReturnType<typeof vi.fn>;
    deleteRepo: ReturnType<typeof vi.fn>;
  };

  beforeEach(() => {
    api = {
      createProject: vi.fn(),
      updateProject: vi.fn(),
      createRepo: vi.fn(),
      deleteRepo: vi.fn(),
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
});
