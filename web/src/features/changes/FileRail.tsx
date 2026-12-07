import { For, Show, createMemo } from 'solid-js';
import { Icon } from '../../shared/Icon';
import type { CommentCounts } from '../review/review.models';
import type { FileStatus } from '../snapshot/snapshot.models';

/** One file of the rail. */
export interface RailFile {
  /** Unique within the rail: repo and path. */
  key: string;
  repo: string;
  path: string;
  oldPath?: string;
  status: FileStatus;
  insertions: number;
  deletions: number;
  binary?: boolean;
  /** Review mode: whether the person saw it as it is now. */
  seen?: boolean;
  /** Seen before, changed since. */
  changedSinceSeen?: boolean;
  comments?: CommentCounts;
}

export interface FileRailProps {
  files: readonly RailFile[];
  selected: string | null;
  onSelect: (key: string) => void;
  /** Review mode: seen checkboxes. */
  onToggleSeen?: (key: string, seen: boolean) => void;
  /** Several repos: show each file's repo. */
  multiRepo?: boolean;
  class?: string;
}

const STATUS_MARK: Record<FileStatus, { letter: string; label: string; cls: string }> = {
  added: { letter: 'A', label: 'added', cls: 'text-[var(--sy-green)]' },
  modified: { letter: 'M', label: 'modified', cls: 'text-[var(--sy-amber)]' },
  deleted: { letter: 'D', label: 'deleted', cls: 'text-[var(--sy-red)]' },
  renamed: { letter: 'R', label: 'renamed', cls: 'text-[var(--sy-blue)]' },
  copied: { letter: 'C', label: 'copied', cls: 'text-[var(--sy-blue)]' },
  type_changed: { letter: 'T', label: 'type changed', cls: 'text-[var(--sy-violet)]' },
};

function split(path: string): { dir: string; name: string } {
  const i = path.lastIndexOf('/');
  return i < 0 ? { dir: '', name: path } : { dir: path.slice(0, i + 1), name: path.slice(i + 1) };
}

/**
 * The changed files of a diff: status, path (a rename's old path and arrow), line counts,
 * and in a review the seen checkbox and comment counts. Arrow keys move between files.
 */
export function FileRail(props: FileRailProps) {
  let listEl: HTMLUListElement | undefined;

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp' && e.key !== 'Home' && e.key !== 'End') return;
    const buttons = [...(listEl?.querySelectorAll<HTMLButtonElement>('[data-rail-file]') ?? [])];
    if (buttons.length === 0) return;
    const at = buttons.indexOf(document.activeElement as HTMLButtonElement);
    let next = at;
    if (e.key === 'ArrowDown') next = at < 0 ? 0 : Math.min(buttons.length - 1, at + 1);
    if (e.key === 'ArrowUp') next = at < 0 ? 0 : Math.max(0, at - 1);
    if (e.key === 'Home') next = 0;
    if (e.key === 'End') next = buttons.length - 1;
    e.preventDefault();
    buttons[next]?.focus();
    const key = buttons[next]?.dataset.railFile;
    if (key) props.onSelect(key);
  };

  return (
    <nav class={['min-h-0 overflow-y-auto', props.class]} aria-label="Changed files" data-testid="changes-file-rail">
      <ul class="m-0 list-none p-1" ref={(el) => (listEl = el)} onKeyDown={onKeyDown}>
        <For each={props.files} keyed={(f) => f.key}>
          {(f) => {
            const mark = createMemo(() => STATUS_MARK[f().status]);
            const parts = createMemo(() => split(f().path));
            const active = () => props.selected === f().key;
            return (
              <li
                class={[
                  'group flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] pr-1.5',
                  { 'bg-[var(--sy-raised)]': active(), 'hover:bg-[var(--sy-bg-hover)]': !active() },
                ]}
                data-testid="changes-file"
                data-path={f().path}
                data-seen={f().seen ? 'true' : f().seen === false ? 'false' : undefined}
              >
                <Show when={props.onToggleSeen}>
                  {(toggle) => (
                    <input
                      type="checkbox"
                      class="ml-1.5 shrink-0 cursor-pointer accent-[var(--sy-blue)]"
                      checked={!!f().seen}
                      aria-label={`Seen: ${f().path}`}
                      data-testid="changes-file-seen"
                      onChange={(e) => toggle()(f().key, e.currentTarget.checked)}
                    />
                  )}
                </Show>
                <button
                  type="button"
                  class="flex min-w-0 flex-1 items-center gap-1.5 px-1.5 py-1 text-left fs-12 cursor-pointer sy-focusable rounded-[var(--sy-radius-sm)]"
                  aria-current={active() ? 'true' : undefined}
                  data-rail-file={f().key}
                  tabindex={active() || (!props.selected && f() === props.files[0]) ? 0 : -1}
                  onClick={() => props.onSelect(f().key)}
                >
                  <span class={['w-3 shrink-0 text-center font-mono-ide fs-11 font-semibold', mark().cls]} aria-label={mark().label} title={mark().label}>
                    {mark().letter}
                  </span>
                  <span class="min-w-0 flex-1 truncate font-mono-ide" title={f().oldPath ? `${f().oldPath} → ${f().path}` : f().path}>
                    <Show when={f().oldPath && f().oldPath !== f().path}>
                      <span class="text-[var(--sy-text-muted)]">{f().oldPath}</span>
                      <span class="mx-1 text-[var(--sy-blue)]" aria-label="renamed to">
                        →
                      </span>
                    </Show>
                    <span class="text-[var(--sy-text-muted)]">{parts().dir}</span>
                    <span class={{ 'text-[var(--sy-text)]': true, 'opacity-60': !!f().seen }}>{parts().name}</span>
                    <Show when={props.multiRepo}>
                      <span class="ml-1 fs-10.5 text-[var(--sy-text-muted)]">{f().repo}</span>
                    </Show>
                  </span>
                  <Show when={f().changedSinceSeen}>
                    <span class="shrink-0 text-[var(--sy-amber)]" title="Changed since you saw it" aria-label="changed since you saw it">
                      <Icon name="refresh" size={11} />
                    </span>
                  </Show>
                  <Show when={f().comments}>
                    {(c) => (
                      <>
                        <Show when={c().open > 0}>
                          <span class="shrink-0 rounded-full bg-[var(--sy-blue-soft)] px-1.5 fs-10.5 text-[var(--sy-blue)]" title={`${c().open} open comments`} data-testid="changes-file-open-comments">
                            {c().open}
                          </span>
                        </Show>
                        <Show when={c().sent > 0}>
                          <span class="shrink-0 rounded-full bg-[var(--sy-raised)] px-1.5 fs-10.5 text-[var(--sy-text-secondary)]" title={`${c().sent} sent comments`}>
                            {c().sent}
                          </span>
                        </Show>
                        <Show when={c().outdated > 0}>
                          <span class="shrink-0 rounded-full px-1.5 fs-10.5 text-[var(--sy-text-muted)] line-through" title={`${c().outdated} outdated comments`}>
                            {c().outdated}
                          </span>
                        </Show>
                      </>
                    )}
                  </Show>
                  <span class="shrink-0 font-mono-ide fs-10.5 tabular-nums">
                    <Show when={!f().binary} fallback={<span class="text-[var(--sy-text-muted)]">bin</span>}>
                      <span class="text-[var(--sy-green)]">+{f().insertions}</span>{' '}
                      <span class="text-[var(--sy-red)]">−{f().deletions}</span>
                    </Show>
                  </span>
                </button>
              </li>
            );
          }}
        </For>
      </ul>
      <Show when={props.files.length === 0}>
        <p class="m-0 px-3 py-4 fs-12 text-[var(--sy-text-muted)]" role="status">
          No files changed in this range.
        </p>
      </Show>
    </nav>
  );
}
