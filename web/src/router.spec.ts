import { describe, expect, it } from 'vitest';
import { Router, documentTitle } from './router';

const titleOf = (url: string) => documentTitle(Router.match(url).map((m) => m.info));

describe('route window titles', () => {
  it('names each view', () => {
    expect(titleOf('/work')).toBe('Work · Syre');
    expect(titleOf('/work/c7qk3m')).toBe('Work · Syre');
    expect(titleOf('/plan')).toBe('Plan · Syre');
    expect(titleOf('/ship')).toBe('Ship · Syre');
    expect(titleOf('/fleet')).toBe('Fleet · Syre');
    expect(titleOf('/observe')).toBe('Observe · Syre');
  });

  it('names the phone pages', () => {
    expect(titleOf('/inbox')).toBe('Decisions · Syre');
    expect(titleOf('/inbox/fleet')).toBe('Fleet · Syre');
    expect(titleOf('/inbox/ship')).toBe('Ship · Syre');
    expect(titleOf('/inbox/c7qk3m')).toBe('Session · Syre');
  });

  it('names sign-in approval, and falls back to Syre elsewhere', () => {
    expect(titleOf('/approve/ABCD-1234')).toBe('Approve sign-in · Syre');
    expect(titleOf('/pair/ABCD')).toBe('Syre');
    expect(titleOf('/settings')).toBe('Syre');
  });

  it('takes the innermost title', () => {
    expect(documentTitle([{ title: 'Outer' }, undefined, { title: 'Inner' }])).toBe('Inner · Syre');
    expect(documentTitle([])).toBe('Syre');
  });
});
