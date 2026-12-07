import { describe, expect, it } from 'vitest';
import type { Issue, Task } from '../../core/models/syre.models';
import { resolveSidRoute } from '../../core/routing/sid-links';
import { blobBackendText } from '../../layout/StorageSettings';
import { isPrepareFailure, prepareFailures, prepareRunText } from '../checkout/checkout-prep';
import {
  type ExternalState,
  type GitOps,
  argoHealthTone,
  argoSyncTone,
  checksStateTone,
  commitUrl,
  externalStateLabel,
  externalStateTone,
  gitopsErrors,
  gitopsInput,
  gitopsSummary,
} from '../deploy/deploy.models';
import {
  type ExternalRegistry,
  credentialInputOf,
  emptyCredentialForm,
  kindOfHost,
  pushStateTone,
  validateCredential,
} from '../registry/registry.models';
import { configInput, tokenHost, trackerSummary, validateConfig } from '../tracker/tracker.models';

describe('gitops environments', () => {
  const g: GitOps = { repo: ' deploy ', branch: ' main ', path: '', edits: [{ rule: 'kustomize', service: ' api ', file: '', name: '', repository: ' ghcr.io/acme/api ' }] };

  it('checks a manifests repo, branch, edits and Argo CD', () => {
    expect(gitopsErrors(g)).toEqual({});
    expect(gitopsErrors({ ...g, url: 'https://github.com/acme/deploy.git' }).source).toContain('one of them');
    expect(gitopsErrors({ ...g, repo: '', url: 'git@github.com:acme/deploy.git' }).source).toContain('http(s)');
    expect(gitopsErrors({ ...g, branch: '' }).branch).toBeDefined();
    expect(gitopsErrors({ ...g, edits: [] }).edits).toBeDefined();
    expect(gitopsErrors({ ...g, edits: [{ rule: 'yaml', service: 'api', file: 'values.yaml' }] }).edits).toContain('key path');
    expect(gitopsErrors({ ...g, argocd: { url: 'https://argo', application: '', secret_set: 'argo' } }).argocd).toContain('ARGOCD_AUTH_TOKEN');
  });

  it('sends what the hub takes: trimmed, empty optionals out, a yaml key only for yaml', () => {
    expect(gitopsInput(g)).toEqual({ repo: 'deploy', branch: 'main', edits: [{ rule: 'kustomize', service: 'api', repository: 'ghcr.io/acme/api' }] });
    const y = gitopsInput({ url: 'https://h/x.git', branch: 'b', edits: [{ rule: 'yaml', service: 's', file: 'v.yaml', key: 'image.tag', name: 'n' }], argocd: { url: 'https://a', application: 'app', secret_set: 'argo', timeout_ms: 300_000 } });
    expect(y).toEqual({ url: 'https://h/x.git', branch: 'b', edits: [{ rule: 'yaml', service: 's', file: 'v.yaml', key: 'image.tag' }], argocd: { url: 'https://a', application: 'app', secret_set: 'argo', timeout_ms: 300_000 } });
    expect(gitopsSummary({ repo: 'deploy', branch: 'main', path: '/apps/api', edits: [] })).toBe('gitops → deploy@main /apps/api');
    expect(gitopsSummary({ url: 'https://github.com/acme/deploy.git', branch: 'prod', edits: [] })).toBe('gitops → github.com/acme/deploy@prod');
  });

  it('links a manifests commit on its forge, and never a hosted repo or a bad URL', () => {
    const sha = '1a2b3c4d5e6f7a8b9c0d';
    expect(commitUrl('https://github.com/acme/deploy.git', sha)).toBe(`https://github.com/acme/deploy/commit/${sha}`);
    expect(commitUrl('git@gitlab.com:acme/deploy.git', sha)).toBe(`https://gitlab.com/acme/deploy/-/commit/${sha}`);
    expect(commitUrl('https://bitbucket.org/acme/deploy', sha)).toBe(`https://bitbucket.org/acme/deploy/commits/${sha}`);
    expect(commitUrl('', sha)).toBeUndefined();
    expect(commitUrl('javascript:alert(1)//x/y', sha)).toBeUndefined();
    expect(commitUrl('https://github.com/acme/deploy', 'not a sha')).toBeUndefined();
  });

  it('maps Argo CD and external CI states to tones', () => {
    expect((['Synced', 'OutOfSync', 'Unknown'] as const).map(argoSyncTone)).toEqual(['ok', 'waiting', 'muted']);
    expect((['Healthy', 'Progressing', 'Degraded', 'Suspended', 'Missing', 'Unknown'] as const).map(argoHealthTone)).toEqual([
      'ok',
      'active',
      'bad',
      'waiting',
      'bad',
      'muted',
    ]);
    const states: ExternalState[] = ['', 'none', 'pending', 'passed', 'failed', 'unknown'];
    expect(states.map(externalStateTone)).toEqual(['muted', 'waiting', 'active', 'ok', 'bad', 'waiting']);
    expect(externalStateLabel('')).toBe('');
    expect(externalStateLabel('passed')).toBe('external CI passed');
    expect((['none', 'pending', 'passed', 'failed'] as const).map(checksStateTone)).toEqual(['muted', 'active', 'ok', 'bad']);
  });
});

describe('external registries', () => {
  it('knows a registry by its host', () => {
    expect(kindOfHost('ghcr.io')).toBe('ghcr');
    expect(kindOfHost('docker.io')).toBe('dockerhub');
    expect(kindOfHost('123456789012.dkr.ecr.eu-west-1.amazonaws.com')).toBe('ecr');
    expect(kindOfHost('europe-docker.pkg.dev')).toBe('gar');
    expect(kindOfHost('registry.example.com')).toBeUndefined();
  });

  it('asks for what each kind needs, and keeps a stored secret when left empty', () => {
    expect(validateCredential({ ...emptyCredentialForm('dockerhub') })).toMatchObject({ username: expect.any(String), token: expect.any(String) });
    const stored = { host: 'docker.io', kind: 'dockerhub', has_secret: true } as ExternalRegistry;
    expect(validateCredential({ ...emptyCredentialForm('dockerhub'), username: 'me' }, stored)).toEqual({});
    expect(validateCredential({ ...emptyCredentialForm('ecr'), host: 'registry.example.com' }).region).toBeDefined();
    expect(validateCredential({ ...emptyCredentialForm('ecr'), host: '1.dkr.ecr.us-east-1.amazonaws.com', fromEnvironment: true })).toEqual({});
    expect(validateCredential({ ...emptyCredentialForm('gar'), host: 'gcr.io', serviceAccountJson: '{"type":"service_account"}' }).serviceAccountJson).toContain('client_email');
    expect(validateCredential({ ...emptyCredentialForm('ghcr') })).toEqual({});
  });

  it('sends the kind’s fields only, and a secret only when typed', () => {
    expect(credentialInputOf({ ...emptyCredentialForm('dockerhub'), username: ' me ', token: '' })).toEqual({ kind: 'dockerhub', username: 'me' });
    expect(credentialInputOf({ ...emptyCredentialForm('ecr'), accessKeyId: 'AKIA', secretAccessKey: 's', region: 'us-east-1', token: 'ignored' })).toEqual({
      kind: 'ecr',
      region: 'us-east-1',
      access_key_id: 'AKIA',
      secret_access_key: 's',
    });
    expect(credentialInputOf({ ...emptyCredentialForm('gar'), fromEnvironment: true, serviceAccountJson: '{}' })).toEqual({ kind: 'gar', from_environment: true });
    expect((['queued', 'pushing', 'pushed', 'failed'] as const).map(pushStateTone)).toEqual(['waiting', 'active', 'ok', 'bad']);
  });
});

describe('trackers', () => {
  it('checks each kind’s required fields and sends only what is set', () => {
    expect(validateConfig('github_issues', {})).toEqual({ repo: 'Repository is required.' });
    expect(validateConfig('github_issues', { repo: 'not a repo' }).repo).toBe('owner/name.');
    expect(validateConfig('jira', { site: 'acme', project: 'PLAT' }).site).toBeDefined();
    expect(validateConfig('linear', { team: 'ENG', api_url: 'ftp://x' }).api_url).toBeDefined();
    expect(configInput('github_issues', { repo: ' acme/api ', host: '', ready_label: 'go' })).toEqual({ repo: 'acme/api', ready_label: 'go' });
  });

  it('names the host whose stored token a tracker reads', () => {
    expect(tokenHost('github_issues', { repo: 'a/b' })).toBe('github.com');
    expect(tokenHost('github_issues', { repo: 'a/b', host: 'ghe.acme.com' })).toBe('ghe.acme.com');
    expect(tokenHost('linear', { team: 'ENG' })).toBe('api.linear.app');
    expect(tokenHost('jira', { site: 'https://acme.atlassian.net', project: 'P' })).toBe('acme.atlassian.net');
    expect(tokenHost('ka', { store_url: 'x', project: 'y' })).toBe('');
    expect(trackerSummary({ id: 't', project_id: 'p', kind: 'jira', config_json: '{"site":"https://a","project":"P"}', enabled: true, created_at: '' })).toBe(
      'P on https://a',
    );
  });
});

describe('checkout prep', () => {
  const issue = (id: string, status: Issue['status']) => ({ id, sid: 'i' + id, title: 'Fix ' + id, status }) as Issue;
  const task = (id: string, issueId: string, created: string, digest?: object) =>
    ({ id, sid: 't' + id, issue_id: issueId, created_at: created, digest_json: digest ? JSON.stringify(digest) : undefined }) as Task;

  it('finds the issues escalated because their latest run failed in checkout prep', () => {
    const prep = { status: 'failed', machine: 'box', failure: { category: 'prepare', tail: ['npm ci', 'ERR! missing lockfile'] } };
    const list = prepareFailures(
      [issue('1', 'awaiting_decision'), issue('2', 'awaiting_decision'), issue('3', 'running')],
      [
        task('a', '1', '2026-12-07T10:00:00Z', { status: 'failed', failure: { category: 'verify' } }),
        task('b', '1', '2026-12-07T11:00:00Z', prep),
        task('c', '2', '2026-12-07T11:00:00Z', { status: 'failed', failure: { category: 'verify' } }),
        task('d', '3', '2026-12-07T11:00:00Z', prep),
      ],
    );
    expect(list.map((f) => [f.issue.id, f.task.id, f.machine])).toEqual([['1', 'b', 'box']]);
    expect(list[0].tail).toEqual(['npm ci', 'ERR! missing lockfile']);
    expect(isPrepareFailure(null)).toBe(false);
  });

  it('says how a prepare script ran', () => {
    expect(prepareRunText({ exit: 0, duration_ms: 1400 })).toBe('passed in 1.4s');
    expect(prepareRunText({ exit: 2, duration_ms: 1400 })).toBe('exit 2 after 1.4s');
    expect(prepareRunText({ exit: -1, timed_out: true, duration_ms: 30_000 })).toBe('timed out after 30s');
  });
});

describe('ops links and storage', () => {
  it('opens runbook applications, maintenance checks and alert sources in Ship', () => {
    expect(resolveSidRoute('ap7qk3m')).toBe('/ship/ap7qk3m');
    expect(resolveSidRoute('SC7QK3M')).toBe('/ship/sc7qk3m');
    expect(resolveSidRoute('al7qk3m', { phone: true })).toBe('/inbox/ship');
    expect(resolveSidRoute('gp7qk3m')).toBe('/ship');
  });

  it('says where the blob store keeps blobs', () => {
    expect(blobBackendText({ backend: 'disk', dir: '/var/lib/syre/blobs' })).toBe("Blobs on the hub's disk at /var/lib/syre/blobs");
    expect(blobBackendText({ backend: 's3', location: 's3://bucket/syre/' })).toBe('Blobs in an S3 bucket: s3://bucket/syre/');
    expect(blobBackendText({ backend: 'gcs', location: 'gs://b/p/' })).toBe('Blobs in a Google Cloud Storage bucket: gs://b/p/');
  });
});
