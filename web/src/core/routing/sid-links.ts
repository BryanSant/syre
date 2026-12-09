/**
 * Every user-facing short ID prefix minted by `internal/ids` on the hub.
 * Keep in sync with `internal/ids/ids.go`.
 */
export const SID_PREFIXES = [
  't', // task
  'c', // chat
  'm', // machine
  'p', // project
  'r', // repo
  'i', // issue
  'h', // hold
  'rq', // user request
  'q', // question
  'o', // override request
  'v', // veto
  'rv', // review
  'dv', // device credential
  'pc', // pairing code
  'mc', // machine credential
  'dr', // policy directive
  'pp', // policy proposal
  'pl', // pipeline run
  'en', // environment
  'rl', // release
  'dp', // deploy
  'nc', // incident
  'ap', // runbook application
  'gp', // runbook proof
  'sc', // maintenance schedule
  'al', // alert source
  'rc', // review comment
] as const;

export type SidPrefix = (typeof SID_PREFIXES)[number];

const TWO_LETTER_PREFIXES: ReadonlySet<string> = new Set(SID_PREFIXES.filter((p) => p.length === 2));
const ONE_LETTER_PREFIXES: ReadonlySet<string> = new Set(SID_PREFIXES.filter((p) => p.length === 1));
const SUFFIX_RE = /^[0-9a-hjkmnp-tv-z]{5,12}$/;

export interface ParsedSid {
  prefix: SidPrefix;
  suffix: string;
}

/**
 * Splits a user-facing short ID (e.g. `i7qk3m`, `t7qk3m`, `mk4n8p`) into its kind prefix and suffix.
 * Two-letter prefixes are checked before one-letter prefixes; no hyphen separates prefix and suffix.
 * Any case: output shows IDs uppercase (I7QK3M), so a pasted one is the same ID.
 */
export function parseSid(value: string): ParsedSid | null {
  const low = value.toLowerCase();
  for (const plen of [2, 1] as const) {
    if (low.length < plen + 5) continue;
    const prefix = low.slice(0, plen);
    const suffix = low.slice(plen);
    if (!SUFFIX_RE.test(suffix)) continue;
    if (plen === 2) {
      if (TWO_LETTER_PREFIXES.has(prefix)) return { prefix: prefix as SidPrefix, suffix };
    } else if (ONE_LETTER_PREFIXES.has(prefix)) {
      if (TWO_LETTER_PREFIXES.has(prefix + suffix[0])) return null;
      return { prefix: prefix as SidPrefix, suffix };
    }
  }
  return null;
}

/**
 * If value is an issue ID-slug reference (e.g. `I7QK3M-auth-retry` or `i7qk3m-auth-retry`),
 * strips the trailing slug and returns the bare lowercase issue SID (`i7qk3m`).
 * Otherwise returns value unchanged.
 */
export function stripIssueSlug(value: string): string {
  const dash = value.indexOf('-');
  if (dash > 0) {
    const head = value.slice(0, dash);
    const parsed = parseSid(head);
    if (parsed?.prefix === 'i') return head.toLowerCase();
  }
  return value;
}

/**
 * Resolves a view-agnostic `/<sid>` short link to its canonical view route.
 * Accepts `/i7qk3m` (or `/i7qk3m-some-slug`, redirecting to the ID-only `/plan/i7qk3m`).
 * Returns `null` when `sid` is not a recognized short ID.
 */
export function resolveSidRoute(sid: string, options: { phone?: boolean } = {}): string | null {
  const clean = stripIssueSlug(sid);
  const parsed = parseSid(clean);
  if (!parsed) return null;
  const canonical = clean.toLowerCase(); // routes and links are lowercase
  const phone = options.phone === true;
  switch (parsed.prefix) {
    case 't':
    case 'c':
      return phone ? `/inbox/${canonical}` : `/work/${canonical}`;
    case 'm':
      return `/fleet/${canonical}`;
    case 'mc':
      return '/fleet';
    case 'i':
      return phone ? '/inbox' : `/plan/${canonical}`;
    case 'rv':
    case 'rc':
    case 'p':
    case 'r':
    case 'pl':
      return phone ? '/inbox' : '/plan';
    case 'nc':
    case 'en':
    case 'ap':
    case 'sc':
    case 'al':
      // An incident, an environment, a runbook application, a maintenance check or an
      // alert source: Ship, outlined there.
      return phone ? '/inbox/ship' : `/ship/${canonical}`;
    case 'rl':
    case 'gp':
      return phone ? '/inbox/ship' : '/ship';
    case 'dp':
    case 'q':
    case 'rq':
    case 'o':
    case 'v':
    case 'h':
    case 'dv':
    case 'pc':
    case 'dr':
    case 'pp':
      return phone ? '/inbox' : '/work';
  }
}

/**
 * A route's sid in the form records carry: lowercase bare ID when it is a short ID
 * (or issue ID-slug) in any case (/plan/I7QK3M-foo opens i7qk3m), else unchanged.
 */
export function routeSid(value: string): string {
  const clean = stripIssueSlug(value);
  return parseSid(clean) ? clean.toLowerCase() : value;
}

/** Builds a shareable view-agnostic short link (`<origin>/<sid>`). */
export function sidUrl(sid: string, origin = typeof location === 'undefined' ? '' : location.origin): string {
  return `${origin.replace(/\/+$/, '')}/${sid}`;
}

/**
 * The app's own top-level paths, which are never short links: `observe` reads as an override
 * request ID (`o` + `bserve`), and the view must open, not a redirect for an ID nobody has.
 */
const APP_PATHS: ReadonlySet<string> = new Set(['work', 'plan', 'ship', 'fleet', 'subscriptions', 'observe', 'inbox', 'updates', 'settings', 'pair', 'approve']);

/** Reports whether a single top-level path segment is a recognized short ID (or issue ID-slug). */
export function isSidSegment(segment: string): boolean {
  if (!segment || APP_PATHS.has(segment.toLowerCase())) return false;
  return parseSid(stripIssueSlug(segment)) !== null;
}
