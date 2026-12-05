import { describe, expect, it } from 'vitest';
import { deriveSlugPreview, ticketInternalNote, ticketLabel, ticketMatchesId } from './ticket-label';

describe('ticket labels (SYR-0Q9FS)', () => {
  const ka = { id: 'tk1', sid: 'ia1bxb', slug: 'sync-fix', display_id: 'SYR-A1B23', ref: { ticket_id: 'tk1', tracker: 'ka', external_id: 'SYR-A1B23' } };
  const jira = { id: 'tk2', sid: 'ic3dxe', slug: 'auth-retry', external_id: 'PLAT-1043' };
  const plain = { id: 'tk3', sid: 'iq9z8w', slug: 'compiler-warnings' };

  it('names an issue by external ID or uppercase SID plus lowercase slug', () => {
    expect(ticketLabel(ka)).toBe('SYR-A1B23-sync-fix');
    expect(ticketLabel(jira)).toBe('PLAT-1043-auth-retry');
    expect(ticketLabel(plain)).toBe('IQ9Z8W-compiler-warnings');
    expect(ticketLabel({ ...plain, display_id: 'iq9z8w' })).toBe('IQ9Z8W-compiler-warnings');
    expect(ticketLabel(null)).toBe('');
  });

  it('keeps the internal ID findable when the label is external', () => {
    expect(ticketInternalNote(ka)).toBe('Syre IA1BXB · ka');
    expect(ticketInternalNote(jira)).toBe('Syre IC3DXE');
    expect(ticketInternalNote(plain)).toBe('');
  });

  it('accepts either ID (with or without current or stale slug), in any case', () => {
    expect(ticketMatchesId(ka, 'syr-a1b23')).toBe(true);
    expect(ticketMatchesId(ka, 'SYR-A1B23-old-slug')).toBe(true);
    expect(ticketMatchesId(ka, 'IA1BXB')).toBe(true);
    expect(ticketMatchesId(ka, 'ia1bxb-old-slug')).toBe(true);
    expect(ticketMatchesId(ka, 'tk1')).toBe(true);
    expect(ticketMatchesId(ka, 'SYR-A1B2')).toBe(false);
    expect(ticketMatchesId(jira, 'plat-1043')).toBe(true);
    expect(ticketMatchesId(jira, 'PLAT-1043-auth-retry')).toBe(true);
    expect(ticketMatchesId(jira, 'PLAT-1043-stale-slug')).toBe(true);
    expect(ticketMatchesId(plain, '')).toBe(false);
  });

  it('derives slug previews matching kaspec rules', () => {
    expect(deriveSlugPreview('Fix the compiler warnings')).toBe('fix-compiler-warnings');
    expect(deriveSlugPreview('Café crème: the über façade')).toBe('cafe-creme-uber');
    expect(deriveSlugPreview('!!!', 'bug')).toBe('bug');
  });
});
