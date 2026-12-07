import { isPhoneWidth } from '../../views/media';
import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { approveActionLabel, deliveryOutcomeLine, type DeliveryPlan } from '../../core/models/review.models';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { safeHttpUrl } from '../../shared/safe-url';
import { SessionControls } from '../control/SessionControls';
import { ChangesShell } from '../changes/ChangesShell';
import { FilePane, type FileSource, type PaneReview } from '../changes/FilePane';
import type { RailFile } from '../changes/FileRail';
import { splitPreference } from '../changes/split-preference';
import { statsLabel } from '../snapshot/snapshot-logic';
import { GuidePanel } from './GuidePanel';
import {
  canRequestChanges,
  ciLabel,
  countComments,
  guideTarget,
  nextUnseen,
  requestChangesLabel,
  scopeOptions,
  seenProgress,
  upsertComment,
  verdictLabel,
  withSeen,
} from './review-logic';
import type {
  ChangeGuide,
  GuideRef,
  ReviewCI,
  ReviewComment,
  ReviewDiff,
  ReviewRange,
  ReviewRepoDiff,
  ReviewRound,
  ReviewScope,
  ReviewView,
} from './review.models';
import type { ReviewApiService } from './review-api.service';

export interface ReviewChangesProps {
  /** The task (id or sid) whose review this is: its issue's when it has one. */
  taskId: string;
  title?: string;
  onClose: () => void;
  onNavigate: (href: string) => void;
}

type Load<T> = { state: 'loading' } | { state: 'ok'; value: T } | { state: 'error'; message: string };

/** Where the pane reads a file of the review's diff. */
function reviewFileSource(api: ReviewApiService, task: string, range: ReviewRange, repo: ReviewRepoDiff, file: RailFile): FileSource {
  const r: ReviewRange = { ...range, repo: repo.repo_id };
  return {
    key: `${repo.from}..${repo.to}:${file.key}`,
    load: async (since) => (await api.file(task, r, file.path, file.oldPath, since)).file,
  };
}

/** The pane's comments on a repo's file and what a person can do with them. */
function paneReviewFor(
  api: ReviewApiService,
  task: string,
  repoId: string,
  file: RailFile,
  comments: readonly ReviewComment[],
  setComments: (fn: (list: ReviewComment[]) => ReviewComment[]) => void,
  onSeen: (key: string, seen: boolean) => void,
): PaneReview {
  return {
    comments: comments.filter((c) => c.repo_id === repoId),
    actions: {
      edit: async (id, body) => {
        const c = await api.editComment(id, body);
        setComments((list) => upsertComment(list, c));
      },
      setStatus: async (id, status) => {
        const c = await api.setCommentStatus(id, status);
        setComments((list) => upsertComment(list, c));
      },
      remove: async (id) => {
        await api.deleteComment(id);
        setComments((list) => list.filter((c) => c.id !== id));
      },
    },
    add: async (c) => {
      const made = await api.addComment(task, {
        repo: repoId,
        path: file.path,
        side: c.side,
        line_start: c.start,
        line_end: c.end,
        commit: c.commit,
        to: c.to,
        body: c.body,
      });
      setComments((list) => upsertComment(list, made));
    },
    onToggleSeen: (seen) => onSeen(file.key, seen),
  };
}

const errText = (e: unknown, fallback: string) => (e instanceof Error ? e.message : fallback);

/**
 * The review drawer (D2): the change from the hub's shadow repo in any scope, what this
 * person has seen of it, inline comments that become one Request changes, the Change
 * Guide, CI on the heads, and the verdict bar (Approve with the delivery preview, Request
 * changes (N), Veto). Alt+] and Alt+[ step to the next and previous unseen file, Alt+Y
 * marks the file seen and steps on.
 */
export function ReviewChanges(props: ReviewChangesProps) {
  const app = useApp();
  const split = splitPreference();

  const [view, setView] = createSignal<Load<ReviewView>>({ state: 'loading' });
  const [range, setRange] = createSignal<ReviewRange>({ scope: 'merge_base' });
  const [diff, setDiff] = createSignal<Load<ReviewDiff>>({ state: 'loading' });
  const [comments, setComments] = createSignal<ReviewComment[]>([]);
  const [ci, setCi] = createSignal<ReviewCI | null>(null);
  const [plan, setPlan] = createSignal<DeliveryPlan | null>(null);
  const [selected, setSelected] = createSignal<string | null>(null);
  const [blameOn, setBlameOn] = createSignal(false);
  const [guideOpen, setGuideOpen] = createSignal(true);
  const [asking, setAsking] = createSignal(false);
  const [guideError, setGuideError] = createSignal('');
  const [reveal, setReveal] = createSignal<{ line: number; nonce: number } | null>(null);
  const [changing, setChanging] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [sending, setSending] = createSignal(false);
  const [message, setMessage] = createSignal('');
  const [error, setError] = createSignal('');
  const [diffTick, setDiffTick] = createSignal(0);

  const v = createMemo(() => {
    const x = view();
    return x.state === 'ok' ? x.value : null;
  });
  const subject = createMemo(() => v()?.subject ?? null);
  const decideTask = createMemo(() => subject()?.task_id || props.taskId);
  const d = createMemo(() => {
    const x = diff();
    return x.state === 'ok' ? x.value : null;
  });

  const reloadView = async (task: string) => {
    try {
      setView({ state: 'ok', value: await app.reviewApi.get(task) });
    } catch (e) {
      setView((cur) => (cur.state === 'ok' ? cur : { state: 'error', message: errText(e, 'The review could not be read') }));
    }
  };

  // The task is read through a memo: props.taskId reads the work item, which is replaced
  // on every fleet update, and an effect reruns its apply whenever its compute does, equal
  // value or not. Without it each update reset the review to loading and read it all again.
  const taskId = createMemo(() => props.taskId);

  // The review, its comments, CI and what Approve will do.
  createEffect(
    taskId,
    (task) => {
      let live = true;
      setView({ state: 'loading' });
      void reloadView(task);
      app.reviewApi
        .comments(task)
        .then((c) => live && setComments(c))
        .catch(() => undefined);
      app.reviewApi
        .ci(task)
        .then((c) => live && setCi(c))
        .catch(() => live && setCi(null));
      app.reviewApi
        .delivery(task)
        .then((p) => live && setPlan(p))
        .catch(() => live && setPlan(null));
      return () => {
        live = false;
      };
    },
  );

  // The author chat's turns for "since turn N".
  const subjectId = createMemo(() => subject()?.id ?? '');
  const subjectChatId = createMemo(() => subject()?.chat_id ?? '');
  createEffect(
    subjectChatId,
    (chat) => {
      if (chat) app.changes.ensure(chat);
    },
  );
  const turns = createMemo(() => {
    const chat = subject()?.chat_id;
    return chat ? (app.changes.snapshotsOf(chat)?.turns ?? []).filter((t) => t.repos.some((r) => r.state === 'stored')) : [];
  });

  // The diff, again whenever the range changes or the change moves on.
  const ready = createMemo(() => !!v());
  createEffect(
    () => ({ task: taskId(), r: range(), tick: diffTick(), ready: ready() }),
    ({ task, r, ready }) => {
      if (!ready) return;
      let live = true;
      app.reviewApi
        .diff(task, r)
        .then((res) => {
          if (!live) return;
          setDiff({ state: 'ok', value: res });
          setSelected((cur) => {
            const all = res.repos.flatMap((rp) => rp.files.map((f) => `${rp.repo_id}:${f.path}`));
            return cur && all.includes(cur) ? cur : isPhoneWidth() ? null : (all[0] ?? null);
          });
        })
        .catch((e: unknown) => live && setDiff({ state: 'error', message: errText(e, 'The diff could not be read') }));
      return () => {
        live = false;
      };
    },
  );

  // Live: rounds, comments, guides of this review; the author chat's new turns.
  createEffect(
    () => ({ subId: subjectId(), chatId: subjectChatId(), task: taskId() }),
    ({ subId, chatId, task }) => {
      if (!subId) return;
      let pending: ReturnType<typeof setTimeout> | null = null;
      const again = () => {
        void reloadView(task);
        setDiffTick((n) => n + 1);
      };
      const off = app.socket.onFleetUpdate((p) => {
        switch (p.kind) {
          case 'review_round': {
            const r = p['review_round'] as ReviewRound | undefined;
            if (r?.subject_id === subId) again();
            break;
          }
          case 'review_comment': {
            const c = p['review_comment'] as ReviewComment | undefined;
            if (c?.subject_id === subId) setComments((list) => upsertComment(list, c));
            break;
          }
          case 'review_guide': {
            const g = p['review_guide'] as ChangeGuide | undefined;
            if (g?.subject_id === subId) {
              setView((cur) => (cur.state === 'ok' ? { state: 'ok', value: { ...cur.value, guide: g } } : cur));
              if (g.state !== 'pending') setAsking(false);
            }
            break;
          }
          case 'turn_snapshot': {
            const row = p['turn_snapshot'] as { chat_id?: string; state?: string } | undefined;
            if (row?.chat_id && row.chat_id === chatId && row.state === 'stored') {
              if (pending) clearTimeout(pending);
              pending = setTimeout(again, 300);
            }
            break;
          }
        }
      });
      return () => {
        off();
        if (pending) clearTimeout(pending);
      };
    },
  );
  const multiRepo = createMemo(() => (d()?.repos.length ?? 0) > 1);
  const files = createMemo<RailFile[]>(() =>
    (d()?.repos ?? []).flatMap((rp) =>
      rp.files.map((f) => ({
        key: `${rp.repo_id}:${f.path}`,
        repo: rp.repo,
        path: f.path,
        oldPath: f.old_path,
        status: f.status,
        insertions: f.insertions,
        deletions: f.deletions,
        binary: f.binary,
        seen: f.seen,
        changedSinceSeen: !f.seen && !!f.seen_commit,
        // Counted here, so a comment just written shows at once.
        comments: countComments(comments().filter((c) => c.repo_id === rp.repo_id && (c.path === f.path || (!!f.old_path && c.path === f.old_path)))),
      })),
    ),
  );
  const repoOf = (key: string | null) => {
    if (!key) return null;
    return d()?.repos.find((rp) => key.startsWith(`${rp.repo_id}:`)) ?? null;
  };
  const current = createMemo(() => files().find((f) => f.key === selected()) ?? null);
  const progress = createMemo(() => seenProgress(d()?.repos ?? []));

  const source = createMemo<FileSource | null>(() => {
    const f = current();
    const rp = repoOf(selected());
    return f && rp ? reviewFileSource(app.reviewApi, props.taskId, range(), rp, f) : null;
  });

  const setSeen = async (key: string, seen: boolean) => {
    const rp = repoOf(key);
    const entry = rp?.files.find((f) => `${rp.repo_id}:${f.path}` === key);
    if (!rp || !entry) return;
    // Shown at once; the hub's answer (or a failure) reloads the truth.
    setDiff((cur) =>
      cur.state === 'ok'
        ? { state: 'ok', value: { ...cur.value, repos: cur.value.repos.map((x) => (x.repo_id === rp.repo_id ? withSeen(x, entry.path, seen, rp.to) : x)) } }
        : cur,
    );
    try {
      await app.reviewApi.setSeen(props.taskId, { repo: rp.repo_id, path: entry.path, blob: entry.new_blob ?? '', commit: rp.to, seen });
    } catch (e) {
      setError(errText(e, 'Could not mark the file'));
      setDiffTick((n) => n + 1);
    }
  };

  const markAll = async () => {
    try {
      await app.reviewApi.markAllSeen(props.taskId, range());
      setDiffTick((n) => n + 1);
    } catch (e) {
      setError(errText(e, 'Could not mark the files'));
    }
  };

  const step = (dir: 1 | -1) => {
    const fs = files();
    const at = fs.findIndex((f) => f.key === selected());
    const next = nextUnseen(fs, at < 0 ? (dir > 0 ? -1 : 0) : at, dir);
    if (next >= 0) setSelected(fs[next].key);
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (!e.altKey || e.ctrlKey || e.metaKey) return;
    if (e.code === 'BracketRight') step(1);
    else if (e.code === 'BracketLeft') step(-1);
    else if (e.code === 'KeyY') {
      const f = current();
      if (!f) return;
      e.preventDefault();
      void setSeen(f.key, !f.seen).then(() => !f.seen && step(1));
      return;
    } else return;
    e.preventDefault();
  };

  const paneReview = createMemo<PaneReview | null>(() => {
    const f = current();
    const rp = repoOf(selected());
    if (!f || !rp) return null;
    return paneReviewFor(app.reviewApi, props.taskId, rp.repo_id, f, comments(), setComments, (key, seen) => void setSeen(key, seen));
  });
  const openComments = createMemo(() => comments().filter((c) => c.status === 'open').length);

  const goToRef = (ref: GuideRef) => {
    const t = guideTarget(ref, d()?.repos ?? []);
    if (!t) {
      setError(`${ref.path} is not in this scope's diff.`);
      return;
    }
    const rp = d()!.repos[t.repo];
    setSelected(`${rp.repo_id}:${rp.files[t.file].path}`);
    setReveal({ line: t.line, nonce: Date.now() });
  };

  const generate = async () => {
    setAsking(true);
    setGuideError('');
    try {
      const g = await app.reviewApi.generateGuide(props.taskId);
      setView((cur) => (cur.state === 'ok' ? { state: 'ok', value: { ...cur.value, guide: g } } : cur));
      if (g.state !== 'pending') setAsking(false);
    } catch (e) {
      setGuideError(errText(e, 'The guide could not be started'));
      setAsking(false);
    }
  };

  const decide = async (decision: 'approved' | 'changes_requested') => {
    setSending(true);
    setError('');
    setMessage('');
    try {
      const res = await app.reviewApi.decide(decideTask(), decision, decision === 'changes_requested' ? note().trim() : '');
      if (res.review) app.fleet.upsertReview(res.review);
      if (decision === 'approved') {
        const outcome = deliveryOutcomeLine(res.review);
        setMessage(outcome ? `Approved. ${outcome}` : 'Approved.');
      } else {
        const how =
          res.delivered === 'turn'
            ? 'Sent to the agent as its next turn.'
            : res.delivered === 'steered'
              ? 'Typed into the running session.'
              : res.delivered === 'follow_up'
                ? `Started ${res.follow_up_task_sid ? displayId(res.follow_up_task_sid) : 'a follow-up session'} with the changes.`
                : 'Recorded; the agent gets it when its machine is back.';
        setMessage(`Round ${res.round.round}: changes requested${res.comments_sent ? ` with ${res.comments_sent} comments` : ''}. ${how}`);
        setNote('');
        setChanging(false);
      }
      await reloadView(props.taskId);
      setComments(await app.reviewApi.comments(props.taskId));
      setDiffTick((n) => n + 1);
    } catch (e) {
      setError(errText(e, 'The verdict could not be given'));
    } finally {
      setSending(false);
    }
  };

  const setScope = (scope: ReviewScope) => {
    const last = turns().at(-1)?.seq ?? 0;
    setRange(scope === 'turn_range' ? { scope, from_seq: range().from_seq || last } : { scope });
  };

  const taskStatus = createMemo(() => {
    const id = subject()?.task_id;
    return id ? app.fleet.tasksById()[id]?.status : undefined;
  });

  const verdictBar = () => (
    <div class="flex flex-col gap-2" data-testid="review-verdict-bar">
      <Show when={v()?.pending}>
        {(p) => (
          <p class="m-0 flex items-center gap-2 fs-12 text-[var(--sy-text-secondary)]" role="status" data-testid="review-pending-banner">
            <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
            A cross-review{p().reviewer_agent ? ` by ${p().reviewer_agent}` : ''} is under way (round {p().round}).
          </p>
        )}
      </Show>
      <Show when={changing()}>
        <form
          class="flex flex-col gap-1.5"
          onSubmit={(e) => {
            e.preventDefault();
            void decide('changes_requested');
          }}
        >
          <label class="fs-11.5 text-[var(--sy-text-secondary)]" for="sy-review-summary">
            {openComments() > 0
              ? `A summary for the agent (optional): your ${openComments()} open comments go with it`
              : 'What should change? (sent to the agent as its next turn)'}
          </label>
          <textarea
            id="sy-review-summary"
            rows={2}
            class="sy-field w-full resize-y fs-12.5"
            value={note()}
            data-testid="review-summary-note"
            onInput={(e) => setNote(e.currentTarget.value)}
          />
          <div class="flex justify-end gap-1.5">
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => setChanging(false)}>
              Cancel
            </button>
            <button
              type="submit"
              class="sy-btn sy-btn-sm sy-btn-primary"
              disabled={!canRequestChanges(openComments(), note()) || sending()}
              data-testid="review-send-changes"
            >
              {requestChangesLabel(openComments())}
            </button>
          </div>
        </form>
      </Show>
      <div class="flex flex-wrap items-center gap-1.5">
        <For each={ci()?.repos ?? []} keyed={(r) => r.repo_id}>
          {(r) => (
            <span class="inline-flex items-center gap-1" data-testid="review-ci">
              <Show when={multiRepo()}>
                <span class="fs-11 text-[var(--sy-text-muted)]">{r().repo}</span>
              </Show>
              <Show when={r().pipeline}>
                {(pl) => (
                  <span class="sy-ch-chip" data-state={pl().state} title={pl().detail ?? ''}>
                    <Icon name="checks" size={11} /> Pipeline {displayId(pl().run_sid)}: {ciLabel(pl().state)}
                  </span>
                )}
              </Show>
              <Show when={r().external}>
                {(ex) => (
                  <Show
                    when={safeHttpUrl(ex().url)}
                    fallback={
                      <span class="sy-ch-chip" data-state={ex().state} title={ex().summary ?? ''}>
                        CI: {ciLabel(ex().state)}
                      </span>
                    }
                  >
                    {(url) => (
                      <a class="sy-ch-chip underline-offset-2 hover:underline" data-state={ex().state} href={url()} target="_blank" rel="noopener noreferrer" title={ex().summary ?? ''}>
                        CI: {ciLabel(ex().state)}
                      </a>
                    )}
                  </Show>
                )}
              </Show>
              <Show when={!r().pipeline && !r().external}>
                <span class="sy-ch-chip" data-state="none">
                  {r().error ? `CI: ${r().error}` : 'No CI'}
                </span>
              </Show>
            </span>
          )}
        </For>
        <Show when={(v()?.rounds.length ?? 0) > 0}>
          <details class="relative fs-11.5" data-testid="review-rounds">
            <summary class="cursor-pointer text-[var(--sy-text-secondary)]">
              {v()!.rounds.length} {v()!.rounds.length === 1 ? 'round' : 'rounds'}
              {v()?.last_verdict ? ` · last: ${verdictLabel(v()!.last_verdict!.verdict)}` : ''}
            </summary>
            <ol class="absolute bottom-full left-0 z-10 m-0 mb-1 flex w-[min(420px,80vw)] list-none flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-2 shadow-[var(--sy-shadow-popover)]">
              <For each={v()!.rounds} keyed={(r) => r.id}>
                {(r) => (
                  <li class="flex flex-col">
                    <span>
                      <span class="font-semibold">Round {r().round}</span> · {verdictLabel(r().verdict)} ·{' '}
                      {r().reviewer === 'agent' ? (r().reviewer_agent ?? 'reviewer agent') : (r().decided_by ?? 'a person')}
                      {r().comments ? ` · ${r().comments} comments` : ''}
                    </span>
                    <Show when={r().note}>
                      <span class="whitespace-pre-wrap text-[var(--sy-text-muted)]">{r().note}</span>
                    </Show>
                  </li>
                )}
              </For>
            </ol>
          </details>
        </Show>
        <span class="flex-1" />
        <Show when={plan() ? approveActionLabel(plan()) : ''}>
          {(label) => (
            <span class="hidden max-w-[40ch] truncate fs-11.5 text-[var(--sy-text-muted)] md:inline" title={label()} data-testid="review-delivery-preview">
              {label()}
            </span>
          )}
        </Show>
        <button
          type="button"
          class="sy-btn sy-btn-sm bg-[var(--sy-green-soft)] text-[var(--sy-green)]"
          disabled={sending() || !!v()?.pending}
          title={plan() ? approveActionLabel(plan()) : 'Approve'}
          data-testid="review-drawer-approve"
          onClick={() => void decide('approved')}
        >
          <Icon name="check" size={11} /> Approve
        </button>
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          aria-expanded={changing() ? 'true' : 'false'}
          disabled={sending()}
          data-testid="review-drawer-request-changes"
          onClick={() => setChanging((x) => !x)}
        >
          {requestChangesLabel(openComments())}
        </button>
        <Show when={subject()?.task_id}>
          {(tid) => <SessionControls kind="task" sessionId={tid()} status={taskStatus()} vetoAlways={true} hideCancel={true} compact={true} />}
        </Show>
      </div>
      <Show when={message()}>
        {(m) => (
          <p class="m-0 fs-12 text-[var(--sy-text-secondary)]" role="status" data-testid="review-drawer-message">
            {m()}
          </p>
        )}
      </Show>
      <Show when={error()}>
        {(m) => (
          <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="review-drawer-error">
            {m()}
          </p>
        )}
      </Show>
    </div>
  );

  return (
    <ChangesShell
      title={props.title ?? subject()?.title ?? 'Review'}
      subtitle={
        <>
          {displayId(subject()?.sid ?? '')}
          <Show when={(v()?.next_round ?? 0) > 1}> · round {v()!.next_round}</Show>
          <Show when={d()}>{(x) => <> · {statsLabel(x().repos.reduce((s, r) => ({ files_changed: s.files_changed + r.stats.files_changed, insertions: s.insertions + r.stats.insertions, deletions: s.deletions + r.stats.deletions }), { files_changed: 0, insertions: 0, deletions: 0 }))}</>}</Show>
        </>
      }
      onClose={props.onClose}
      testId="review-drawer"
      onKeyDown={onKeyDown}
      toolbar={
        <>
          <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
            <span class="sy-sr-only sm:not-sr-only">Scope</span>
            <select
              class="sy-field sy-field-sm"
              data-testid="review-scope"
              value={range().scope}
              onChange={(e) => setScope(e.currentTarget.value as ReviewScope)}
            >
              <For each={scopeOptions(!!v()?.last_verdict)} keyed={(o) => o.value}>{(o) => <option value={o().value}>{o().label}</option>}</For>
            </select>
          </label>
          <Show when={range().scope === 'turn_range'}>
            <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
              turn
              <select
                class="sy-field sy-field-sm"
                data-testid="review-from-seq"
                value={String(range().from_seq ?? '')}
                onChange={(e) => setRange({ ...range(), from_seq: Number(e.currentTarget.value) })}
              >
                <For each={turns()} keyed={(t) => t.seq}>
                  {(t) => <option value={String(t().seq)}>{t().seq}</option>}
                </For>
              </select>
            </label>
          </Show>
          <Show when={(subject()?.repos.length ?? 0) > 1}>
            <label class="inline-flex items-center gap-1 text-[var(--sy-text-secondary)]">
              Repo
              <select
                class="sy-field sy-field-sm"
                data-testid="review-repo"
                value={range().repo ?? ''}
                onChange={(e) => setRange({ ...range(), repo: e.currentTarget.value || undefined })}
              >
                <option value="">All</option>
                <For each={subject()?.repos ?? []} keyed={(r) => r.repo_id ?? r.repo}>{(r) => <option value={r().repo_id ?? r().repo}>{r().repo}</option>}</For>
              </select>
            </label>
          </Show>
          <span class="flex-1" />
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft hidden md:inline-flex" aria-pressed={split.on() ? 'true' : 'false'} data-testid="changes-split" onClick={() => split.toggle()}>
            <Icon name="split" size={12} /> Side by side
          </button>
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" aria-pressed={blameOn() ? 'true' : 'false'} data-testid="changes-blame" onClick={() => setBlameOn((x) => !x)}>
            <Icon name="agent-history" size={12} /> Blame
          </button>
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" aria-pressed={guideOpen() ? 'true' : 'false'} data-testid="review-guide-toggle" onClick={() => setGuideOpen((x) => !x)}>
            <Icon name="list-todo" size={12} /> Guide
          </button>
        </>
      }
      status={
        view().state === 'error'
          ? { kind: 'error', text: (view() as { message: string }).message }
          : diff().state === 'loading'
            ? { kind: 'loading', text: 'Reading the change from the hub…' }
            : diff().state === 'error'
              ? { kind: 'error', text: (diff() as { message: string }).message }
              : null
      }
      railHeader={
        <div class="flex items-center gap-2">
          <span data-testid="review-seen-progress">
            {progress().seen}/{progress().total} seen
          </span>
          <progress class="h-1 flex-1" max={Math.max(1, progress().total)} value={progress().seen} aria-label="Files seen" />
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" disabled={progress().seen === progress().total} data-testid="review-mark-all-seen" onClick={() => void markAll()}>
            Mark all seen
          </button>
        </div>
      }
      files={files()}
      selected={selected()}
      onSelect={setSelected}
      onToggleSeen={(k, s) => void setSeen(k, s)}
      multiRepo={multiRepo()}
      pane={
        <Show when={current() && source() && paneReview() ? { f: current()!, src: source()!, rv: paneReview()! } : null}>
          {(p) => (
            <FilePane
              file={p().f}
              source={p().src}
              split={split.on()}
              blameRepo={blameOn() ? (repoOf(selected())?.repo_id ?? null) : null}
              review={p().rv}
              reveal={reveal()}
              onBack={() => setSelected(null)}
              onNavigate={props.onNavigate}
            />
          )}
        </Show>
      }
      aside={
        guideOpen() ? (
          <GuidePanel guide={v()?.guide} asking={asking()} error={guideError()} onGenerate={() => void generate()} onRef={goToRef} />
        ) : undefined
      }
      footer={verdictBar()}
    />
  );
}
