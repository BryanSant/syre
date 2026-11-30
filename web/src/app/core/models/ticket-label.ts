import { ExternalRef, Ticket } from './syre.models';

/**
 * Tickets are named by their external tracker ID (SYR-0Q9FS): KanArtist SYR-A1B23,
 * Jira PLAT-1043. Syre's internal t-xxxxx is the fallback when a ticket has no external
 * ref, and stays in URLs, routes, API paths and logs. The hub sends the current
 * display_id (and the primary ref) with every ticket, so a renamed ref shows at once.
 * Any UI that names a ticket uses ticketLabel, never ticket.sid.
 */
export type LabeledTicket = Pick<Ticket, 'sid'> & { display_id?: string; ref?: ExternalRef };

/**
 * An ID as people see it: uppercase (T-81WCJ, SYR-3N286). Links, routes and API paths
 * keep the lowercase ID; lookups accept either case.
 */
export function displayId(id: string | null | undefined): string {
  return (id ?? '').toUpperCase();
}

/** The ID people see: the primary external ref's, else the internal SID. */
export function ticketLabel(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  return t.display_id || t.ref?.external_id || t.sid;
}

/** "Syre t-a1bxb" for a tooltip when the label is an external ID; "" otherwise. */
export function ticketInternalNote(t: LabeledTicket | null | undefined): string {
  if (!t) return '';
  const label = ticketLabel(t);
  return label !== t.sid ? `Syre ${t.sid}${t.ref?.tracker ? ` · ${t.ref.tracker}` : ''}` : '';
}

/**
 * Whether q names the ticket: its external ID, its internal SID or its ID,
 * case-insensitive (search and go-to-ticket accept either).
 */
export function ticketMatchesId(t: LabeledTicket & Pick<Ticket, 'id'>, q: string): boolean {
  const s = q.trim().toLowerCase();
  if (!s) return false;
  return [t.id, t.sid, t.display_id, t.ref?.external_id].some((v) => !!v && v.toLowerCase() === s);
}
