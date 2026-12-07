import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Project, Repo } from '../../core/models/syre.models';
import { deliveryChoicesFor } from '../githost/githost';
import { ProjectsDialog } from './ProjectsDialog';

const project: Project = { id: 'p1', sid: 'pp1', name: 'Syre', is_default: false, created_at: '' } as Project;

describe('ProjectsDialog: repos hosted by Syre', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.projectDiscovery, 'refresh').mockResolvedValue(undefined as never);
    app.fleet.upsertProject(project);
    flush();
  });

  afterEach(() => vi.restoreAllMocks());

  it('creates a hosted repo by name and shows its badge, clone URL and git sign-in line', async () => {
    const hosted: Repo = {
      id: 'r9',
      sid: 'rr9',
      project_ids: ['p1'],
      name: 'api',
      identity: 'hosted',
      remote_url: '',
      clone_url: 'http://hub.example:8420/git/Syre/api.git',
      created_at: '',
    };
    const create = vi.spyOn(app.api, 'createRepo').mockResolvedValue(hosted);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ProjectsDialog onClose={() => undefined} />
      </AppContext>
    ));

    screen.getByRole('button', { name: 'Add a repo to Syre' }).click();
    flush();
    (screen.getByTestId('repo-hosted-toggle') as HTMLInputElement).click();
    flush();
    const submit = screen.getByRole('button', { name: 'Add repo' }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    const nameInput = document.querySelector('input[name="name"]') as HTMLInputElement;
    nameInput.value = 'api';
    fireEvent.input(nameInput);
    const importInput = document.querySelector('input[name="import_url"]') as HTMLInputElement;
    importInput.value = 'https://github.com/acme/api.git';
    fireEvent.input(importInput);
    flush();
    expect(submit.disabled).toBe(false);
    submit.click();

    await waitFor(() => expect(screen.getByTestId('repo-hosted-badge-rr9')).toBeTruthy());
    expect(create).toHaveBeenCalledWith('p1', {
      hosted: true,
      name: 'api',
      default_branch: undefined,
      import_url: 'https://github.com/acme/api.git',
    });
    expect(screen.getByTestId('repo-location-rr9').textContent).toContain('http://hub.example:8420/git/Syre/api.git');
    expect(screen.getByTestId('repo-clone-help-rr9').textContent).toContain('!syre git-credential');
    expect(deliveryChoicesFor(hosted).map((o) => o.value)).toEqual(['direct', 'keep_branch']);
    unmount();
  });
});
