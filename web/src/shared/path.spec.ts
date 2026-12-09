import { describe, expect, it } from 'vitest';
import { basename, uploadName } from './path';

describe('basename', () => {
  it('takes the last part for either separator, ignoring trailing ones', () => {
    expect(basename('C:\\src\\syre\\')).toBe('syre');
    expect(basename('/home/bryan/src/syre')).toBe('syre');
    expect(basename('syre')).toBe('syre');
    expect(basename('~')).toBe('~');
    expect(basename('')).toBe('');
    expect(basename(undefined)).toBe('');
  });
});

describe('uploadName', () => {
  it("drops an upload's numbered prefix and keeps any other name", () => {
    expect(uploadName('/tmp/uploads/1733700000-ab12-notes-v2.md')).toBe('notes-v2.md');
    expect(uploadName('/tmp/my-notes.md')).toBe('my-notes.md');
  });
});
