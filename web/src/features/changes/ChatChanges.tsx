import { isPhoneWidth } from '../../views/media';
import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { statsLabel } from '../snapshot/snapshot-logic';
import type { SnapshotApiService } from '../snapshot/snapshot-api.service';
import type { DiffScope, SnapshotDiff, SnapshotRange } from '../snapshot/snapshot.models';
import { ChangesShell } from './ChangesShell';
import { FilePane, type FileSource } from './FilePane';
import type { RailFile } from './FileRail';
import { splitPreference } from './split-preference';
import { errorText } from '../../shared/error-text';
import { shortSha } from '../../shared/digest';

const SCOPES: { value: Exclude<DiffScope, 'commits'>; label: string }[] = [
  { value: 'merge_base', label: 'Whole change' },
  { value: 'last_commit', label: 'Uncommitted' },
  { value: 'last_turn', label: 'Last turn' },
  { value: 'turn_range', label: 'Turns…' },
];

/** Where the pane reads a file of a chat's diff. */
function chatFileSource(api: SnapshotApiService, chat: string, range: SnapshotRange, diff: SnapshotDiff, file: RailFile): FileSource {
  return { key: `${diff.from}..${diff.to}:${file.key}`, load: () => api.file(chat, range, file.path, file.oldPath) };
}

export interface ChatChangesProps {
  chatId: string;
  range: SnapshotRange;
  title?: string;
  onClose: () => void;
  onNavigate: (href: string) => void;
}

/**
 * A chat's changes from the hub's shadow repo (D1): one turn, from a turn on, the whole
 * change, the uncommitted work, or two commits; any repo of the chat. Works while the
 * chat's machine is asleep.
 */
export function ChatChanges(props: ChatChangesProps) {
  const app = useApp();
  const split = splitPreference();
  const [range, setRange] = createSignal<SnapshotRange>(() => props.range);
  const [diff, setDiff] = createSignal<{ state: 'loading' } | { state: 'ok'; diff: SnapshotDiff } | { state: 'error'; message: string }>({ state: 'loading' });
  const [selected, setSelected] = createSignal<string | null>(null);
  const [blameOn, setBlameOn] = createSignal(false);

  createEffect(
    () => props.chatId,
    (id) => app.changes.ensure(id),
  );
  const snaps = createMemo(() => app.changes.snapshotsOf(props.chatId));
  const turns = createMemo(() => (snaps()?.turns ?? []).filter((t) => t.repos.some((r) => r.state === 'stored')));
  const repos = createMemo(() => {
    const names = new Set<string>();
    for (const t of snaps()?.turns ?? []) for (const r of t.repos) names.add(r.repo);
    return [...names].sort();
  });

  // A chat in several repos names one: the first, until the person picks.
  createEffect(
    () => ({ repos: repos(), r: range() }),
    ({ repos: rs, r }) => {
      if (rs.length > 1 && !r.repo) setRange({ ...r, repo: rs[0] });
    },
  );

  // Each part through a memo: props.chatId reads the chat's row, replaced on every fleet
  // update, and an effect reruns its apply with its compute, which would read the diff
  // again for a change that is not one.
  const chatId = createMemo(() => props.chatId);
  const latestSeq = createMemo(() => snaps()?.latest_seq ?? 0);
  const severalRepos = createMemo(() => repos().length > 1);
  createEffect(
    () => ({ chat: chatId(), r: range(), latest: latestSeq(), several: severalRepos() }),
    ({ chat, r, several }) => {
      // A chat in several repos names one (the effect above picks it first).
      if (several && !r.repo) return;
      let live = true;
      setDiff((d) => (d.state === 'ok' ? d : { state: 'loading' }));
      app.snapshotApi
        .diff(chat, r)
        .then((d) => {
          if (!live) return;
          setDiff({ state: 'ok', diff: d });
          setSelected((cur) => (cur && d.files.some((f) => f.path === cur) ? cur : isPhoneWidth() ? null : (d.files[0]?.path ?? null)));
        })
        .catch((e: unknown) => live && setDiff({ state: 'error', message: errorText(e, 'The diff could not be read') }));
      return () => {
        live = false;
      };
    },
  );

  const view = createMemo(() => {
    const d = diff();
    return d.state === 'ok' ? d.diff : null;
  });
  const files = createMemo<RailFile[]>(() =>
    (view()?.files ?? []).map((f) => ({
      key: f.path,
      repo: view()!.repo,
      path: f.path,
      oldPath: f.old_path,
      status: f.status,
      insertions: f.insertions,
      deletions: f.deletions,
      binary: f.binary,
    })),
  );
  const current = createMemo(() => files().find((f) => f.key === selected()) ?? null);
  const source = createMemo(() => {
    const f = current();
    const v = view();
    return f && v ? chatFileSource(app.snapshotApi, props.chatId, range(), v, f) : null;
  });

  const setScope = (scope: Exclude<DiffScope, 'commits'>) => {
    const r = range();
    const last = turns().at(-1)?.seq ?? 0;
    if (scope === 'turn_range') setRange({ scope, repo: r.repo, from_seq: r.from_seq || last, to_seq: r.to_seq || 0 });
    else setRange({ scope, repo: r.repo });
  };

  const stepFile = (dir: 1 | -1) => {
    const fs = files();
    if (fs.length === 0) return;
    const i = fs.findIndex((f) => f.key === selected());
    setSelected(fs[(i + dir + fs.length) % fs.length].key);
  };

  const rangeText = createMemo(() => {
    const r = range();
    switch (r.scope) {
      case 'turn_range':
        return r.to_seq && r.to_seq === r.from_seq ? `Turn ${r.from_seq}` : `Turn ${r.from_seq} to ${r.to_seq ? `turn ${r.to_seq}` : 'the latest'}`;
      case 'commits':
        return `${shortSha(r.from)}..${shortSha(r.to)}`;
      case 'merge_base':
        return 'Whole change';
      case 'last_commit':
        return 'Uncommitted work';
      case 'last_turn':
        return 'Last turn';
    }
  });

  return (
    <ChangesShell
      title={props.title ?? 'Changes'}
      subtitle={
        <>
          {displayId(snaps()?.chat_sid ?? '')} · {rangeText()}
          <Show when={view()}>{(v) => <> · {statsLabel(v().stats)}</>}</Show>
        </>
      }
      onClose={props.onClose}
      testId="changes-drawer"
      onKeyDown={(e) => {
        if (!e.altKey) return;
        if (e.code === 'BracketRight') stepFile(1);
        else if (e.code === 'BracketLeft') stepFile(-1);
        else return;
        e.preventDefault();
      }}
      toolbar={
        <>
          <Show
            when={range().scope !== 'commits'}
            fallback={<span class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]">{rangeText()}</span>}
          >
            <div class="flex rounded-[var(--sy-radius-sm)] bg-[var(--sy-raised)] p-0.5" role="group" aria-label="Scope">
              <For each={SCOPES}>
                {(s) => (
                  <button
                    type="button"
                    class="sy-ch-seg"
                    aria-pressed={range().scope === s.value ? 'true' : 'false'}
                    data-testid={`changes-scope-${s.value}`}
                    onClick={() => setScope(s.value)}
                  >
                    {s.label}
                  </button>
                )}
              </For>
            </div>
          </Show>
          <Show when={range().scope === 'turn_range'}>
            <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
              From turn
              <select
                class="sy-field sy-field-sm"
                data-testid="changes-from-seq"
                value={String(range().from_seq ?? '')}
                onChange={(e) => setRange({ ...range(), from_seq: Number(e.currentTarget.value) })}
              >
                <For each={turns()} keyed={(t) => t.seq}>
                  {(t) => <option value={String(t().seq)}>{t().seq}</option>}
                </For>
              </select>
            </label>
            <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
              to
              <select
                class="sy-field sy-field-sm"
                data-testid="changes-to-seq"
                value={String(range().to_seq ?? 0)}
                onChange={(e) => setRange({ ...range(), to_seq: Number(e.currentTarget.value) })}
              >
                <option value="0">the latest</option>
                <For each={turns()} keyed={(t) => t.seq}>
                  {(t) => <option value={String(t().seq)}>{t().seq}</option>}
                </For>
              </select>
            </label>
          </Show>
          <Show when={repos().length > 1}>
            <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
              Repo
              <select
                class="sy-field sy-field-sm"
                data-testid="changes-repo"
                value={range().repo ?? ''}
                onChange={(e) => setRange({ ...range(), repo: e.currentTarget.value })}
              >
                <For each={repos()}>{(r) => <option value={r}>{r}</option>}</For>
              </select>
            </label>
          </Show>
          <span class="flex-1" />
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft hidden md:inline-flex"
            aria-pressed={split.on() ? 'true' : 'false'}
            data-testid="changes-split"
            onClick={() => split.toggle()}
          >
            <Icon name="split" size={12} /> Side by side
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            aria-pressed={blameOn() ? 'true' : 'false'}
            data-testid="changes-blame"
            onClick={() => setBlameOn((v) => !v)}
          >
            <Icon name="agent-history" size={12} /> Blame
          </button>
        </>
      }
      status={
        diff().state === 'loading'
          ? { kind: 'loading', text: 'Reading the diff from the hub…' }
          : (() => {
              const d = diff();
              return d.state === 'error' ? { kind: 'error' as const, text: d.message } : null;
            })()
      }
      files={files()}
      selected={selected()}
      onSelect={setSelected}
      pane={
        <Show when={current() && source() ? { f: current()!, src: source()! } : null}>
          {(p) => (
            <FilePane
              file={p().f}
              source={p().src}
              split={split.on()}
              blameRepo={blameOn() ? (view()?.repo_id ?? null) : null}
              onBack={() => setSelected(null)}
              onNavigate={props.onNavigate}
            />
          )}
        </Show>
      }
    />
  );
}
