import { describe, expect, it } from 'vitest';
import { checkoutLocality, normalizeRemote, switchHeadline, switchable } from '../chat/switch/machine-switch-logic';
import { blameCell, blameLabel, blameTone, commentMeta, commentWhere, confidenceText, rangeAt, turnHref, workHref } from '../provenance/blame-logic';
import type { BlameRange, ProvenanceComment, ProvenanceMerge } from '../provenance/provenance.models';
import {
  canRequestChanges,
  countComments,
  fileComments,
  guideTarget,
  nextUnseen,
  requestChangesLabel,
  scopeOptions,
  seenProgress,
  upsertComment,
  withSeen,
} from '../review/review-logic';
import type { ReviewComment, ReviewFileEntry, ReviewRepoDiff } from '../review/review.models';
import { applyTurnSnapshot, statsLabel, turnBadge, turnOf } from '../snapshot/snapshot-logic';
import type { ChatSnapshots, RepoSnapshot } from '../snapshot/snapshot.models';

const counts = { open: 0, sent: 0, resolved: 0, outdated: 0 };

function entry(path: string, seen: boolean, extra: Partial<ReviewFileEntry> = {}): ReviewFileEntry {
  return { path, status: 'modified', insertions: 1, deletions: 0, seen, comments: counts, new_blob: `b-${path}`, ...extra };
}

function repoDiff(files: ReviewFileEntry[], extra: Partial<ReviewRepoDiff> = {}): ReviewRepoDiff {
  return {
    repo_id: 'r1',
    repo: 'api',
    scope: 'merge_base',
    from: 'f0',
    to: 't0',
    stats: { files_changed: files.length, insertions: 0, deletions: 0 },
    files,
    seen_files: files.filter((f) => f.seen).length,
    ...extra,
  };
}

function comment(id: string, extra: Partial<ReviewComment>): ReviewComment {
  return {
    id,
    sid: `rc${id}`,
    subject_kind: 'issue',
    subject_id: 'i1',
    repo_id: 'r1',
    repo: 'api',
    path: 'a.go',
    side: 'new',
    line_start: 1,
    line_end: 1,
    commit: 't0',
    to: 't0',
    author: 'me',
    body: 'x',
    status: 'open',
    created_at: `2026-12-07T10:00:0${id}Z`,
    updated_at: '2026-12-07T10:00:00Z',
    ...extra,
  };
}

function row(seq: number, repo: string, extra: Partial<RepoSnapshot> = {}): RepoSnapshot {
  return {
    id: `${seq}-${repo}`,
    chat_id: 'c1',
    seq,
    turn_id: `turn-${seq}`,
    repo_id: repo,
    repo,
    machine_id: 'm',
    state: 'stored',
    stats: { files_changed: 1, insertions: 2, deletions: 1 },
    files: [],
    skipped: [],
    created_at: '2026-12-07T10:00:00Z',
    ...extra,
  };
}

describe('turn snapshots', () => {
  it('labels a turn with its changes', () => {
    expect(statsLabel({ files_changed: 3, insertions: 42, deletions: 8 })).toBe('+42 −8 · 3 files');
    expect(statsLabel({ files_changed: 1, insertions: 0, deletions: 0 })).toBe('+0 −0 · 1 file');
  });

  it('merges live rows into the chat and sums the turn', () => {
    let v: ChatSnapshots = { chat_id: 'c1', chat_sid: 'cabcde', latest_seq: 0, turns: [] };
    v = applyTurnSnapshot(v, row(2, 'web', { state: 'pending', stats: { files_changed: 0, insertions: 0, deletions: 0 } }));
    expect(turnBadge(v.turns[0])).toEqual({ kind: 'pending' });
    v = applyTurnSnapshot(v, row(2, 'web'));
    v = applyTurnSnapshot(v, row(2, 'api'));
    v = applyTurnSnapshot(v, row(1, 'api'));
    expect(v.turns.map((t) => t.seq)).toEqual([1, 2]);
    expect(v.latest_seq).toBe(2);
    expect(v.turns[1].repos.map((r) => r.repo)).toEqual(['api', 'web']);
    expect(v.turns[1].stats).toEqual({ files_changed: 2, insertions: 4, deletions: 2 });
    expect(turnOf(v, 'turn-2')?.seq).toBe(2);
    expect(turnOf(v, 'nope')).toBeUndefined();
  });

  it('says when a turn has no snapshot or failed', () => {
    const base: ChatSnapshots = { chat_id: 'c1', chat_sid: 'c', latest_seq: 0, turns: [] };
    const none = applyTurnSnapshot(base, row(1, 'api', { state: 'none', error: 'out of time' }));
    expect(turnBadge(none.turns[0])).toEqual({ kind: 'none', error: 'out of time' });
    const failed = applyTurnSnapshot(base, row(1, 'api', { state: 'failed', error: 'gone' }));
    expect(turnBadge(failed.turns[0])).toEqual({ kind: 'failed', error: 'gone' });
    const skipped = applyTurnSnapshot(base, row(1, 'api', { skipped: [{ path: 'big.bin', size: 9e6, reason: 'file_too_large' }] }));
    expect(turnBadge(skipped.turns[0])).toMatchObject({ kind: 'changes', skipped: [{ path: 'big.bin' }] });
  });
});

describe('seen state', () => {
  const files = [entry('a', true), entry('b', false), entry('c', true), entry('d', false)];

  it('steps to the next and previous unseen file, wrapping', () => {
    expect(nextUnseen(files, 0, 1)).toBe(1);
    expect(nextUnseen(files, 1, 1)).toBe(3);
    expect(nextUnseen(files, 3, 1)).toBe(1);
    expect(nextUnseen(files, 1, -1)).toBe(3);
    expect(nextUnseen([entry('a', true)], 0, 1)).toBe(-1);
  });

  it('counts progress and keeps it right when a file is marked', () => {
    const r = repoDiff(files);
    expect(seenProgress([r])).toEqual({ seen: 2, total: 4 });
    const marked = withSeen(r, 'b', true, 't0');
    expect(marked.seen_files).toBe(3);
    expect(marked.files[1]).toMatchObject({ seen: true, seen_commit: 't0' });
    expect(withSeen(marked, 'b', true, 't0').seen_files).toBe(3);
    expect(withSeen(marked, 'a', false, 't0').seen_files).toBe(2);
  });
});

describe('comments', () => {
  const range = { from: 'f0', to: 't0' };

  it('hangs a comment at its line when written on this diff, else with the other versions', () => {
    const list = [
      comment('1', { line_start: 3, line_end: 5 }),
      comment('2', { side: 'old', commit: 'f0', line_end: 2 }),
      comment('3', { side: 'file', line_start: 0, line_end: 0 }),
      comment('4', { commit: 'older', status: 'outdated', sent_round: 1 }),
      comment('5', { path: 'other.go' }),
      comment('6', { path: 'old-name.go', line_end: 5 }),
    ];
    const g = fileComments(list, 'a.go', range, 'old-name.go');
    expect([...g.lines.keys()]).toEqual(['new:5', 'old:2']);
    expect(g.lines.get('new:5')!.map((c) => c.id)).toEqual(['1', '6']);
    expect(g.file.map((c) => c.id)).toEqual(['3']);
    expect(g.elsewhere.map((c) => c.id)).toEqual(['4']);
  });

  it('counts by status and replaces edited comments', () => {
    const list = [comment('1', {}), comment('2', { status: 'sent' })];
    expect(countComments(list)).toEqual({ open: 1, sent: 1, resolved: 0, outdated: 0 });
    const edited = upsertComment(list, { ...list[0], body: 'new' });
    expect(edited.map((c) => c.body)).toEqual(['new', 'x']);
    expect(upsertComment(list, comment('3', {}))).toHaveLength(3);
  });

  it('enables Request changes with an open comment or a note', () => {
    expect(canRequestChanges(0, '  ')).toBe(false);
    expect(canRequestChanges(2, '')).toBe(true);
    expect(canRequestChanges(0, 'fix it')).toBe(true);
    expect(requestChangesLabel(2)).toBe('Request changes (2)');
    expect(scopeOptions(false).map((o) => o.value)).not.toContain('since_verdict');
    expect(scopeOptions(true).map((o) => o.value)).toContain('since_verdict');
  });
});

describe('guide refs', () => {
  const repos = [repoDiff([entry('a.go', false), entry('b.go', false, { old_path: 'old-b.go' })]), repoDiff([entry('x.ts', false)], { repo: 'web', repo_id: 'r2' })];

  it('maps a ref to its repo, file and line', () => {
    expect(guideTarget({ repo: 'api', path: 'b.go', start: 7, end: 9 }, repos)).toEqual({ repo: 0, file: 1, line: 7 });
    expect(guideTarget({ repo: 'web', path: 'x.ts', start: 0, end: 0 }, repos)).toEqual({ repo: 1, file: 0, line: 0 });
    expect(guideTarget({ repo: 'api', path: 'old-b.go', start: 1, end: 1 }, repos)).toEqual({ repo: 0, file: 1, line: 1 });
    expect(guideTarget({ repo: 'api', path: 'missing.go', start: 1, end: 1 }, repos)).toBeNull();
    // A single repo's ref without a known repo name still lands.
    expect(guideTarget({ repo: '', path: 'a.go', start: 2, end: 2 }, [repos[0]])).toEqual({ repo: 0, file: 0, line: 2 });
  });
});

describe('blame ranges', () => {
  const ranges: BlameRange[] = [
    { start: 1, end: 3, confidence: 'exact', merge: 'm1', seq: 2, chat_sid: 'cabcde', turn_id: 't-2' },
    { start: 4, end: 4, confidence: 'none', merge: '' },
    { start: 5, end: 9, confidence: 'fingerprint', merge: 'm2', seq: 1 },
  ];
  const merge: ProvenanceMerge = { id: 'm1', repo_id: 'r', issue_sid: 'i7qk3m', agent: 'claude', decisions: [], state: 'recorded', merged_at: '' };

  it('finds the range of a line and labels its first line', () => {
    expect(rangeAt(ranges, 2)?.merge).toBe('m1');
    expect(rangeAt(ranges, 7)?.merge).toBe('m2');
    expect(rangeAt(ranges, 10)).toBeUndefined();
    expect(blameCell(ranges, 1, false)).toMatchObject({ label: true, last: false });
    expect(blameCell(ranges, 2, false)).toMatchObject({ label: false });
    // A range that started above the window shows its label on the first visible line.
    expect(blameCell(ranges, 6, true)).toMatchObject({ label: true });
    expect(blameCell(ranges, 9, false)).toMatchObject({ last: true });
    expect(blameCell(ranges, 4, false)).toBeNull();
    expect(blameCell(ranges, null, true)).toBeNull();
  });

  it('says who and how sure, never certain for a fingerprint', () => {
    expect(blameLabel(ranges[0], merge)).toBe('I7QK3M · claude · turn 2');
    expect(blameTone('exact')).toBe('solid');
    expect(blameTone('trailer')).toBe('trailer');
    expect(blameTone('fingerprint')).toBe('probable');
    expect(confidenceText('fingerprint')).toMatch(/Probable/);
    expect(turnHref('CABCDE', 't-2')).toBe('/cabcde?turn=t-2');
    expect(workHref(merge)).toBe('/i7qk3m');
  });

  it('says where a review comment is and which round sent it', () => {
    const c: ProvenanceComment = { id: 'rc1', path: 'a.go', side: 'new', author: 'alice', body: 'Return the count.', status: 'outdated', at: '', round: 2 };
    expect(commentWhere({ ...c, anchor: 'line' })).toBe('on this line');
    expect(commentWhere({ ...c, anchor: 'hunk', start: 4, end: 6 })).toBe('on lines 4–6');
    expect(commentWhere({ ...c, anchor: 'hunk', start: 4, end: 4 })).toBe('on line 4');
    expect(commentWhere({ ...c, side: 'file', anchor: 'file' })).toBe('on the file');
    expect(commentMeta(c)).toBe('round 2 · outdated');
    expect(commentMeta({ ...c, round: undefined, status: 'resolved' })).toBe('resolved');
  });
});

describe('machine switch', () => {
  it('moves only between turns', () => {
    expect(switchable('idle')).toBe(true);
    expect(switchable('dormant')).toBe(true);
    expect(switchable('working')).toBe(false);
    expect(switchable('suspended')).toBe(false);
  });

  it('finds checkouts of the chat’s repos by remote', () => {
    expect(normalizeRemote('git@github.com:Acme/API.git')).toBe(normalizeRemote('https://github.com/acme/api'));
    const w = { facts: { checkouts: [{ path: '/src/api', remote_url: 'git@github.com:acme/api.git' }] } } as Parameters<typeof checkoutLocality>[0];
    expect(checkoutLocality(w, [{ remote_url: 'https://github.com/acme/api.git' }])).toBe('local');
    expect(checkoutLocality(w, [{ remote_url: 'https://github.com/acme/api' }, { remote_url: 'https://github.com/acme/web' }])).toBe('partial');
    expect(checkoutLocality(w, [{ remote_url: 'https://github.com/acme/web' }])).toBe('clone');
    expect(checkoutLocality(w, [])).toBeNull();
  });

  it('says how the conversation came along', () => {
    expect(switchHeadline({ from: 'a', to: 'b', from_name: 'desk', to_name: 'mini', session: 'native' })).toEqual({
      title: 'Moved from desk to mini',
      how: 'session came along',
    });
    expect(switchHeadline({ from: 'a', to: 'b', session: 'replay', replay_turns: 3, replay_omitted: 2 }).how).toBe('new session, 3 turns replayed (2 older left out)');
  });
});
