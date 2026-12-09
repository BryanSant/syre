import { For, Show, createSignal, onSettled } from 'solid-js';
import { Icon } from '../../shared/Icon';
import { linesLabel } from './review-logic';
import type { CommentStatus, ReviewComment } from './review.models';
import { errorText } from '../../shared/error-text';

/** What the threads can do; each returns when the hub answered (errors are shown). */
export interface CommentActions {
  edit: (id: string, body: string) => Promise<void>;
  setStatus: (id: string, status: Extract<CommentStatus, 'open' | 'resolved'>) => Promise<void>;
  remove: (id: string) => Promise<void>;
}

const STATUS_LABEL: Record<CommentStatus, string> = {
  open: 'Open',
  sent: 'Sent',
  resolved: 'Resolved',
  outdated: 'Outdated',
};

function when(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

/** A composer for a new comment (or an edit): Ctrl/Cmd+Enter saves, Escape cancels. */
export function CommentComposer(props: {
  label: string;
  initial?: string;
  saveLabel?: string;
  onSave: (body: string) => Promise<void>;
  onCancel: () => void;
}) {
  let area: HTMLTextAreaElement | undefined;
  const [body, setBody] = createSignal(props.initial ?? '');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  onSettled(() => {
    area?.focus({ preventScroll: true });
  });
  const save = async () => {
    const text = body().trim();
    if (!text || busy()) return;
    setBusy(true);
    setError('');
    try {
      await props.onSave(text);
    } catch (e) {
      setError(errorText(e, 'Could not save the comment'));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form
      class="flex flex-col gap-1.5"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
      data-testid="comment-composer"
    >
      <label class="fs-11.5 text-[var(--sy-text-secondary)]">
        {props.label}
        <textarea
          ref={(el) => (area = el)}
          rows={3}
          class="sy-field mt-1 w-full resize-y fs-12.5"
          value={body()}
          data-testid="comment-body"
          onInput={(e) => setBody(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
              e.preventDefault();
              void save();
            } else if (e.key === 'Escape') {
              e.preventDefault();
              e.stopPropagation();
              props.onCancel();
            }
          }}
        />
      </label>
      <Show when={error()}>
        {(err) => (
          <span class="fs-11.5 text-[var(--sy-red)]" role="alert">
            {err()}
          </span>
        )}
      </Show>
      <div class="flex justify-end gap-1.5">
        <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onCancel()}>
          Cancel
        </button>
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" disabled={!body().trim() || busy()} data-testid="comment-save">
          {props.saveLabel ?? 'Comment'}
        </button>
      </div>
    </form>
  );
}

/** One comment: its text, status and round, and what a person can do with it. */
function CommentItem(props: { comment: ReviewComment; actions: CommentActions; showLines?: boolean }) {
  const [editing, setEditing] = createSignal(false);
  const [error, setError] = createSignal('');
  const run = async (fn: () => Promise<void>) => {
    setError('');
    try {
      await fn();
    } catch (e) {
      setError(errorText(e, 'That did not work'));
    }
  };
  const c = () => props.comment;
  return (
    <li
      class={['flex flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-2.5 py-2', { 'opacity-70': c().status === 'resolved' || c().status === 'outdated' }]}
      data-testid="review-comment"
      data-status={c().status}
      data-comment={c().sid}
    >
      <div class="flex flex-wrap items-center gap-1.5 fs-11 text-[var(--sy-text-muted)]">
        <span class="font-semibold text-[var(--sy-text-secondary)]">{c().author}</span>
        <Show when={props.showLines}>
          <span>{c().side === 'old' ? 'old ' : ''}{linesLabel(c().line_start, c().line_end)}</span>
        </Show>
        <span
          class={[
            'rounded-full px-1.5 fs-10.5',
            {
              'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]': c().status === 'open',
              'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]': c().status === 'sent',
              'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': c().status === 'resolved',
              'bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)]': c().status === 'outdated',
            },
          ]}
          data-testid="review-comment-status"
        >
          {STATUS_LABEL[c().status]}
          {c().sent_round ? ` · round ${c().sent_round}` : ''}
        </span>
        <span class="flex-1" />
        <span>{when(c().updated_at)}</span>
      </div>
      <Show
        when={editing()}
        fallback={<p class="m-0 whitespace-pre-wrap break-words fs-12.5 text-[var(--sy-text)]">{c().body}</p>}
      >
        <CommentComposer
          label="Edit the comment"
          initial={c().body}
          saveLabel="Save"
          onSave={(body) =>
            props.actions.edit(c().id, body).then(() => {
              setEditing(false);
            })
          }
          onCancel={() => setEditing(false)}
        />
      </Show>
      <Show when={!editing()}>
        <div class="flex flex-wrap gap-1">
          <Show when={c().status === 'open'}>
            <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="review-comment-edit" onClick={() => setEditing(true)}>
              <Icon name="edit" size={11} /> Edit
            </button>
          </Show>
          <Show
            when={c().status === 'resolved'}
            fallback={
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="review-comment-resolve"
                onClick={() => void run(() => props.actions.setStatus(c().id, 'resolved'))}
              >
                <Icon name="check" size={11} /> Resolve
              </button>
            }
          >
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              data-testid="review-comment-reopen"
              onClick={() => void run(() => props.actions.setStatus(c().id, 'open'))}
            >
              Reopen
            </button>
          </Show>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            aria-label="Delete the comment"
            data-testid="review-comment-delete"
            onClick={() => void run(() => props.actions.remove(c().id))}
          >
            <Icon name="trash" size={11} /> Delete
          </button>
        </div>
      </Show>
      <Show when={error()}>
        {(err) => (
          <span class="fs-11.5 text-[var(--sy-red)]" role="alert">
            {err()}
          </span>
        )}
      </Show>
    </li>
  );
}

/** Comments at one place (a line, the file, another version of the file). */
export function CommentThread(props: { comments: readonly ReviewComment[]; actions: CommentActions; showLines?: boolean; label?: string }) {
  return (
    <div class="border-y border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-2" data-testid="review-thread">
      <Show when={props.label}>
        <div class="mb-1 fs-11 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">{props.label}</div>
      </Show>
      <ul class="m-0 flex max-w-[760px] list-none flex-col gap-1.5 p-0">
        <For each={props.comments} keyed={(c) => c.id}>
          {(c) => <CommentItem comment={c()} actions={props.actions} showLines={props.showLines} />}
        </For>
      </ul>
    </div>
  );
}
