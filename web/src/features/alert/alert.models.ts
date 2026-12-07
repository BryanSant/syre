/**
 * Alert sources (docs/design/alerts.md): the alerting systems a team already runs
 * (Prometheus Alertmanager, Datadog, Grafana), polled by the hub every interval; an alert
 * that fires for one of a project's services becomes an incident. Mirrors internal/alert
 * (AlertSource, Route, Matcher, Firing, SourceInput). Credentials are sealed on the hub and
 * never come back: has_secret says some are stored. Pushed as fleet.update kind "alert_source".
 */

import type { DeployTone } from '../deploy/deploy.models';

/** The alerting system a source polls (alert.SourceKind). */
export type AlertSourceKind = 'alertmanager' | 'datadog' | 'grafana';

export const ALERT_SOURCE_KINDS: readonly AlertSourceKind[] = ['alertmanager', 'datadog', 'grafana'];

/** How a matcher compares a label (alert.MatchOp): Prometheus's four, regexes anchored. */
export type MatchOp = '=' | '!=' | '=~' | '!~';

export const MATCH_OPS: readonly MatchOp[] = ['=', '!=', '=~', '!~'];

export interface Matcher {
  label: string;
  op: MatchOp;
  value: string;
}

/** Maps the alerts its matchers select to an environment and a service (alert.Route). */
export interface Route {
  match?: Matcher[];
  /** One of the project's environments ('' or absent: the source's). */
  environment?: string;
  service?: string;
  /** The label holding the service when service is empty (default "service"). */
  service_label?: string;
}

export interface AlertSource {
  id: string;
  sid: string;
  project_id: string;
  environment_id?: string;
  name: string;
  kind: AlertSourceKind;
  url: string;
  username?: string;
  has_secret: boolean;
  interval_ms: number;
  routes: Route[];
  enabled: boolean;
  last_poll_at?: string;
  last_ok_at?: string;
  last_error?: string;
  firing: number;
  unmapped: number;
  failures?: number;
  backoff_until?: string;
  created_by?: string;
  created_at: string;
  updated_at: string;
}

/** An alert that fires now, mapped to a service (alert.Firing). */
export interface Firing {
  source_id: string;
  key: string;
  environment_id: string;
  service: string;
  labels: Record<string, string>;
  detail?: string;
  incident_id?: string;
  since: string;
  last_seen: string;
}

/** POST /api/alert-sources (with project) and PATCH /api/alert-sources/{id}. */
export interface SourceInput {
  project?: string;
  environment?: string;
  name?: string;
  kind?: AlertSourceKind;
  url?: string;
  interval?: string;
  routes?: Route[];
  enabled?: boolean;
  username?: string;
  password?: string;
  token?: string;
  api_key?: string;
  app_key?: string;
  clear_credentials?: boolean;
}

export function sourceKindLabel(kind: AlertSourceKind): string {
  switch (kind) {
    case 'alertmanager':
      return 'Prometheus Alertmanager';
    case 'datadog':
      return 'Datadog';
    case 'grafana':
      return 'Grafana';
  }
}

/** The credential fields a kind takes (every one write-only). */
export function credentialFields(kind: AlertSourceKind): readonly ('username' | 'password' | 'token' | 'api_key' | 'app_key')[] {
  switch (kind) {
    case 'alertmanager':
      return ['username', 'password', 'token'];
    case 'datadog':
      return ['api_key', 'app_key'];
    case 'grafana':
      return ['token'];
  }
}

export function urlPlaceholder(kind: AlertSourceKind): string {
  switch (kind) {
    case 'alertmanager':
      return 'https://alertmanager.example.com';
    case 'datadog':
      return 'https://api.datadoghq.com';
    case 'grafana':
      return 'https://grafana.example.com';
  }
}

/** Go's time.ParseDuration for the units an interval uses, in ms (NaN when it is not one). */
export function parseDurationMs(raw: string): number {
  const s = raw.trim();
  if (!/^(\d+(\.\d+)?(h|m|s|ms))+$/.test(s)) return Number.NaN;
  let total = 0;
  for (const m of s.matchAll(/(\d+(?:\.\d+)?)(ms|h|m|s)/g)) {
    const n = Number(m[1]);
    total += m[2] === 'h' ? n * 3_600_000 : m[2] === 'm' ? n * 60_000 : m[2] === 's' ? n * 1000 : n;
  }
  return total;
}

/** "60s", "2m", "1h": how an interval reads back. */
export function formatDurationMs(ms: number): string {
  if (ms % 3_600_000 === 0) return `${ms / 3_600_000}h`;
  if (ms % 60_000 === 0) return `${ms / 60_000}m`;
  return `${Math.round(ms / 1000)}s`;
}

/** A route's matcher as Prometheus writes it: `severity=~"critical|page"`. */
export function matcherText(m: Matcher): string {
  return `${m.label}${m.op}${JSON.stringify(m.value)}`;
}

/** The form a person fills in. Secret fields start empty and stay so: what is stored never comes back. */
export interface SourceForm {
  name: string;
  kind: AlertSourceKind;
  url: string;
  environment: string;
  interval: string;
  enabled: boolean;
  username: string;
  password: string;
  token: string;
  apiKey: string;
  appKey: string;
  clearCredentials: boolean;
  routes: RouteForm[];
}

/** A route in the form, with the row's own id. */
export interface RouteForm {
  id: number;
  environment: string;
  service: string;
  serviceLabel: string;
  match: (Matcher & { id: number })[];
}

let nextId = 1;

export function newRoute(r: Route = {}): RouteForm {
  return {
    id: nextId++,
    environment: r.environment ?? '',
    service: r.service ?? '',
    serviceLabel: r.service_label ?? '',
    match: (r.match ?? []).map((m) => ({ ...m, id: nextId++ })),
  };
}

export function newMatcher(): Matcher & { id: number } {
  return { id: nextId++, label: '', op: '=', value: '' };
}

/** A source's routes with nothing in them (one route that takes every alert) read as none. */
function isDefaultRoute(r: Route): boolean {
  return !r.match?.length && !r.environment && !r.service && !r.service_label;
}

export function emptySourceForm(kind: AlertSourceKind = 'alertmanager'): SourceForm {
  return {
    name: '',
    kind,
    url: '',
    environment: '',
    interval: '60s',
    enabled: true,
    username: '',
    password: '',
    token: '',
    apiKey: '',
    appKey: '',
    clearCredentials: false,
    routes: [],
  };
}

/** A source's form to edit it: no secret in it, ever. */
export function sourceFormOf(s: AlertSource, envName: (id: string) => string): SourceForm {
  return {
    ...emptySourceForm(s.kind),
    name: s.name,
    url: s.url,
    environment: s.environment_id ? envName(s.environment_id) : '',
    interval: formatDurationMs(s.interval_ms),
    enabled: s.enabled,
    username: s.username ?? '',
    routes: s.routes.filter((r) => !isDefaultRoute(r)).map((r) => newRoute(r)),
  };
}

export type SourceFormErrors = Partial<Record<'name' | 'url' | 'interval' | 'routes', string>>;

/** Checks a form as the hub will (alert's apply), so a person sees why before saving. */
export function validateSourceForm(f: SourceForm): SourceFormErrors {
  const e: SourceFormErrors = {};
  const name = f.name.trim();
  if (!name || name.length > 100) e.name = 'A name of 1 to 100 characters.';
  const url = f.url.trim();
  if (!/^https?:\/\/[^\s/]+/.test(url)) e.url = 'An http(s) URL of the server.';
  const ms = parseDurationMs(f.interval);
  if (!Number.isFinite(ms) || ms < 15_000 || ms > 3_600_000) e.interval = 'A duration from 15s to 1h ("60s", "2m").';
  for (const r of f.routes) {
    for (const m of r.match) {
      if (!m.label.trim()) {
        e.routes = 'Every matcher names a label.';
        break;
      }
      if (m.op === '=~' || m.op === '!~') {
        try {
          new RegExp(`^(?:${m.value})$`);
        } catch {
          e.routes = `The regular expression of ${m.label} does not parse.`;
          break;
        }
      }
    }
    if (e.routes) break;
  }
  return e;
}

/** Whether some alerts would land in no environment (the hub counts them as unmapped). */
export function unmappedRisk(f: SourceForm): boolean {
  if (f.environment.trim()) return false;
  return f.routes.length === 0 || f.routes.some((r) => !r.environment.trim());
}

/** The input a form makes: secrets only when typed (an empty field keeps what is stored). */
export function sourceInputOf(f: SourceForm, projectId?: string): SourceInput {
  const routes: Route[] = f.routes.map((r) => {
    const out: Route = {};
    const match = r.match.filter((m) => m.label.trim()).map((m) => ({ label: m.label.trim(), op: m.op, value: m.value }));
    if (match.length) out.match = match;
    if (r.environment.trim()) out.environment = r.environment.trim();
    if (r.service.trim()) out.service = r.service.trim();
    if (r.serviceLabel.trim()) out.service_label = r.serviceLabel.trim();
    return out;
  });
  const input: SourceInput = {
    name: f.name.trim(),
    kind: f.kind,
    url: f.url.trim(),
    environment: f.environment.trim(),
    interval: f.interval.trim(),
    routes,
    enabled: f.enabled,
  };
  if (projectId) input.project = projectId;
  const fields = credentialFields(f.kind);
  if (fields.includes('username')) input.username = f.username.trim();
  if (fields.includes('password') && f.password) input.password = f.password;
  if (fields.includes('token') && f.token) input.token = f.token;
  if (fields.includes('api_key') && f.apiKey) input.api_key = f.apiKey;
  if (fields.includes('app_key') && f.appKey) input.app_key = f.appKey;
  if (f.clearCredentials) input.clear_credentials = true;
  return input;
}

/** How a source's last poll reads, and its tone. */
export function pollStatus(s: AlertSource, now = Date.now()): { tone: DeployTone; text: string } {
  if (!s.enabled) return { tone: 'muted', text: 'off' };
  if (!s.last_poll_at) return { tone: 'muted', text: 'not polled yet' };
  if (s.last_error) {
    const back = s.backoff_until && Date.parse(s.backoff_until) > now ? ', backing off' : '';
    return { tone: 'bad', text: `failing${s.failures ? ` ${s.failures}×` : ''}${back}` };
  }
  if (s.firing > 0) return { tone: 'waiting', text: `${s.firing} firing` };
  return { tone: 'ok', text: 'ok, nothing firing' };
}

/** An alert's labels as chips, alertname first (as the incident's signature orders them). */
export function labelPairs(labels: Record<string, string>): { key: string; value: string }[] {
  const keys = Object.keys(labels).sort();
  const i = keys.indexOf('alertname');
  if (i > 0) {
    keys.splice(i, 1);
    keys.unshift('alertname');
  }
  return keys.map((key) => ({ key, value: labels[key] }));
}

/** A Go-quoted string's value (its quotes dropped when it does not parse). */
function unquote(q: string): string {
  try {
    return JSON.parse(q) as string;
  } catch {
    return q.slice(1, -1);
  }
}

/** An alert incident's signature (`alertname="X" job="api"`) read back into label pairs. */
export function parseSignature(sig: string): { key: string; value: string }[] {
  const out: { key: string; value: string }[] = [];
  const re = /([A-Za-z_][A-Za-z0-9_.-]*)=("(?:[^"\\]|\\.)*")/g;
  for (const m of sig.matchAll(re)) {
    out.push({ key: m[1], value: unquote(m[2]) });
  }
  return out;
}
