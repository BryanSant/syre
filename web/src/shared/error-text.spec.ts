import { describe, expect, it } from 'vitest';
import { errorText } from './error-text';

describe('errorText', () => {
  it('says the error’s message, the fallback when it has none, else the thrown value', () => {
    expect(errorText(new Error('disk full'), 'Could not save')).toBe('disk full');
    expect(errorText(new Error(''), 'Could not save')).toBe('Could not save');
    expect(errorText('offline', 'Could not save')).toBe('Could not save');
    expect(errorText('offline')).toBe('offline');
  });
});
