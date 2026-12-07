import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Contained } from '../../shared/Contained';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Popover } from '../../shared/Popover';
import { statsLabel, turnBadge, turnFiles, turnOf, turnStored } from './snapshot-logic';
import type { TurnSnapshots } from './snapshot.models';

export interface TurnChangesProps {
  chatId: string;
  turnId: string;
  /** A turn runs (or waits on a decision): no revert now. */
  busy: boolean;
  /** The chat's machine, for the fork's default and the revert. */
  machineId?: string;
}

const errText = (e: unknown, fallback: string) => (e instanceof Error ? e.message : fallback);

/** "Fork from here": pick a machine; the new chat starts at the end of the turn. */
function ForkDialog(props: { chatId: string; turn: TurnSnapshots; machineId?: string; onClose: () => void }) {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;
  const online = createMemo(() => app.fleet.workers().filter((w) => w.status === 'online'));
  const [machine, setMachine] = createSignal(() => props.machineId ?? '');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  // Default to the chat's machine while it is online, else the first online one.
  createEffect(
    () => ({ list: online(), want: machine() }),
    ({ list, want }) => {
      if (list.length > 0 && !list.some((w) => w.id === want)) setMachine(list[0].id);
    },
  );
  const fork = async () => {
    setBusy(true);
    setError('');
    try {
      const res = await app.snapshotApi.fork(props.chatId, props.turn.seq, machine());
      app.toast.showInfo(`Forked from turn ${props.turn.seq} as ${displayId(res.chat_sid)}.`);
      props.onClose();
      const href = `/work/${res.chat_sid}`;
      if (navigate) navigate(href);
      else app.ui.openInWork(res.chat_sid);
    } catch (e) {
      setError(errText(e, 'The fork failed'));
    } finally {
      setBusy(false);
    }
  };
  return (
    <ModalDialog open={true} onOpenChange={(o) => !o && props.onClose()} title={`Fork from turn ${props.turn.seq}`} panelClass="w-[min(440px,calc(100vw-2rem))]" testId="fork-dialog">
      <Contained name="This dialog">
        <form
          class="flex flex-col gap-3 p-4 fs-12.5"
          onSubmit={(e) => {
            e.preventDefault();
            void fork();
          }}
        >
          <p class="m-0 text-[var(--sy-text-secondary)]">
            A new chat starts with the files as they were at the end of turn {props.turn.seq} ({statsLabel(props.turn.stats)}) and the
            conversation up to it. This chat stays as it is.
          </p>
          <label class="flex flex-col gap-1">
            <span class="fs-11.5 text-[var(--sy-text-secondary)]">Machine</span>
            <select class="sy-field" data-testid="fork-machine" value={machine()} onChange={(e) => setMachine(e.currentTarget.value)}>
              <For each={online()} keyed={(w) => w.id}>
                {(w) => (
                  <option value={w().id}>
                    {w().name}
                    {w().id === props.machineId ? ' (this chat’s)' : ''}
                  </option>
                )}
              </For>
            </select>
          </label>
          <Show when={online().length === 0}>
            <p class="m-0 text-[var(--sy-amber)]" role="status">
              No machine is online to fork onto.
            </p>
          </Show>
          <Show when={error()}>
            {(e) => (
              <p class="m-0 text-[var(--sy-red)]" role="alert" data-testid="fork-error">
                {e()}
              </p>
            )}
          </Show>
          <div class="flex justify-end gap-1.5">
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onClose()}>
              Cancel
            </button>
            <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" disabled={busy() || !machine()} data-testid="fork-submit">
              {busy() ? 'Forking…' : 'Fork'}
            </button>
          </div>
        </form>
      </Contained>
    </ModalDialog>
  );
}

/** "Revert files": confirm with the turn's files; the chat's checkout goes back to the turn's end. */
function RevertDialog(props: { chatId: string; turn: TurnSnapshots; onClose: () => void }) {
  const app = useApp();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const files = createMemo(() => turnFiles(props.turn));
  const multi = createMemo(() => props.turn.repos.length > 1);
  const revert = async () => {
    setBusy(true);
    setError('');
    try {
      await app.snapshotApi.revert(props.chatId, props.turn.seq);
      app.toast.showInfo(`Files are back to the end of turn ${props.turn.seq}.`);
      props.onClose();
    } catch (e) {
      setError(errText(e, 'The revert failed'));
    } finally {
      setBusy(false);
    }
  };
  return (
    <ModalDialog open={true} onOpenChange={(o) => !o && props.onClose()} title={`Revert files to turn ${props.turn.seq}?`} panelClass="w-[min(520px,calc(100vw-2rem))]" testId="revert-dialog">
      <Contained name="This dialog">
        <div class="flex flex-col gap-3 p-4 fs-12.5">
          <p class="m-0 text-[var(--sy-text-secondary)]">
            The chat's checkout goes back to how it was at the end of turn {props.turn.seq}: HEAD, the working tree and the files
            added since. Later turns' work is overwritten. The files this turn changed:
          </p>
          <ul class="m-0 max-h-56 list-none overflow-y-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-2 font-mono-ide fs-11.5" data-testid="revert-files">
            <For each={files()} keyed={(f) => `${f.repo}:${f.file.path}`}>
              {(f) => (
                <li class="truncate" title={f().file.path}>
                  <Show when={multi()}>
                    <span class="text-[var(--sy-text-muted)]">{f().repo}: </span>
                  </Show>
                  {f().file.old_path && f().file.old_path !== f().file.path ? `${f().file.old_path} → ` : ''}
                  {f().file.path}
                  <span class="ml-1 text-[var(--sy-text-muted)]">{f().file.status}</span>
                </li>
              )}
            </For>
            <Show when={files().length === 0}>
              <li class="text-[var(--sy-text-muted)]">This turn changed no files.</li>
            </Show>
          </ul>
          <Show when={error()}>
            {(e) => (
              <p class="m-0 text-[var(--sy-red)]" role="alert" data-testid="revert-error">
                {e()}
              </p>
            )}
          </Show>
          <div class="flex justify-end gap-1.5">
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onClose()}>
              Cancel
            </button>
            <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" disabled={busy()} data-testid="revert-submit" onClick={() => void revert()}>
              {busy() ? 'Reverting…' : 'Revert files'}
            </button>
          </div>
        </div>
      </Contained>
    </ModalDialog>
  );
}

/**
 * A turn's change badge in the transcript (`+42 −8 · 3 files`, or why there is no
 * snapshot) and its actions: View turn diff, Diff from here, Fork from here, Revert files.
 */
export function TurnChanges(props: TurnChangesProps) {
  const app = useApp();
  const [dialog, setDialog] = createSignal<'fork' | 'revert' | null>(null);

  createEffect(
    () => props.chatId,
    (id) => app.changes.ensure(id),
  );
  const turn = createMemo(() => turnOf(app.changes.snapshotsOf(props.chatId), props.turnId));
  const badge = createMemo(() => {
    const t = turn();
    return t ? turnBadge(t) : null;
  });
  const stored = createMemo(() => {
    const t = turn();
    return !!t && turnStored(t);
  });
  const machineOnline = createMemo(() => !!props.machineId && app.fleet.workersById()[props.machineId]?.status === 'online');
  const revertWhy = createMemo(() => {
    if (!stored()) return 'The hub does not have this turn yet';
    if (props.busy) return 'Wait until the turn ends';
    if (!machineOnline()) return 'The chat’s machine is offline';
    return '';
  });

  const openDiff = (from: 'turn' | 'from') => {
    const t = turn();
    if (!t) return;
    app.changes.open({
      kind: 'chat',
      chatId: props.chatId,
      range: { scope: 'turn_range', from_seq: t.seq, to_seq: from === 'turn' ? t.seq : 0 },
      title: from === 'turn' ? `Turn ${t.seq}` : `From turn ${t.seq}`,
    });
  };

  return (
    <Show when={turn() && badge()}>
      <span class="inline-flex items-center gap-1" data-testid="turn-changes" data-seq={turn()!.seq}>
        <Switch>
          <Match when={(() => { const b = badge(); return b?.kind === 'changes' ? b : undefined; })()}>
            {(b) => (
              <button
                type="button"
                class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono-ide text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text)] cursor-pointer sy-focusable"
                data-testid="turn-change-badge"
                aria-label={`View turn ${turn()!.seq}'s changes: ${statsLabel(b().stats)}`}
                onClick={() => openDiff('turn')}
              >
                <Icon name="file-edit" size={12} />
                {statsLabel(b().stats)}
              </button>
            )}
          </Match>
          <Match when={badge()?.kind === 'unchanged'}>
            <span class="text-[var(--sy-text-muted)]" data-testid="turn-change-badge">
              no file changes
            </span>
          </Match>
          <Match when={badge()?.kind === 'pending'}>
            <span class="inline-flex items-center gap-1 text-[var(--sy-text-muted)]" data-testid="turn-snapshot-pending" title="The hub is fetching this turn's snapshot">
              <span class="sy-spinner" style={{ width: '8px', height: '8px' }} /> snapshot pending
            </span>
          </Match>
          <Match when={(() => { const b = badge(); return b?.kind === 'failed' || b?.kind === 'none' ? b : undefined; })()}>
            {(b) => (
              <span
                class="rounded-full bg-[var(--sy-amber-soft)] px-1.5 text-[var(--sy-amber-fg)]"
                data-testid="turn-snapshot-missing"
                title={b().error || undefined}
              >
                {b().kind === 'failed' ? 'snapshot failed' : 'no snapshot'}
              </span>
            )}
          </Match>
        </Switch>
        <Show when={(() => { const b = badge(); return (b?.kind === 'changes' || b?.kind === 'unchanged') && b.skipped.length > 0 ? b.skipped : undefined; })()}>
          {(sk) => (
            <span
              class="inline-flex items-center text-[var(--sy-amber)]"
              data-testid="turn-snapshot-skipped"
              title={`Not in the snapshot (too large): ${sk().map((s) => s.path).join(', ')}`}
              aria-label={`${sk().length} files left out of the snapshot as too large`}
            >
              <Icon name="alert" size={12} />
            </span>
          )}
        </Show>
        <Show when={stored()}>
          <Popover
            role="menu"
            label={`Turn ${turn()!.seq}`}
            placement="bottom-end"
            triggerClass="sy-icon-btn sy-icon-btn-sm"
            triggerAriaLabel={`Turn ${turn()!.seq} actions`}
            triggerTestId="turn-actions"
            trigger={<Icon name="chevron-down" size={12} />}
            panelClass="w-64"
            panelTestId="turn-actions-menu"
          >
            <button type="button" role="menuitem" class="sy-menu-item" data-testid="turn-view-diff" onClick={() => openDiff('turn')}>
              <Icon name="file-edit" size={14} />
              <span class="sy-menu-label">View turn diff</span>
            </button>
            <button type="button" role="menuitem" class="sy-menu-item" data-testid="turn-diff-from-here" onClick={() => openDiff('from')}>
              <Icon name="arrow-down" size={14} />
              <span class="sy-menu-label">Diff from here</span>
            </button>
            <button type="button" role="menuitem" class="sy-menu-item" data-testid="turn-fork" onClick={() => setDialog('fork')}>
              <Icon name="git-branch" size={14} />
              <span class="sy-menu-label">Fork from here…</span>
            </button>
            <button
              type="button"
              role="menuitem"
              class="sy-menu-item"
              data-testid="turn-revert"
              aria-disabled={revertWhy() ? 'true' : undefined}
              onClick={() => {
                if (!revertWhy()) setDialog('revert');
              }}
            >
              <Icon name="refresh" size={14} />
              <span class="flex flex-col">
                <span class="sy-menu-label">Revert files…</span>
                <Show when={revertWhy()}>
                  <span class="sy-menu-desc">{revertWhy()}</span>
                </Show>
              </span>
            </button>
          </Popover>
        </Show>
        <Show when={dialog() === 'fork' && turn()}>
          {(t) => <ForkDialog chatId={props.chatId} turn={t()} machineId={props.machineId} onClose={() => setDialog(null)} />}
        </Show>
        <Show when={dialog() === 'revert' && turn()}>
          {(t) => <RevertDialog chatId={props.chatId} turn={t()} onClose={() => setDialog(null)} />}
        </Show>
      </span>
    </Show>
  );
}
