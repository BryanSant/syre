import { describe, expect, it } from 'vitest';
import { ticketInternalNote, ticketLabel, ticketMatchesId } from './ticket-label';

describe('ticket labels (SYR-0Q9FS)', () => {
  const ka = { id: 'tk1', sid: 't-a1bxb', display_id: 'SYR-A1B23', ref: { ticket_id: 'tk1', tracker: 'ka', external_id: 'SYR-A1B23' } };
  const jiraOnlyRef = { id: 'tk2', sid: 't-c3dxe', ref: { ticket_id: 'tk2', tracker: 'jira', external_id: 'PLAT-1043' } };
  const plain = { id: 'tk3', sid: 't-q9z8w' };

  it('names a ticket by its external ID, else the internal one', () => {
    expect(ticketLabel(ka)).toBe('SYR-A1B23');
    expect(ticketLabel(jiraOnlyRef)).toBe('PLAT-1043'); // no display_id from an older hub: the ref
    expect(ticketLabel(plain)).toBe('T-Q9Z8W');
    expect(ticketLabel({ ...plain, display_id: 't-q9z8w' })).toBe('T-Q9Z8W'); // the hub's fallback display_id
    expect(ticketLabel(null)).toBe('');
  });

  it('keeps the internal ID findable when the label is external', () => {
    expect(ticketInternalNote(ka)).toBe('Syre T-A1BXB · ka');
    expect(ticketInternalNote(plain)).toBe('');
  });

  it('accepts either ID, in any case', () => {
    expect(ticketMatchesId(ka, 'syr-a1b23')).toBe(true);
    expect(ticketMatchesId(ka, 'T-A1BXB')).toBe(true);
    expect(ticketMatchesId(ka, 'tk1')).toBe(true);
    expect(ticketMatchesId(ka, 'SYR-A1B2')).toBe(false);
    expect(ticketMatchesId(jiraOnlyRef, 'plat-1043')).toBe(true);
    expect(ticketMatchesId(plain, '')).toBe(false);
  });
});
