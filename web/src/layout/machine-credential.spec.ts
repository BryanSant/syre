import { describe, expect, it } from 'vitest';
import { credentialSourceLabel } from './MachineCredential';

describe('credentialSourceLabel', () => {
  it('names every way a credential reaches its machine', () => {
    expect(credentialSourceLabel('join')).toBe('joined with a code');
    expect(credentialSourceLabel('rotate')).toBe('rotated by the hub');
    expect(credentialSourceLabel('git')).toBe('issued by the hub for git');
  });
});
