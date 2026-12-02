import { describe, expect, it } from 'vitest';
import { FSEntry, Worker } from '../../../core/models/syre.models';
import {
  applyMentionReplacement,
  atMentionAtCursor,
  buildRemoteFSQuery,
  filterMentionWorkers,
  formatFSEntryOption,
  formatWorkerOption,
  parseAtMention,
  toScpPath,
} from './at-mentions';

function worker(id: string, name: string, overrides: Partial<Worker> = {}): Worker {
  return {
    id,
    sid: `m-${id}`,
    name,
    host_group: id,
    os: 'linux',
    arch: 'amd64',
    isolation: 'host',
    agents: ['agy'],
    status: 'online',
    max_concurrent: 4,
    active_tasks: 0,
    last_seen_at: '',
    ...overrides,
  } as Worker;
}

describe('at-mentions', () => {
  const workers = [
    worker('w-daybreak', 'Daybreak', { os: 'windows' }),
    worker('w-boca', 'bocabox', { os: 'linux', ssh_target: 'bryan@bocabox.local' }),
    worker('w-off', 'sleepy', { status: 'offline' }),
  ];

  it('extracts @mention token at cursor and ignores email addresses', () => {
    expect(atMentionAtCursor('@', 1)).toEqual({ start: 0, end: 1, token: '' });
    expect(atMentionAtCursor('check @boca', 11)).toEqual({ start: 6, end: 11, token: 'boca' });
    expect(atMentionAtCursor('compare @bocabox:~/src/a.ts and @src/b.ts', 27)).toEqual({
      start: 8,
      end: 27,
      token: 'bocabox:~/src/a.ts',
    });
    expect(atMentionAtCursor('email user@example.com', 22)).toBeNull();
    expect(atMentionAtCursor('hello @boca ', 12)).toBeNull();
  });

  it('converts Windows paths to SCP/SSH-style paths', () => {
    expect(toScpPath('C:\\Users\\Bryan\\src\\oss\\test.txt')).toBe('/c/Users/Bryan/src/oss/test.txt');
    expect(toScpPath('D:/work/app.go')).toBe('/d/work/app.go');
    expect(toScpPath('/home/bryan/src/test.txt')).toBe('/home/bryan/src/test.txt');
  });

  it('parses remote host:path, local paths, and general queries', () => {
    const remote = parseAtMention('bocabox:~/src/oss/test.txt', workers);
    expect(remote).toEqual({
      kind: 'remote-path',
      host: 'bocabox',
      worker: workers[1],
      path: '~/src/oss/test.txt',
    });

    const winRemote = parseAtMention('daybreak:/c/Users/Bryan/src/oss/', workers);
    expect(winRemote).toEqual({
      kind: 'remote-path',
      host: 'daybreak',
      worker: workers[0],
      path: '/c/Users/Bryan/src/oss/',
    });

    expect(parseAtMention('~/src/oss/', workers)).toEqual({ kind: 'local-path', path: '~/src/oss/' });
    expect(parseAtMention('src/app/', workers)).toEqual({ kind: 'local-path', path: 'src/app/' });
    expect(parseAtMention('boca', workers)).toEqual({ kind: 'general', query: 'boca' });
  });

  it('builds /api/fs/list queries for remote online hosts and local paths', () => {
    const remote = parseAtMention('bocabox:~/src/oss/te', workers);
    expect(buildRemoteFSQuery(remote, 'w-daybreak', 'C:\\Users\\Bryan')).toEqual({
      workerId: 'w-boca',
      path: '~/src/oss/te',
    });

    const offline = parseAtMention('sleepy:~/src', workers);
    expect(buildRemoteFSQuery(offline, 'w-daybreak', 'C:\\Users\\Bryan')).toBeNull();

    const localRel = parseAtMention('src/app', workers);
    expect(buildRemoteFSQuery(localRel, 'w-daybreak', 'C:\\Users\\Bryan\\repo')).toEqual({
      workerId: 'w-daybreak',
      path: 'C:\\Users\\Bryan\\repo/src/app',
    });
  });

  it('formats remote and local file/dir options with SCP-style paths', () => {
    const entry: FSEntry = { name: 'test.txt', path: 'C:\\Users\\Bryan\\src\\oss\\test.txt', is_dir: false };
    const winRemote = parseAtMention('daybreak:/c/Users/Bryan/src/oss/te', workers);
    expect(formatFSEntryOption(entry, winRemote)).toMatchObject({
      kind: 'file',
      insertText: '@daybreak:/c/Users/Bryan/src/oss/test.txt ',
      keepOpen: false,
    });

    const dirEntry: FSEntry = { name: 'oss', path: '/home/bryan/src/oss', is_dir: true };
    const linuxRemote = parseAtMention('bocabox:~/src/', workers);
    expect(formatFSEntryOption(dirEntry, linuxRemote)).toMatchObject({
      kind: 'dir',
      insertText: '@bocabox:~/src/oss/',
      keepOpen: true,
    });

    expect(formatWorkerOption(workers[1])).toMatchObject({
      kind: 'machine',
      insertText: '@bocabox:',
      keepOpen: true,
      offline: false,
    });
  });

  it('filters workers ranking online and prefix matches first', () => {
    expect(filterMentionWorkers(workers, '').map((w) => w.name)).toEqual(['bocabox', 'Daybreak', 'sleepy']);
    expect(filterMentionWorkers(workers, 'bo').map((w) => w.name)).toEqual(['bocabox']);
  });

  it('replaces only the active @token and returns updated caret', () => {
    const tok = atMentionAtCursor('check @boca please', 11)!;
    expect(applyMentionReplacement('check @boca please', tok, '@bocabox:')).toEqual({
      draft: 'check @bocabox: please',
      caret: 15,
    });
  });
});
