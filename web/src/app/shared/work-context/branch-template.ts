/**
 * Branch-name templates (SYR-3XZER): "{type}/{ref}-{slug}", "{user}/{ref}", ... A
 * project's template wins over the fleet's; with neither, Syre's own default applies.
 * This mirrors internal/branchtpl (Go), which Autopilot uses; both are tested against
 * internal/branchtpl/testdata/cases.json.
 */
export interface BranchVars {
  type?: string;
  ref?: string;
  sid?: string;
  slug?: string;
  user?: string;
  project?: string;
  /** YYYY-MM-DD. */
  date?: string;
}

/** The substitutions, in the order the UI lists them. */
export const BRANCH_VARS = ['type', 'ref', 'sid', 'slug', 'user', 'project', 'date'] as const;

const VAR_RE = /\{([^{}]*)\}/g;
const BAD_CHARS = /[\x00-\x20\x7f~^:?*[\\]+|@\{|\.\.+/g;

/** Why a template can't be used, or '' when it can ('' itself is fine: no template). */
export function branchTemplateError(tpl: string): string {
  const open = (tpl.match(/\{/g) ?? []).length;
  const close = (tpl.match(/\}/g) ?? []).length;
  if (open !== close) return 'Unbalanced braces';
  for (const m of tpl.matchAll(VAR_RE)) {
    if (!(BRANCH_VARS as readonly string[]).includes(m[1])) {
      return `Unknown {${m[1]}}: use ${BRANCH_VARS.map((v) => `{${v}}`).join(', ')}`;
    }
  }
  if (tpl.length > 200) return 'Longer than 200 characters';
  return '';
}

/** Fills tpl and makes it a valid git branch name; '' when tpl is empty or renders to nothing. */
export function renderBranch(tpl: string, v: BranchVars): string {
  if (!tpl.trim()) return '';
  const vals: Record<string, string | undefined> = { ...v };
  const out = tpl.replace(VAR_RE, (_m, name: string) => clean(vals[name] ?? ''));
  return sanitizeBranch(out);
}

function clean(s: string): string {
  return s.trim().replace(BAD_CHARS, '-').replace(/\//g, '-');
}

/** A valid git branch name: internal/branchtpl.Sanitize. */
export function sanitizeBranch(s: string): string {
  s = s.replace(BAD_CHARS, '-').replace(/\/{2,}/g, '/').replace(/-{2,}/g, '-');
  const parts: string[] = [];
  for (let p of s.split('/')) {
    p = trimChars(p, '-_.');
    while (p.endsWith('.lock')) p = trimChars(p.slice(0, -5), '-_.');
    if (p) parts.push(p);
  }
  let out = parts.join('/');
  if (out.length > 120) out = trimChars(out.slice(0, 120), '-_./');
  return out === '@' ? '' : out;
}

function trimChars(s: string, chars: string): string {
  let a = 0;
  let b = s.length;
  while (a < b && chars.includes(s[a])) a++;
  while (b > a && chars.includes(s[b - 1])) b--;
  return s.slice(a, b);
}
