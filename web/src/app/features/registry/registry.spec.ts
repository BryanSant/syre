import { TestBed } from '@angular/core/testing';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { Project } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { RegistryDialogComponent } from './registry-dialog.component';
import { RegistryProject, pullCommand, registryHost, shortDigest } from './registry.models';

const digest = 'sha256:' + 'ab12'.repeat(16);

const view: RegistryProject = {
  project_id: 'p1',
  key: 'factory',
  repositories: [
    {
      id: 'rep1',
      project_id: 'p1',
      name: 'factory/api',
      path: 'api',
      updated_at: '',
      tags: [
        { name: 'v1', digest, media_type: 'application/vnd.oci.image.manifest.v1+json', size: 2048, updated_at: '' },
        { name: 'v2', digest, media_type: 'application/vnd.oci.image.manifest.v1+json', size: 2048, updated_at: '' },
      ],
    },
  ],
};

describe('registry helpers', () => {
  it('names images on the hub the browser uses', () => {
    expect(registryHost({ host: 'hub.example:8420' })).toBe('hub.example:8420');
    expect(pullCommand('hub.example:8420', view.repositories[0], view.repositories[0].tags[0])).toBe('docker pull hub.example:8420/factory/api:v1');
    expect(shortDigest(digest)).toBe('ab12ab12ab12');
  });
});

describe('registry dialog', () => {
  let request: ReturnType<typeof vi.fn>;
  let confirm: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    request = vi.fn();
    confirm = vi.fn().mockResolvedValue(true);
    TestBed.configureTestingModule({
      providers: [
        { provide: ApiClientService, useValue: { request } },
        { provide: ConfirmDialogService, useValue: { confirm } },
      ],
    });
  });

  async function open(): Promise<{ el: HTMLElement; c: RegistryDialogComponent; detect: () => void }> {
    const fixture = TestBed.createComponent(RegistryDialogComponent);
    fixture.componentRef.setInput('project', { id: 'p1', sid: 'pabc', name: 'Factory' } as Project);
    fixture.detectChanges(); // ngOnInit loads
    await new Promise((r) => setTimeout(r));
    fixture.detectChanges();
    return { el: fixture.nativeElement, c: fixture.componentInstance, detect: () => fixture.detectChanges() };
  }

  it('lists repositories with tags, digests, sizes and pull commands, and deletes a tag', async () => {
    let current = structuredClone(view);
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects/p1/registry') return current;
      if (path === '/api/registry/repositories/rep1/tags/v1' && init?.method === 'DELETE') {
        current = { ...current, repositories: [{ ...current.repositories[0], tags: current.repositories[0].tags.slice(1) }] };
        return { ok: true };
      }
      throw new Error('unexpected ' + path);
    });
    const { el, c, detect } = await open();
    const v1 = el.querySelector('[data-testid="registry-tag-factory/api:v1"]');
    expect(v1?.textContent).toContain('ab12ab12ab12');
    expect(v1?.textContent).toContain('2.0 KB');
    expect(v1?.textContent).toContain(`docker pull ${location.host}/factory/api:v1`);

    await c.deleteTag(c.view()!.repositories[0], c.view()!.repositories[0].tags[0]);
    detect();
    expect(confirm).toHaveBeenCalled();
    expect(el.querySelector('[data-testid="registry-tag-factory/api:v1"]')).toBeNull();
    expect(el.querySelector('[data-testid="registry-tag-factory/api:v2"]')).not.toBeNull();
  });

  it('says how to push when the project has no images', async () => {
    request.mockResolvedValue({ project_id: 'p1', key: 'factory', repositories: [] });
    const { el } = await open();
    expect(el.querySelector('[data-testid="registry-empty"]')?.textContent).toContain(`docker login ${location.host}`);
  });
});
