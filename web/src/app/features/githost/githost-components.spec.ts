import { TestBed } from '@angular/core/testing';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { Repo, Worker } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { GitSshKeysComponent } from './git-ssh-keys.component';
import { RepoGitComponent } from './repo-git.component';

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
  let request: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    request = vi.fn();
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: { request } }] });
  });

  it('shows the SSH server, lists keys, adds and removes one', async () => {
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/git/ssh') return { enabled: true, port: 2222, fingerprint: 'SHA256:host' };
      if (path === '/api/git/ssh-keys' && !init) return { keys: [{ id: 'k1', name: 'laptop', public_key: 'ssh-ed25519 A', fingerprint: 'SHA256:k1', created_at: '' }] };
      if (path === '/api/git/ssh-keys' && init?.method === 'POST') {
        expect(JSON.parse(init.body as string)).toEqual({ name: '', public_key: 'ssh-ed25519 B me@desk' });
        return { id: 'k2', name: 'me@desk', public_key: 'ssh-ed25519 B', fingerprint: 'SHA256:k2', created_at: '' };
      }
      if (path === '/api/git/ssh-keys/k1' && init?.method === 'DELETE') return {};
      throw new Error('unexpected ' + path);
    });
    const fixture = TestBed.createComponent(GitSshKeysComponent);
    fixture.detectChanges(); // ngOnInit loads
    await new Promise((r) => setTimeout(r));
    fixture.detectChanges();
    const el: HTMLElement = fixture.nativeElement;
    expect(el.querySelector('[data-testid="git-ssh-on"]')?.textContent).toContain('SHA256:host');
    expect(el.querySelector('[data-ssh-key="SHA256:k1"]')).not.toBeNull();

    const c = fixture.componentInstance;
    c.draftKey.set('ssh-ed25519 B me@desk');
    await c.add();
    await c.remove(c.keys()[0]);
    expect(c.keys().map((k) => k.id)).toEqual(['k2']);
  });

  it('says how to turn SSH on when it is off', async () => {
    request.mockImplementation(async (path: string) => (path === '/api/git/ssh' ? { enabled: false } : { keys: [] }));
    const fixture = TestBed.createComponent(GitSshKeysComponent);
    fixture.detectChanges(); // ngOnInit loads
    await new Promise((r) => setTimeout(r));
    fixture.detectChanges();
    expect((fixture.nativeElement as HTMLElement).querySelector('[data-testid="git-ssh-off"]')?.textContent).toContain('ssh_listen');
  });

  it('shows a hosted repo SSH URL and mirrors it to a machine', async () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.workers.set([{ id: 'm1', sid: 'mabc', name: 'box' } as Worker]);
    fleet.repos.set([hosted]);
    request.mockResolvedValue({ mirror: { machine_id: 'm1', machine: 'box', state: 'pending' } });
    const fixture = TestBed.createComponent(RepoGitComponent);
    fixture.componentRef.setInput('repo', hosted);
    fixture.detectChanges();
    const el: HTMLElement = fixture.nativeElement;
    expect(el.querySelector('[data-testid="repo-ssh-url-rabc"]')?.textContent).toContain('git clone ssh://hub:2222/F/api.git');

    await fixture.componentInstance.setMirror('m1');
    expect(request).toHaveBeenCalledWith('/api/git/repos/r1/mirror', { method: 'PUT', body: JSON.stringify({ machine: 'm1' }) });
    const updated = fleet.repos().find((r) => r.id === 'r1');
    expect(updated?.mirror?.state).toBe('pending');
    fixture.componentRef.setInput('repo', updated);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="repo-mirror-state-rabc"]')?.textContent).toContain('Mirrored on box: catching up');
  });
});
