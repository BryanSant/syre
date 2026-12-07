import { describe, expect, it } from 'vitest';
import { credentialHelperCommand, deliveryChoicesFor, isHostedRepo, repoLocation } from './githost';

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

  it('builds the credential helper line for the hub', () => {
    expect(credentialHelperCommand('http://hub.example:8420/git/F/api.git')).toBe(
      "git config --global credential.http://hub.example:8420.helper '!syre git-credential'",
    );
    expect(credentialHelperCommand('not a url')).toBe('');
  });
});
