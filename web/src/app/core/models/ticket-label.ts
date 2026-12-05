import { ExternalRef, Ticket } from './syre.models';

/**
 * Issues are always displayed as `<PREFIX>-<slug>` (e.g. `I7QK3M-auth-retry` or, when an
 * external issue ID is populated, `PLAT-1043-auth-retry`). URLs, routes, and API paths keep
 * only the lowercase internal SID (`i7qk3m`) so bookmarks stay stable when slug or external
 * ID changes.
 */
export type LabeledTicket = Pick<Ticket, 'sid'> & {
  slug?: string;
  external_id?: string;
  display_id?: string;
  ref?: ExternalRef;
};

/**
 * An ID as people see it: uppercase (I7QK3M, T81WCJ, PLAT-1043). Links, routes and API paths
 * keep the lowercase ID; lookups accept either case.
 */
export function displayId(id: string | null | undefined): string {
  return (id ?? '').toUpperCase();
}

/** The ID prefix before the slug: external_id (or primary external ref), else uppercase SID. */
export function ticketPrefix(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  if (t.external_id) return t.external_id;
  if (t.ref?.external_id) return t.ref.external_id;
  const label = t.display_id || t.sid;
  return label.toLowerCase() === t.sid.toLowerCase() ? displayId(label) : label;
}

/**
 * The canonical user-facing issue label: `<PREFIX>-<slug>` (e.g. `I7QK3M-auth-retry`,
 * `PLAT-1043-auth-retry`). Always wrap in `<sy-ticket-id>` (a non-wrapping `<span>`).
 */
export function ticketLabel(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  const prefix = ticketPrefix(t);
  return t.slug ? `${prefix}-${t.slug}` : prefix;
}

/**
 * The ticket's bare ID as data, not display: the external ID as written, else the internal
 * SID as stored (lowercase). Used for branch template `{ref}` where `{slug}` is separate.
 */
export function ticketRef(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  if (t.external_id) return t.external_id;
  if (t.ref?.external_id) return t.ref.external_id;
  if (t.display_id && t.display_id.toLowerCase() !== t.sid.toLowerCase()) return t.display_id;
  return t.sid;
}

/** "Syre I7QK3M" for a tooltip when an external ID is used as the prefix; "" otherwise. */
export function ticketInternalNote(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  const prefix = ticketPrefix(t);
  return prefix.toLowerCase() !== t.sid.toLowerCase()
    ? `Syre ${displayId(t.sid)}${t.ref?.tracker ? ` · ${t.ref.tracker}` : ''}`
    : '';
}

/**
 * Whether q names the ticket: its UUID, internal SID (with or without any slug),
 * external_id (with or without any slug), or primary external ref, case-insensitive.
 */
export function ticketMatchesId(t: LabeledTicket & Pick<Ticket, 'id'>, q: string): boolean {
  const s = q.trim().toLowerCase();
  if (!s) return false;
  const exact = [t.id, t.sid, t.external_id, t.display_id, t.ref?.external_id, ticketLabel(t)];
  if (exact.some((v) => !!v && v.toLowerCase() === s)) return true;
  if (s.startsWith(t.sid.toLowerCase() + '-')) return true;
  const ext = (t.external_id || t.ref?.external_id || '').toLowerCase();
  if (ext && s.startsWith(ext + '-')) return true;
  return false;
}

const SLUG_STOP = new Set([
  'a', 'an', 'the', 'and', 'or', 'of', 'to', 'in', 'on', 'for', 'with', 'from', 'by', 'at',
  'is', 'are', 'be', 'as', 'it', 'its', 'into', 'via', 'when', 'that', 'this', 'should', 'must',
  'epic',
]);

/** Client-side preview of `kaspec.DeriveSlug` for the New Ticket dialog placeholder. */
export function deriveSlugPreview(title: string, fallback = 'issue'): string {
  const words = title
    .normalize('NFKD')
    .replace(/[\u0300-\u036f]/g, '')
    .replace(/['’]/g, '')
    .toLowerCase()
    .split(/[^a-z0-9]+/)
    .filter(Boolean);
  const sig = words.filter((w) => !SLUG_STOP.has(w));
  const src = sig.length > 0 ? sig : words;
  let out = '';
  for (let i = 0; i < src.length && i < 3; i++) {
    const next = out ? `${out}-${src[i]}` : src[i];
    if (next.length > 24) {
      if (!out) out = src[i].slice(0, 24).replace(/-+$/, '');
      break;
    }
    out = next;
  }
  return out || fallback;
}
