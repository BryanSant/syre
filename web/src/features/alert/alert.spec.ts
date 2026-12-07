import { describe, expect, it } from 'vitest';
import {
  type AlertSource,
  emptySourceForm,
  labelPairs,
  newMatcher,
  newRoute,
  parseDurationMs,
  parseSignature,
  pollStatus,
  sourceFormOf,
  sourceInputOf,
  unmappedRisk,
  validateSourceForm,
} from './alert.models';

const source: AlertSource = {
  id: 'a1',
  sid: 'al7qk3m',
  project_id: 'p1',
  environment_id: 'e1',
  name: 'prod alerts',
  kind: 'alertmanager',
  url: 'https://am.example.com',
  username: 'syre',
  has_secret: true,
  interval_ms: 120_000,
  routes: [{}],
  enabled: true,
  firing: 0,
  unmapped: 0,
  created_at: '',
  updated_at: '',
};

describe('alert sources', () => {
  it('checks a form as the hub does', () => {
    const f = { ...emptySourceForm(), name: 'am', url: 'https://am.example.com', interval: '60s' };
    expect(validateSourceForm(f)).toEqual({});
    expect(validateSourceForm({ ...f, name: ' ' }).name).toBeDefined();
    expect(validateSourceForm({ ...f, url: 'am.example.com' }).url).toBeDefined();
    expect(validateSourceForm({ ...f, interval: '5s' }).interval).toBeDefined();
    expect(validateSourceForm({ ...f, interval: '2h' }).interval).toBeDefined();
    const bad = { ...newRoute(), match: [{ ...newMatcher(), label: 'severity', op: '=~' as const, value: '(' }] };
    expect(validateSourceForm({ ...f, routes: [bad] }).routes).toContain('does not parse');
    const noLabel = { ...newRoute(), match: [newMatcher()] };
    expect(validateSourceForm({ ...f, routes: [noLabel] }).routes).toContain('names a label');
    expect(parseDurationMs('1m30s')).toBe(90_000);
  });

  it('sends secrets only when typed, never fills them back, and can forget them', () => {
    const f = sourceFormOf(source, () => 'production');
    expect(f.password).toBe('');
    expect(f.token).toBe('');
    expect(f.environment).toBe('production');
    expect(f.interval).toBe('2m');
    expect(f.routes).toEqual([]);
    const kept = sourceInputOf(f);
    expect(kept).toEqual({
      name: 'prod alerts',
      kind: 'alertmanager',
      url: 'https://am.example.com',
      environment: 'production',
      interval: '2m',
      routes: [],
      enabled: true,
      username: 'syre',
    });
    expect(sourceInputOf({ ...f, password: 'hunter2', clearCredentials: true })).toMatchObject({ password: 'hunter2', clear_credentials: true });
    // Datadog's keys; an Alertmanager password typed before the kind changed is not sent.
    const dd = sourceInputOf({ ...emptySourceForm('datadog'), name: 'dd', url: 'https://api.datadoghq.com', password: 'x', apiKey: 'k', appKey: 'a' }, 'p1');
    expect(dd).toMatchObject({ project: 'p1', api_key: 'k', app_key: 'a' });
    expect(dd.password).toBeUndefined();
    expect(dd.username).toBeUndefined();
  });

  it('writes routes with their matchers, and warns when alerts would land in no environment', () => {
    const route = { ...newRoute(), environment: '', service: 'api', match: [{ ...newMatcher(), label: 'job', op: '=' as const, value: 'api' }] };
    const f = { ...emptySourceForm(), name: 'am', url: 'https://am', routes: [route] };
    expect(sourceInputOf(f).routes).toEqual([{ match: [{ label: 'job', op: '=', value: 'api' }], service: 'api' }]);
    expect(unmappedRisk(f)).toBe(true);
    expect(unmappedRisk({ ...f, environment: 'production' })).toBe(false);
  });

  it('says how the last poll went', () => {
    expect(pollStatus({ ...source, last_poll_at: undefined })).toEqual({ tone: 'muted', text: 'not polled yet' });
    expect(pollStatus({ ...source, last_poll_at: 'x' })).toEqual({ tone: 'ok', text: 'ok, nothing firing' });
    expect(pollStatus({ ...source, last_poll_at: 'x', firing: 2 }).text).toBe('2 firing');
    const failing = pollStatus({ ...source, last_poll_at: 'x', last_error: 'refused', failures: 3, backoff_until: '2999-01-01T00:00:00Z' });
    expect(failing).toEqual({ tone: 'bad', text: 'failing 3×, backing off' });
    expect(pollStatus({ ...source, enabled: false }).text).toBe('off');
  });

  it('shows an alert’s labels and signature as chips, alertname first', () => {
    expect(labelPairs({ job: 'api', alertname: 'HighLatency', env: 'prod' }).map((l) => l.key)).toEqual(['alertname', 'env', 'job']);
    expect(parseSignature('alertname="HighLatency" job="api" note="say \\"hi\\""')).toEqual([
      { key: 'alertname', value: 'HighLatency' },
      { key: 'job', value: 'api' },
      { key: 'note', value: 'say "hi"' },
    ]);
  });
});
