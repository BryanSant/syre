import { describe, expect, it } from 'vitest';
import { credentialHelperCommand, deliveryChoicesFor, isHostedRepo, mirrorSummary, repoLocation } from './githost';

describe('githost', () => {
  it('knows hosted repos and offers them no PR delivery', () => {
    expect(isHostedRepo({ identity: 'hosted' })).toBe(true);
    expect(isHostedRepo({ identity: 'remote' })).toBe(false);
    expect(deliveryChoicesFor({ identity: 'hosted' }).map((o) => o.value)).toEqual([
      'direct',
      'keep_branch',
    ]);
    expect(deliveryChoicesFor({ identity: 'remote' }).map((o) => o.value)).toContain('pr_merge');
  });

  it('shows a hosted repo by its clone URL', () => {
    expect(
      repoLocation({
        identity: 'hosted',
        remote_url: '',
        clone_url: 'http://hub:8420/git/F/api.git',
      }),
    ).toBe('http://hub:8420/git/F/api.git');
    expect(repoLocation({ identity: 'remote', remote_url: 'https://github.com/o/r.git' })).toBe(
      'https://github.com/o/r.git',
    );
  });

  it('says where a mirror is and how far behind it is', () => {
    const now = Date.parse('2026-12-06T12:00:00Z');
    expect(
      mirrorSummary({ machine_id: 'm1', machine: 'box', state: 'synced', synced_at: '2026-12-06T11:55:00Z' }, now),
    ).toBe('Mirrored on box: in sync, 5 min ago');
    expect(
      mirrorSummary(
        { machine_id: 'm1', state: 'pending', requested_at: '2026-12-06T10:00:00Z', synced_at: '2026-12-05T10:00:00Z' },
        now,
      ),
    ).toBe('Mirrored on m1: catching up since 2 h ago (last in sync yesterday)');
    expect(mirrorSummary({ machine_id: 'm1', machine: 'box', state: 'failed', error: 'disk full' }, now)).toBe(
      'Mirrored on box: the last sync failed: disk full',
    );
  });

  it('builds the credential helper line for the hub', () => {
    expect(credentialHelperCommand('http://hub.example:8420/git/F/api.git')).toBe(
      "git config --global credential.http://hub.example:8420.helper '!syre git-credential'",
    );
    expect(credentialHelperCommand('not a url')).toBe('');
  });
});
