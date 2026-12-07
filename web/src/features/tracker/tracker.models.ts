/**
 * Tracker connections (docs/design/trackers.md): a project's issues kept in sync with an
 * outside tracker (a ka store, GitHub Issues, Linear, Jira) by polling. Mirrors store.Tracker
 * and each adapter's Config. A tracker's token is the one the hub keeps for its host (the
 * forge token store: PUT /api/forges/{host}/token), never in the config.
 */

/** The adapters the hub has (the factories' kinds). */
export type TrackerKind = 'ka' | 'github_issues' | 'linear' | 'jira';

export const TRACKER_KINDS: readonly TrackerKind[] = ['github_issues', 'linear', 'jira', 'ka'];

export interface Tracker {
  id: string;
  project_id: string;
  kind: TrackerKind;
  config_json?: string;
  cursor?: string;
  enabled: boolean;
  last_pull_at?: string;
  last_push_at?: string;
  last_error?: string;
  created_at: string;
}

export interface KaConfig {
  store_url: string;
  project: string;
  clone_dir?: string;
}

export interface GitHubIssuesConfig {
  repo: string;
  host?: string;
  api_url?: string;
  ready_label?: string;
  claim_as?: string;
}

export interface LinearConfig {
  team: string;
  api_url?: string;
  claim_as?: string;
}

export interface JiraConfig {
  site: string;
  project: string;
  email?: string;
  claim_as?: string;
}

export type TrackerConfig = KaConfig | GitHubIssuesConfig | LinearConfig | JiraConfig;

/** One field of a kind's config form. */
export interface ConfigField {
  key: string;
  label: string;
  placeholder: string;
  required: boolean;
  hint?: string;
}

export function trackerKindLabel(kind: TrackerKind): string {
  switch (kind) {
    case 'ka':
      return 'ka store';
    case 'github_issues':
      return 'GitHub Issues';
    case 'linear':
      return 'Linear';
    case 'jira':
      return 'Jira';
  }
}

/** A kind's config fields, as its adapter reads them. */
export function configFields(kind: TrackerKind): readonly ConfigField[] {
  switch (kind) {
    case 'ka':
      return [
        { key: 'store_url', label: 'Store', placeholder: 'git URL or path of the ka store', required: true },
        { key: 'project', label: 'Project key', placeholder: 'SYR', required: true },
        { key: 'clone_dir', label: 'Clone directory', placeholder: 'the hub’s cache', required: false },
      ];
    case 'github_issues':
      return [
        { key: 'repo', label: 'Repository', placeholder: 'owner/name', required: true },
        { key: 'host', label: 'Host', placeholder: 'github.com', required: false, hint: 'A GitHub Enterprise Server’s host.' },
        { key: 'api_url', label: 'API URL', placeholder: 'https://api.github.com', required: false },
        { key: 'ready_label', label: 'Ready label', placeholder: 'ready', required: false, hint: 'An open issue with it is ready.' },
        { key: 'claim_as', label: 'Assign while working', placeholder: 'a login (empty: no claims)', required: false },
      ];
    case 'linear':
      return [
        { key: 'team', label: 'Team key', placeholder: 'ENG', required: true },
        { key: 'api_url', label: 'API URL', placeholder: 'https://api.linear.app/graphql', required: false },
        { key: 'claim_as', label: 'Assign while working', placeholder: 'a user’s email (empty: no claims)', required: false },
      ];
    case 'jira':
      return [
        { key: 'site', label: 'Site', placeholder: 'https://acme.atlassian.net', required: true },
        { key: 'project', label: 'Project key', placeholder: 'PLAT', required: true },
        {
          key: 'email',
          label: 'Account email',
          placeholder: 'for Jira Cloud (empty: a Data Center token)',
          required: false,
          hint: 'With it the token is an API token (Basic); without, a personal access token.',
        },
        { key: 'claim_as', label: 'Assign while working', placeholder: 'an accountId (empty: no claims)', required: false },
      ];
  }
}

/** A tracker's config, read from its row ({} when it does not parse). */
export function parseConfig(t: Pick<Tracker, 'config_json'>): Record<string, string> {
  try {
    const v = JSON.parse(t.config_json || '{}') as unknown;
    if (!v || typeof v !== 'object') return {};
    return Object.fromEntries(Object.entries(v as Record<string, unknown>).map(([k, x]) => [k, typeof x === 'string' ? x : String(x)]));
  } catch {
    return {};
  }
}

/** Why a config cannot be saved, field by field (empty: it can). */
export function validateConfig(kind: TrackerKind, cfg: Record<string, string>): Record<string, string> {
  const e: Record<string, string> = {};
  for (const f of configFields(kind)) {
    if (f.required && !(cfg[f.key] ?? '').trim()) e[f.key] = `${f.label} is required.`;
  }
  const v = (k: string) => (cfg[k] ?? '').trim();
  if (kind === 'github_issues' && v('repo') && !/^[\w.-]+\/[\w.-]+$/.test(v('repo'))) e.repo = 'owner/name.';
  if (kind === 'jira' && v('site') && !/^https?:\/\/[^\s/]+/.test(v('site'))) e.site = 'An https URL of the site.';
  for (const k of ['api_url']) {
    if (v(k) && !/^https?:\/\/\S+$/.test(v(k))) e[k] = 'An http(s) URL.';
  }
  return e;
}

/** The config a form sends: trimmed, empty optionals left out. */
export function configInput(kind: TrackerKind, cfg: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const f of configFields(kind)) {
    const v = (cfg[f.key] ?? '').trim();
    if (v) out[f.key] = v;
  }
  return out;
}

/** The host whose stored token a tracker uses (its credential), or '' for ka (git's). */
export function tokenHost(kind: TrackerKind, cfg: Record<string, string>): string {
  const host = (u: string) => {
    try {
      return new URL(u).host;
    } catch {
      return '';
    }
  };
  switch (kind) {
    case 'ka':
      return '';
    case 'github_issues':
      return (cfg['host'] ?? '').trim() || 'github.com';
    case 'linear':
      return host((cfg['api_url'] ?? '').trim() || 'https://api.linear.app/graphql');
    case 'jira':
      return host((cfg['site'] ?? '').trim());
  }
}

/** A one-line summary of a tracker's config. */
export function trackerSummary(t: Tracker): string {
  const c = parseConfig(t);
  switch (t.kind) {
    case 'ka':
      return `${c['project'] ?? '?'} in ${c['store_url'] ?? '?'}`;
    case 'github_issues':
      return `${c['repo'] ?? '?'}${c['host'] && c['host'] !== 'github.com' ? ` on ${c['host']}` : ''}`;
    case 'linear':
      return `team ${c['team'] ?? '?'}`;
    case 'jira':
      return `${c['project'] ?? '?'} on ${c['site'] ?? '?'}`;
  }
}
