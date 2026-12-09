import { Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../../core/app-context';
import { CodeView, type CodeViewHandle, type CodeWidget, type LineSelection } from '../../shared/code-view/CodeView';
import { Contained } from '../../shared/Contained';
import { languageFor } from '../../shared/file-viewer/file-language';
import { Icon } from '../../shared/Icon';
import { BLAME_GUTTER_PX, BlameCell } from '../provenance/BlameGutter';
import type { FileBlame } from '../provenance/provenance.models';
import { CommentComposer, CommentThread, type CommentActions } from '../review/CommentWidgets';
import { commentCommit, fileComments, linesLabel } from '../review/review-logic';
import type { CommentSide, ReviewComment } from '../review/review.models';
import type { SnapshotFile } from '../snapshot/snapshot.models';
import type { RailFile } from './FileRail';
import './Changes.css';
import { errorText } from '../../shared/error-text';

export type PaneMode = 'diff' | 'file';

/** A review's comments on the pane's file and what can be done with them. */
export interface PaneReview {
  comments: readonly ReviewComment[];
  actions: CommentActions;
  add: (c: { side: CommentSide; start: number; end: number; commit: string; to: string; body: string }) => Promise<void>;
  onToggleSeen: (seen: boolean) => void;
}

/** Where the pane reads its file: a new key (a new range) reads it again. */
export interface FileSource {
  key: string;
  /** The file on both sides of the range (sinceSeen: from where the person last saw it). */
  load: (sinceSeen: boolean) => Promise<SnapshotFile>;
}

export interface FilePaneProps {
  file: RailFile;
  source: FileSource;
  split: boolean;
  /** Agent Blame on: the repo whose shadow repo has the commit. */
  blameRepo?: string | null;
  review?: PaneReview;
  /** A line to bring into view (new side; nonce re-asks the same line). */
  reveal?: { line: number; nonce: number } | null;
  onBack?: () => void;
  onNavigate: (href: string) => void;
  /** Extra buttons in the pane's header. */
  actions?: JSX.Element;
}

type Loaded = { state: 'loading' } | { state: 'ok'; view: SnapshotFile } | { state: 'error'; message: string };

function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

/**
 * One changed file of the drawer: its diff (or the file at the range's end) in the
 * virtualized code view, with the Agent Blame gutter, a review's inline comments, the
 * seen toggle and "since I last saw it". Binary and capped sides show a placeholder.
 */
export function FilePane(props: FilePaneProps) {
  const app = useApp();
  let handle: CodeViewHandle | undefined;

  const [loaded, setLoaded] = createSignal<Loaded>({ state: 'loading' });
  const [mode, setMode] = createSignal<PaneMode>('diff');
  const [sinceSeen, setSinceSeen] = createSignal(false);
  const [composer, setComposer] = createSignal<LineSelection | { side: 'file'; start: 0; end: 0 } | null>(null);
  const [blame, setBlame] = createSignal<{ state: 'off' } | { state: 'loading' } | { state: 'ok'; blame: FileBlame } | { state: 'error'; message: string }>({ state: 'off' });

  // A new range or file reads again; the same source handed down again does not.
  const source = createMemo(() => props.source, { equals: (a: FileSource, b: FileSource) => a.key === b.key });
  createEffect(
    () => ({ src: source(), since: sinceSeen() }),
    ({ src, since }) => {
      let live = true;
      setLoaded({ state: 'loading' });
      setComposer(null);
      src
        .load(since)
        .then((view) => live && setLoaded({ state: 'ok', view }))
        .catch((e: unknown) => live && setLoaded({ state: 'error', message: errorText(e, 'The file could not be read') }));
      return () => {
        live = false;
      };
    },
  );

  // A different file starts as its diff, from the range's own start.
  // The key through a memo: the file's entry is rebuilt whenever the diff is read again, and
  // an effect reruns its apply with its compute, which would drop the person's mode.
  const fileKey = createMemo(() => props.file.key);
  createEffect(
    fileKey,
    () => {
      setMode('diff');
      setSinceSeen(false);
    },
  );

  const view = createMemo(() => {
    const l = loaded();
    return l.state === 'ok' ? l.view : null;
  });
  const lang = createMemo(() => languageFor(props.file.path));
  const binary = createMemo(() => {
    const v = view();
    return !!v && ((v.before.exists && v.before.binary) || (v.after.exists && v.after.binary));
  });
  const truncated = createMemo(() => {
    const v = view();
    return !!v && (v.before.truncated || v.after.truncated);
  });
  const deleted = createMemo(() => !!view() && !view()!.after.exists);

  // Blame: the file at the range's end, one request per (repo, path, commit).
  createEffect(
    () => ({ repo: props.blameRepo ?? '', v: view(), bin: binary() }),
    ({ repo, v, bin }) => {
      if (!repo || !v || bin || !v.after.exists) {
        setBlame({ state: 'off' });
        return;
      }
      let live = true;
      setBlame({ state: 'loading' });
      app.provenanceApi
        .blameFile(repo, v.path, v.to)
        .then((b) => live && setBlame({ state: 'ok', blame: b }))
        .catch((e: unknown) => live && setBlame({ state: 'error', message: errorText(e, 'Blame failed') }));
      return () => {
        live = false;
      };
    },
  );

  const blameData = createMemo(() => {
    const b = blame();
    return b.state === 'ok' ? b.blame : null;
  });

  const grouped = createMemo(() => {
    const v = view();
    if (!props.review || !v) return null;
    return fileComments(props.review.comments, props.file.path, { from: v.from, to: v.to }, props.file.oldPath);
  });

  const markedLines = createMemo(() => {
    const set = new Set<string>();
    const g = grouped();
    if (!g) return set;
    for (const list of g.lines.values()) {
      for (const c of list) for (let l = c.line_start; l <= c.line_end; l++) set.add(`${c.side}:${l}`);
    }
    return set;
  });

  const addComment = async (side: CommentSide, start: number, end: number, body: string) => {
    const v = view();
    const r = props.review;
    if (!v || !r) return;
    await r.add({ side, start, end, commit: commentCommit(side, { from: v.from, to: v.to }), to: v.to, body });
    setComposer(null);
  };

  const widgets = createMemo<CodeWidget[]>(() => {
    const g = grouped();
    const r = props.review;
    if (!g || !r) return [];
    const out: CodeWidget[] = [];
    for (const [key, list] of g.lines) {
      const [side, line] = key.split(':') as ['old' | 'new', string];
      out.push({ key: `t:${key}`, side, line: Number(line), render: () => <CommentThread comments={list} actions={r.actions} /> });
    }
    const c = composer();
    if (c && c.side !== 'file') {
      out.push({
        key: `compose:${c.side}:${c.end}`,
        side: c.side,
        line: c.end,
        render: () => (
          <div class="border-y border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-2">
            <div class="max-w-[760px]">
              <CommentComposer
                label={`Comment on ${c.side === 'old' ? 'old ' : ''}${linesLabel(c.start, c.end)}`}
                onSave={(body) => addComment(c.side, c.start, c.end, body)}
                onCancel={() => setComposer(null)}
              />
            </div>
          </div>
        ),
      });
    }
    return out;
  });

  // Bring a guide's ref into view once the file is shown.
  createEffect(
    () => ({ r: props.reveal, ok: !!view() }),
    ({ r, ok }) => {
      if (!r || !ok || r.line <= 0) return;
      queueMicrotask(() => handle?.revealLine('new', r.line));
    },
  );

  const showDiff = () => mode() === 'diff';

  return (
    <section class="flex h-full min-h-0 flex-col" aria-label={`File ${props.file.path}`} data-testid="changes-file-pane" data-path={props.file.path}>
      <header class="flex flex-wrap items-center gap-2 border-b border-[var(--sy-hairline)] px-3 py-1.5 shrink-0">
        <Show when={props.onBack}>
          {(back) => (
            <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Back to the files" data-testid="changes-back" onClick={() => back()()}>
              <Icon name="chevron-right" size={13} class="rotate-180" />
            </button>
          )}
        </Show>
        <h3 class="m-0 min-w-0 flex-1 truncate font-mono-ide fs-12.5 font-medium text-[var(--sy-text)]" title={props.file.path}>
          <Show when={props.file.oldPath && props.file.oldPath !== props.file.path}>
            <span class="text-[var(--sy-text-muted)]">{props.file.oldPath} → </span>
          </Show>
          {props.file.path}
        </h3>
        <div class="flex rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] p-0.5" role="group" aria-label="Show">
          <button type="button" class="sy-ch-seg" aria-pressed={mode() === 'diff' ? 'true' : 'false'} data-testid="changes-show-diff" onClick={() => setMode('diff')}>
            Changes
          </button>
          <button
            type="button"
            class="sy-ch-seg"
            aria-pressed={mode() === 'file' ? 'true' : 'false'}
            data-testid="changes-show-file"
            onClick={() => setMode('file')}
          >
            File
          </button>
        </div>
        <Show when={props.review && props.file.seen !== undefined}>
          <label class="inline-flex items-center gap-1 fs-11.5 text-[var(--sy-text-secondary)] cursor-pointer">
            <input
              type="checkbox"
              class="accent-[var(--sy-blue)]"
              checked={!!props.file.seen}
              data-testid="changes-pane-seen"
              onChange={(e) => props.review?.onToggleSeen(e.currentTarget.checked)}
            />
            Seen
          </label>
        </Show>
        <Show when={props.review}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="comment-on-file"
            onClick={() => setComposer({ side: 'file', start: 0, end: 0 })}
          >
            <Icon name="edit" size={11} /> Comment on file
          </button>
        </Show>
        {props.actions}
      </header>

      <Show when={props.file.changedSinceSeen || truncated() || blame().state === 'error' || blame().state === 'loading'}>
        <div class="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-[var(--sy-hairline)] px-3 py-1 fs-11.5 text-[var(--sy-text-secondary)] shrink-0">
          <Show when={props.file.changedSinceSeen}>
            <span class="inline-flex items-center gap-1 text-[var(--sy-amber)]" data-testid="changes-changed-since-seen">
              <Icon name="refresh" size={11} /> Changed since you saw it
            </span>
            <label class="inline-flex items-center gap-1 cursor-pointer">
              <input type="checkbox" class="accent-[var(--sy-blue)]" checked={sinceSeen()} data-testid="changes-since-seen" onChange={(e) => setSinceSeen(e.currentTarget.checked)} />
              Since I last saw it
            </label>
          </Show>
          <Show when={truncated()}>
            <span class="text-[var(--sy-amber)]">Only the first 1 MiB of a side is shown.</span>
          </Show>
          <Show when={blame().state === 'loading'}>
            <span role="status">Reading blame…</span>
          </Show>
          <Show when={(() => { const b = blame(); return b.state === 'error' ? b.message : undefined; })()}>
            {(m) => (
              <span class="text-[var(--sy-amber)]" role="alert" data-testid="blame-error">
                Blame: {m()}
              </span>
            )}
          </Show>
        </div>
      </Show>

      <Show when={grouped() && (grouped()!.file.length > 0 || grouped()!.elsewhere.length > 0 || composer()?.side === 'file')}>
        <div class="max-h-[40%] shrink-0 overflow-y-auto">
          <Show when={composer()?.side === 'file'}>
            <div class="border-b border-[var(--sy-hairline)] px-3 py-2">
              <div class="max-w-[760px]">
                <CommentComposer label="Comment on the whole file" onSave={(body) => addComment('file', 0, 0, body)} onCancel={() => setComposer(null)} />
              </div>
            </div>
          </Show>
          <Show when={grouped()!.file.length > 0 && props.review}>
            <CommentThread comments={grouped()!.file} actions={props.review!.actions} label="On the file" />
          </Show>
          <Show when={grouped()!.elsewhere.length > 0 && props.review}>
            <CommentThread comments={grouped()!.elsewhere} actions={props.review!.actions} showLines label="On other versions of the file" />
          </Show>
        </div>
      </Show>

      <div class="relative min-h-0 flex-1">
        <Switch>
          <Match when={loaded().state === 'loading'}>
            <div class="absolute inset-0 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">
              Loading…
            </div>
          </Match>
          <Match when={(() => { const l = loaded(); return l.state === 'error' ? l.message : undefined; })()}>
            {(m) => (
              <div class="absolute inset-0 flex items-center justify-center p-6 text-center fs-12.5 text-[var(--sy-red)]" role="alert">
                {m()}
              </div>
            )}
          </Match>
          <Match when={binary()}>
            <div class="absolute inset-0 flex flex-col items-center justify-center gap-1 p-6 text-center fs-12.5 text-[var(--sy-text-secondary)]" role="status" data-testid="changes-binary">
              <Icon name="file" size={18} />
              <span>Binary file</span>
              <span class="fs-11.5 text-[var(--sy-text-muted)]">
                {view()!.before.exists ? formatBytes(view()!.before.size) : 'new'} → {view()!.after.exists ? formatBytes(view()!.after.size) : 'deleted'}
              </span>
            </div>
          </Match>
          <Match when={view()}>
            {(v) => (
              <Contained name="This file">
                <div class="absolute inset-0">
                  <CodeView
                    before={showDiff() ? (v().before.text ?? '') : undefined}
                    after={showDiff() ? (v().after.text ?? '') : undefined}
                    text={showDiff() ? undefined : ((deleted() ? v().before.text : v().after.text) ?? '')}
                    lang={lang()}
                    theme={app.theme.resolved()}
                    split={props.split}
                    foldUnchanged={true}
                    label={`${showDiff() ? 'Changes to' : 'Contents of'} ${props.file.path}`}
                    gutter={
                      blameData()
                        ? {
                            width: BLAME_GUTTER_PX,
                            cell: (c) => (
                              <BlameCell
                                blame={blameData()!}
                                at={{ repo: props.blameRepo ?? '', path: v().path, commit: v().to }}
                                line={c.line}
                                firstVisible={c.firstVisible}
                                onNavigate={props.onNavigate}
                              />
                            ),
                          }
                        : undefined
                    }
                    widgets={widgets()}
                    onLineAction={props.review ? (sel) => setComposer(sel) : undefined}
                    lineActionLabel="Comment on"
                    marked={(side, line) => markedLines().has(`${side}:${line}`)}
                    handleRef={(h) => (handle = h)}
                  />
                </div>
              </Contained>
            )}
          </Match>
        </Switch>
      </div>
    </section>
  );
}
