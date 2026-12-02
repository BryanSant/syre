import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DEFAULT_PROJECT_ID, Project } from '../../core/models/syre.models';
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

describe('ProjectsDialogComponent', () => {
  let fleet: FleetStore;
  let api: { createProject: ReturnType<typeof vi.fn>; updateProject: ReturnType<typeof vi.fn> };

  beforeEach(() => {
    api = {
      createProject: vi.fn(),
      updateProject: vi.fn(),
    };
    TestBed.configureTestingModule({
      imports: [ProjectsDialogComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    fleet = TestBed.inject(FleetStore);
    fleet.projects.set([
      proj(DEFAULT_PROJECT_ID, 'Ad-hoc', { is_default: true }),
      proj('p1', 'Syre'),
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
});
