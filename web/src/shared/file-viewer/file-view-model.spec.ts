import { describe, expect, it } from 'vitest';
import type { ToolCallDetail, ToolFileSnapshot } from '../../core/models/file-view.models';
import { REGISTERED_SHIKI_LANGS } from '../../components/ui/shiki-highlight';
import { LANGUAGES, languageFor } from './file-language';
import {
  ViewerCall,
  diffContent,
  filesOf,
  fragments,
  inputTruncated,
  looksCut,
  recordedFile,
  requestKey,
  samePath,
  snapshotNote,
} from './file-view-model';

/** A recorded file snapshot: the hub sends every flag. */
function snap(over: Partial<ToolFileSnapshot> & Pick<ToolFileSnapshot, 'path'>): ToolFileSnapshot {
  return { has_before: false, has_after: false, created: false, truncated: false, binary: false, ...over };
}

const WRITE: ViewerCall = {
  id: 'w1',
  name: 'Write',
  kind: 'edit',
  status: 'completed',
  input: JSON.stringify({ file_path: '/r/syre/a.go', content: 'package a\n\nfunc A() {}\n' }),
};
const EDIT: ViewerCall = {
  id: 'e1',
  name: 'Edit',
  kind: 'edit',
  status: 'completed',
  input: JSON.stringify({
    file_path: '/r/syre/a.go',
    old_string: 'func A() {}',
    new_string: 'func A() int { return 1 }',
  }),
};
const READ: ViewerCall = {
  id: 'r1',
  name: 'Read',
  kind: 'read',
  status: 'completed',
  input: JSON.stringify({ file_path: '/r/syre/a.go', offset: 40, limit: 2 }),
  output: '    40\tline forty\n    41\tline forty-one',
};
const PATCH: ViewerCall = {
  id: 'p1',
  name: 'apply_patch',
  kind: 'edit',
  status: 'completed',
  input:
    '*** Begin Patch\n*** Update File: web/a.ts\n@@\n-const a = 1;\n+const a = 2;\n*** Add File: web/b.ts\n+export const b = 1;\n*** End Patch',
};

describe('the file a call recorded', () => {
  it('is a Write’s content', () => {
    expect(recordedFile(WRITE, null, '/r/syre/a.go')).toEqual({
      text: 'package a\n\nfunc A() {}\n',
      origin: 'written',
      truncated: false,
      firstLine: 1,
    });
  });

  it('is a Read’s output without line numbers, from its offset', () => {
    const f = recordedFile(READ, null, '/r/syre/a.go')!;
    expect(f.text).toBe('line forty\nline forty-one');
    expect(f.firstLine).toBe(40);
    expect(f.origin).toBe('read');
  });

  it('prefers the snapshot after the call', () => {
    const det: ToolCallDetail = {
      input_truncated: false,
      files: [
        snap({
          path: '/r/syre/a.go',
          before: 'old',
          after: 'new whole file',
          has_before: true,
          has_after: true,
        }),
      ],
    };
    expect(recordedFile(EDIT, det, '/r/syre/a.go')?.text).toBe('new whole file');
    expect(recordedFile(EDIT, det, '/r/syre/a.go')?.origin).toBe('edited');
  });

  it('is none for an edit without a snapshot', () => {
    expect(recordedFile(EDIT, null, '/r/syre/a.go')).toBeNull();
  });

  it('uses the hub’s full input over the capped one, and knows when the input was cut', () => {
    const cut: ViewerCall = {
      ...WRITE,
      input: '{"file_path":"/r/syre/a.go","content":"' + 'x'.repeat(1960) + '…',
    };
    expect(inputTruncated(cut, null)).toBe(true);
    const det: ToolCallDetail = {
      input: JSON.stringify({ file_path: '/r/syre/a.go', content: 'x'.repeat(5000) }),
      input_truncated: false,
    };
    expect(recordedFile(cut, det, '/r/syre/a.go')).toMatchObject({ truncated: false });
    expect(recordedFile(cut, det, '/r/syre/a.go')?.text.length).toBe(5000);
    expect(inputTruncated(cut, { ...det, input_truncated: true })).toBe(true);
  });
});

describe('the change an edit made', () => {
  it('is the whole file when both sides were snapshotted', () => {
    const det: ToolCallDetail = {
      input_truncated: false,
      files: [
        snap({
          path: '/r/syre/a.go',
          before: 'a\nb\n',
          after: 'a\nc\n',
          has_before: true,
          has_after: true,
        }),
      ],
    };
    expect(diffContent(EDIT, det, '/r/syre/a.go')).toEqual({
      original: 'a\nb\n',
      modified: 'a\nc\n',
      whole: true,
      created: false,
    });
  });

  it('falls back to the fragments the edit carries', () => {
    expect(diffContent(EDIT, null, '/r/syre/a.go')).toEqual({
      original: 'func A() {}',
      modified: 'func A() int { return 1 }',
      whole: false,
      created: false,
    });
  });

  it('is none for a Write with no earlier version, and the whole file for an overwrite', () => {
    expect(diffContent(WRITE, null, '/r/syre/a.go')).toBeNull();
    const det: ToolCallDetail = {
      input_truncated: false,
      files: [
        snap({
          path: '/r/syre/a.go',
          before: 'old\n',
          after: 'new\n',
          has_before: true,
          has_after: true,
        }),
      ],
    };
    expect(diffContent(WRITE, det, '/r/syre/a.go')?.whole).toBe(true);
  });

  it('picks the file of a multi-file patch by its (relative) path', () => {
    expect(diffContent(PATCH, null, '/r/syre/web/a.ts')).toMatchObject({
      original: 'const a = 1;',
      modified: 'const a = 2;',
    });
    expect(diffContent(PATCH, null, 'web/b.ts')).toMatchObject({
      original: '',
      modified: 'export const b = 1;',
      created: true,
    });
    expect(filesOf(PATCH, null)).toEqual(['web/a.ts', 'web/b.ts']);
  });

  it('marks the gaps between hunks', () => {
    expect(
      fragments([
        { op: '-', text: 'a' },
        { op: '+', text: 'b' },
        { op: '@', text: '' },
        { op: ' ', text: 'c' },
      ]),
    ).toEqual({ original: 'a\n⋯\nc', modified: 'b\n⋯\nc' });
  });

  it('says why a snapshot is missing', () => {
    expect(snapshotNote({ files: [snap({ path: '/a.png', binary: true })], input_truncated: false }, '/a.png')).toMatch(/binary/);
    expect(snapshotNote({ files: [snap({ path: '/a', truncated: true })], input_truncated: false }, '/a')).toMatch(/too large/);
    expect(snapshotNote(null, '/a')).toBe('');
  });
});

describe('helpers', () => {
  it('matches a relative path to its absolute form by tail segments', () => {
    expect(samePath('/r/syre/web/a.ts', 'web/a.ts')).toBe(true);
    expect(samePath('/r/syre/web/a.ts', 'eb/a.ts')).toBe(false);
    expect(samePath('C:\\r\\a.ts', 'C:/r/a.ts')).toBe(true);
  });

  it('spots the worker’s cut marker only at the cap', () => {
    expect(looksCut('x'.repeat(1995) + '…', 2000)).toBe(true);
    expect(looksCut('short…', 2000)).toBe(false);
  });

  it('keys a request by what identifies the view', () => {
    const a = requestKey({
      source: { scope: 'chats', id: 'c1' },
      path: '/a',
      mode: 'file',
      call: EDIT,
    });
    expect(a).toBe(
      requestKey({
        source: { scope: 'chats', id: 'c1' },
        path: '/a',
        mode: 'file',
        call: { ...EDIT, output: 'later' },
      }),
    );
    expect(a).not.toBe(
      requestKey({ source: { scope: 'chats', id: 'c1' }, path: '/a', mode: 'diff', call: EDIT }),
    );
  });
});

describe('languageFor', () => {
  it('names the language by extension or well-known file name', () => {
    expect(languageFor('/r/web/chat-transcript.component.ts')).toBe('typescript');
    expect(languageFor('C:\\src\\main.go')).toBe('go');
    expect(languageFor('/r/Dockerfile')).toBe('dockerfile');
    expect(languageFor('/r/Containerfile')).toBe('dockerfile');
    expect(languageFor('/r/Makefile')).toBe('makefile');
    expect(languageFor('/r/.env.local')).toBe('ini');
    expect(languageFor('/r/Cargo.toml')).toBe('toml');
    expect(languageFor('/r/package.json')).toBe('json');
    expect(languageFor('/r/README.md')).toBe('markdown');
    expect(languageFor('/r/x.unknownext')).toBe('plaintext');
    expect(languageFor('/r/LICENSE')).toBe('plaintext');
  });

  it('only returns languages the runtime registers', () => {
    const registered = new Set(REGISTERED_SHIKI_LANGS);
    expect(LANGUAGES.filter((l) => !registered.has(l))).toEqual([]);
  });
});
