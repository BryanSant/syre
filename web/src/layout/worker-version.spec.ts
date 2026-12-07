import {  describe, expect, it } from 'vitest';
import { isVersionMismatch, normalizeVersion } from '../core/models/version';

describe('version helpers', () => {
  it('treats empty and dev versions as unknown', () => {
    expect(normalizeVersion('')).toBe('');
    expect(normalizeVersion(undefined)).toBe('');
    expect(normalizeVersion(' dev ')).toBe('');
    expect(normalizeVersion('v1.2.0')).toBe('1.2.0');
  });

  it('flags only known, differing versions', () => {
    expect(isVersionMismatch('1.2.0', '1.1.0')).toBe(true);
    expect(isVersionMismatch('v1.2.0', '1.2.0')).toBe(false);
    expect(isVersionMismatch('1.2.0', 'dev')).toBe(false);
    expect(isVersionMismatch('1.2.0', '')).toBe(false);
    expect(isVersionMismatch('dev', '1.1.0')).toBe(false);
    expect(isVersionMismatch('', '1.1.0')).toBe(false);
  });
});

