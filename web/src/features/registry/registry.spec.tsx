import { render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Project } from '../../core/models/syre.models';
import { gcText, registryText } from '../../layout/StorageSettings';
import { RegistryDialog } from './RegistryDialog';
import { type RegistryProject, pullCommand, registryHost } from './registry.models';
import { shortDigest } from '../../shared/digest';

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
    expect(pullCommand('hub.example:8420', view.repositories[0], view.repositories[0].tags[0])).toBe(
      'docker pull hub.example:8420/factory/api:v1',
    );
    expect(shortDigest(digest)).toBe('sha256:ab12ab12ab12');
  });

  it('says the registry size and the blob collector run in Storage', () => {
    expect(registryText({ repositories: 2, tags: 1, manifests: 3, blobs: 9, bytes: 1 })).toBe(
      '2 repositories, 1 tag, 3 manifests',
    );
    expect(
      gcText({ at: new Date().toISOString(), marked: 12, swept: 4, freed_bytes: 5 * 1024 * 1024, duration_ms: 3 }),
    ).toContain('12 in use, 4 unused blobs deleted (5.0 MB)');
    expect(gcText(undefined)).toContain('none has run since the hub started');
  });
});

describe('registry dialog', () => {
  let app: AppContainer;
  let request: ReturnType<typeof vi.fn>;
  const project = { id: 'p1', sid: 'pabc', name: 'Factory' } as Project;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    request = vi.fn();
    vi.spyOn(app.api, 'request').mockImplementation(request as never);
    vi.spyOn(app.confirmDialog, 'confirm').mockResolvedValue(true);
  });

  afterEach(() => vi.restoreAllMocks());

  const open = () =>
    render(() => (
      <AppContext value={app}>
        <RegistryDialog project={project} onClose={() => undefined} />
      </AppContext>
    ));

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
    const { unmount } = open();
    const v1 = await screen.findByTestId('registry-tag-factory/api:v1');
    expect(v1.textContent).toContain('ab12ab12ab12');
    expect(v1.textContent).toContain('2.0 KB');
    expect(v1.textContent).toContain(`docker pull ${location.host}/factory/api:v1`);

    screen.getByTestId('registry-delete-factory/api:v1').click();
    await waitFor(() => expect(screen.queryByTestId('registry-tag-factory/api:v1')).toBeNull());
    expect(app.confirmDialog.confirm).toHaveBeenCalled();
    expect(screen.getByTestId('registry-tag-factory/api:v2')).toBeTruthy();
    unmount();
  });

  it('says how to push when the project has no images', async () => {
    request.mockResolvedValue({ project_id: 'p1', key: 'factory', repositories: [] });
    const { unmount } = open();
    expect((await screen.findByTestId('registry-empty')).textContent).toContain(`docker login ${location.host}`);
    unmount();
  });
});
