import { describe, expect, it } from 'vitest';
import cases from '../../../../../internal/branchtpl/testdata/cases.json';
import { branchTemplateError, renderBranch } from './branch-template';

describe('branch templates (SYR-3XZER)', () => {
  it('renders exactly as the hub does (shared cases)', () => {
    expect(cases.length).toBeGreaterThanOrEqual(10);
    for (const c of cases as { tpl: string; vars: Record<string, string>; want: string }[]) {
      expect(renderBranch(c.tpl, c.vars), `${c.tpl} ${JSON.stringify(c.vars)}`).toBe(c.want);
    }
  });

  it('says what is wrong with a template', () => {
    expect(branchTemplateError('')).toBe('');
    expect(branchTemplateError('{type}/{ref}-{slug}')).toBe('');
    expect(branchTemplateError('{type}/{nope}')).toMatch(/^Unknown \{nope\}/);
    expect(branchTemplateError('{ref')).toBe('Unbalanced braces');
  });
});
