import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Repo, Worker } from '../../core/models/syre.models';
import { GitSshKeys } from './GitSshKeys';
import { RepoGit } from './RepoGit';

const hosted: Repo = {
  id: 'r1',
  sid: 'rabc',
  project_ids: ['p1'],
  name: 'api',
  identity: 'hosted',
  remote_url: '',
  clone_url: 'http://hub:8420/git/F/api.git',
  ssh_url: 'ssh://hub:2222/F/api.git',
  created_at: '',
};

describe('git host components', () => {
  let app: AppContainer;
  let request: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    request = vi.fn();
    vi.spyOn(app.api, 'request').mockImplementation(request as never);
  });

  afterEach(() => vi.restoreAllMocks());

  it('shows the SSH server, lists keys, adds and removes one', async () => {
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/git/ssh') return { enabled: true, port: 2222, fingerprint: 'SHA256:host' };
      if (path === '/api/git/ssh-keys' && !init)
        return { keys: [{ id: 'k1', name: 'laptop', public_key: 'ssh-ed25519 A', fingerprint: 'SHA256:k1', created_at: '' }] };
      if (path === '/api/git/ssh-keys' && init?.method === 'POST') {
        expect(JSON.parse(init.body as string)).toEqual({ name: '', public_key: 'ssh-ed25519 B me@desk' });
        return { id: 'k2', name: 'me@desk', public_key: 'ssh-ed25519 B', fingerprint: 'SHA256:k2', created_at: '' };
      }
      if (path === '/api/git/ssh-keys/k1' && init?.method === 'DELETE') return {};
      throw new Error('unexpected ' + path);
    });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <GitSshKeys />
      </AppContext>
    ));
    await waitFor(() => expect(screen.getByTestId('git-ssh-on').textContent).toContain('SHA256:host'));
    expect(document.querySelector('[data-ssh-key="SHA256:k1"]')).not.toBeNull();

    const textarea = document.querySelector('textarea[name="public_key"]') as HTMLTextAreaElement;
    textarea.value = 'ssh-ed25519 B me@desk';
    fireEvent.input(textarea);
    flush();
    screen.getByRole('button', { name: 'Add key' }).click();
    await waitFor(() => expect(document.querySelector('[data-ssh-key="SHA256:k2"]')).not.toBeNull());
    screen.getByRole('button', { name: 'Remove SSH key laptop' }).click();
    await waitFor(() => expect(document.querySelector('[data-ssh-key="SHA256:k1"]')).toBeNull());
    expect(document.querySelectorAll('[data-ssh-key]')).toHaveLength(1);
    unmount();
  });

  it('says how to turn SSH on when it is off', async () => {
    request.mockImplementation(async (path: string) => (path === '/api/git/ssh' ? { enabled: false } : { keys: [] }));
    const { unmount } = render(() => (
      <AppContext value={app}>
        <GitSshKeys />
      </AppContext>
    ));
    await waitFor(() => expect(screen.getByTestId('git-ssh-off').textContent).toContain('ssh_listen'));
    unmount();
  });

  it('shows a hosted repo SSH URL and mirrors it to a machine', async () => {
    app.fleet.upsertWorker({ id: 'm1', sid: 'mabc', name: 'box' } as Worker);
    app.fleet.upsertRepo(hosted);
    flush();
    request.mockResolvedValue({ mirror: { machine_id: 'm1', machine: 'box', state: 'pending' } });
    const repo = () => app.fleet.repos().find((r) => r.id === 'r1') ?? hosted;
    const { unmount } = render(() => (
      <AppContext value={app}>
        <RepoGit repo={repo()} />
      </AppContext>
    ));
    expect(screen.getByTestId('repo-ssh-url-rabc').textContent).toContain('git clone ssh://hub:2222/F/api.git');

    const select = screen.getByTestId('repo-mirror-rabc') as HTMLSelectElement;
    select.value = 'm1';
    fireEvent.change(select);
    await waitFor(() =>
      expect(screen.getByTestId('repo-mirror-state-rabc').textContent).toContain('Mirrored on box: catching up'),
    );
    expect(request).toHaveBeenCalledWith('/api/git/repos/r1/mirror', { method: 'PUT', body: JSON.stringify({ machine: 'm1' }) });
    unmount();
  });
});
