import { describe, expect, it } from 'vitest';
import { deriveSlugPreview, issueInternalNote, issueLabel, issueMatchesId } from './issue-label';

describe('issue labels (SYR-0Q9FS)', () => {
  const ka = { id: 'tk1', sid: 'ia1bxb', slug: 'sync-fix', display_id: 'SYR-A1B23', ref: { issue_id: 'tk1', tracker: 'ka', external_id: 'SYR-A1B23' } };
  const jira = { id: 'tk2', sid: 'ic3dxe', slug: 'auth-retry', external_id: 'PLAT-1043' };
  const plain = { id: 'tk3', sid: 'iq9z8w', slug: 'compiler-warnings' };

  it('names an issue by external ID or uppercase SID plus lowercase slug', () => {
    expect(issueLabel(ka)).toBe('SYR-A1B23-sync-fix');
    expect(issueLabel(jira)).toBe('PLAT-1043-auth-retry');
    expect(issueLabel(plain)).toBe('IQ9Z8W-compiler-warnings');
    expect(issueLabel({ ...plain, display_id: 'iq9z8w' })).toBe('IQ9Z8W-compiler-warnings');
    expect(issueLabel(null)).toBe('');
  });

  it('keeps the internal ID findable when the label is external', () => {
    expect(issueInternalNote(ka)).toBe('Syre IA1BXB · ka');
    expect(issueInternalNote(jira)).toBe('Syre IC3DXE');
    expect(issueInternalNote(plain)).toBe('');
  });

  it('accepts either ID (with or without current or stale slug), in any case', () => {
    expect(issueMatchesId(ka, 'syr-a1b23')).toBe(true);
    expect(issueMatchesId(ka, 'SYR-A1B23-old-slug')).toBe(true);
    expect(issueMatchesId(ka, 'IA1BXB')).toBe(true);
    expect(issueMatchesId(ka, 'ia1bxb-old-slug')).toBe(true);
    expect(issueMatchesId(ka, 'tk1')).toBe(true);
    expect(issueMatchesId(ka, 'SYR-A1B2')).toBe(false);
    expect(issueMatchesId(jira, 'plat-1043')).toBe(true);
    expect(issueMatchesId(jira, 'PLAT-1043-auth-retry')).toBe(true);
    expect(issueMatchesId(jira, 'PLAT-1043-stale-slug')).toBe(true);
    expect(issueMatchesId(plain, '')).toBe(false);
  });

  it('derives slug previews matching kaspec rules', () => {
    expect(deriveSlugPreview('Fix the compiler warnings')).toBe('fix-compiler-warnings');
    expect(deriveSlugPreview('Café crème: the über façade')).toBe('cafe-creme-uber');
    expect(deriveSlugPreview('!!!', 'bug')).toBe('bug');
  });
});
