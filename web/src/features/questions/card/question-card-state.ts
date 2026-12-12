import { type Accessor, createMemo, createSignal } from 'solid-js';
import {
  type QuestionAdoptResult,
  type QuestionOption,
  type QuestionView,
  isPending,
} from '../../../core/models/question.models';
import {
  type GraceCountdown,
  graceCountdown,
  hasProposalReview,
  isQuestionDismissible,
  isSnoozed,
} from '../../../core/state/questions-logic';
import { useApp } from '../../../core/app-context';
import { displayId } from '../../../shared/DisplayId';
import { elapsedSince } from '../../../shared/duration';
import {
  type AskContext,
  type AskLayout,
  OBSERVED_ALLOW_OPTION,
  OBSERVED_DENY_OPTION,
  answersByAdopting,
  askContext,
  askLayout,
  recommendationText,
} from '../question-shape';

/** An "adopt and reply" the external CLI refused: what was being sent, to send it again. */
export interface AdoptConflict {
  adopt: QuestionAdoptResult;
  error?: string;
  /** The option whose click hit the conflict: "Stop CLI & reply" sends it again. */
  optionId?: string;
  /** A multi: the options that were ticked. */
  optionIds?: string[];
}

/**
 * One question card's state and actions: what the card's parts show and what its buttons
 * and keys do. Made once per card, for the question the card shows (`question` follows
 * the store, so the card updates in place as the question changes).
 */
export interface QuestionCardState {
  question: Accessor<QuestionView>;
  layout: Accessor<AskLayout>;
  pending: Accessor<boolean>;
  observed: Accessor<boolean>;
  /** Answering adopts the observed session first. */
  adopting: Accessor<boolean>;
  /** The options and the typed answer can be used (directly, or by adopting). */
  canAct: Accessor<boolean>;
  /** The answer controls show: it is pending, or an automatic answer can still be overridden. */
  answerable: Accessor<boolean>;
  busy: Accessor<boolean>;
  snoozed: Accessor<boolean>;
  dismissible: Accessor<boolean>;
  /** A side chat can be opened (read-only fork or orchestrator, including observed sessions). */
  discussable: Accessor<boolean>;
  /** True when rendered in the Decisions dialog (`detail`), false inline in a chat. */
  detail: Accessor<boolean>;
  delegable: Accessor<boolean>;
  takesText: Accessor<boolean>;
  waiting: Accessor<string>;
  recommendation: Accessor<string>;
  context: Accessor<AskContext | null>;
  grace: Accessor<GraceCountdown | null>;
  graceHeld: Accessor<boolean>;
  /** An orchestrator's or autopilot's proposed answer waits for review. */
  hasProposal: Accessor<boolean>;
  /** While a proposal waits, the options show only once the user chooses to pick another. */
  vetoOpen: Accessor<boolean>;
  setVetoOpen: (open: boolean) => void;
  text: Accessor<string>;
  setText: (text: string) => void;
  conflict: Accessor<AdoptConflict | null>;
  clearConflict: () => void;
  /** Answers with an option (and what is typed, as a note). */
  choose: (o: QuestionOption) => void;
  /** A multi: the ids of the options ticked (once answered: the ones that were sent). */
  picked: Accessor<ReadonlySet<string>>;
  /** A multi: ticks or unticks an option. */
  toggle: (o: QuestionOption) => void;
  /** A multi: at least one option is ticked and can be sent. */
  canSendPicked: Accessor<boolean>;
  /** A multi: answers with the options ticked, in the question's order (and what is typed, as a note). */
  sendPicked: () => boolean;
  /** Enter: the primary action (a multi: send the ticked options; while a proposal waits for review: accept it). */
  primary: () => boolean;
  /** Commits the proposed answer now. */
  acceptProposal: () => void;
  /** N: the option that says no. */
  negative: () => boolean;
  /** 1–9: a choice's option (a multi: ticks or unticks it). */
  pick: (index: number) => boolean;
  /** Sends what is typed as the answer. */
  sendText: () => void;
  /** "Stop CLI & reply": the refused adopt again, stopping the external CLI. */
  forceAdopt: () => void;
  /** Opens the side chat (in the Decisions dialog, on this question). */
  discuss: () => boolean;
  delegate: () => boolean;
  snooze: (minutes: number) => void;
  dismiss: () => void;
  openInDecisions: () => void;
}

export function createQuestionCard(
  question: Accessor<QuestionView>,
  layoutMode: Accessor<'detail' | 'inline'> = () => 'inline',
): QuestionCardState {
  const app = useApp();
  // What is typed belongs to one question: a card kept across questions must not carry it over.
  const [typed, setTyped] = createSignal({ id: '', text: '' });
  const [conflictFor, setConflictFor] = createSignal<({ id: string } & AdoptConflict) | null>(null);
  const [vetoFor, setVetoFor] = createSignal('');
  // What is ticked belongs to one question too.
  const [ticked, setTicked] = createSignal<{ id: string; ids: ReadonlySet<string> }>({ id: '', ids: new Set() });

  const text = () => (typed().id === question().id ? typed().text : '');
  const setText = (value: string) => {
    setTyped({ id: question().id, text: value });
    if (conflictFor()) setConflictFor(null);
  };

  const layout = createMemo(() => askLayout(question()));
  const pending = createMemo(() => isPending(question()));
  const observed = createMemo(() => !!question().observed);
  const adopting = createMemo(() => answersByAdopting(question()));
  const canAnswer = createMemo(() => app.questions.canAnswer(question()));
  const canAct = createMemo(() => canAnswer() || adopting());
  const busy = createMemo(() => app.questions.busy.has(question().id));
  const hasProposal = createMemo(() => hasProposalReview(question()));
  const vetoOpen = createMemo(() => vetoFor() === question().id);
  const conflict = createMemo<AdoptConflict | null>(() => {
    const c = conflictFor();
    return c && c.id === question().id ? c : null;
  });
  const answerable = createMemo(() => pending() || canAnswer());
  const takesText = createMemo(
    () => (!observed() || adopting()) && (question().allow_text || !question().options?.length),
  );
  const detail = createMemo(() => layoutMode() === 'detail');
  const snoozed = createMemo(() => isSnoozed(question(), app.questions.now()));
  const dismissible = createMemo(() => isQuestionDismissible(question()));
  const discussable = createMemo(() => pending());
  const delegable = createMemo(() => !observed() && question().status === 'open');
  const waiting = createMemo(() => elapsedSince(question().blocked_since, app.questions.now()));
  const recommendation = createMemo(() => recommendationText(question(), layout()));
  const context = createMemo(() => askContext(question(), layout().kind, layoutMode()));
  const grace = createMemo(() => graceCountdown(question(), app.questions.now()));
  const graceHeld = createMemo(() => !!question().delegation?.held_at);
  const ready = () => canAct() && !busy() && (!hasProposal() || vetoOpen());
  // Until the user ticks something, an answered multi shows what was sent.
  const picked = createMemo<ReadonlySet<string>>(() => {
    const t = ticked();
    if (t.id === question().id) return t.ids;
    return new Set(pending() ? [] : (question().answer?.option_ids ?? []));
  });
  /** The ticked options' ids, in the question's order. */
  const pickedIds = () => (question().options ?? []).filter((o) => picked().has(o.id)).map((o) => o.id);
  const clearEntered = (id: string) => {
    setTyped((cur) => (cur.id === id ? { id, text: '' } : cur));
    setTicked((cur) => (cur.id === id ? { id: '', ids: new Set<string>() } : cur));
  };

  const adoptReply = (forceStop: boolean, picks: { optionId?: string; optionIds?: string[] } = {}) => {
    const q = question();
    const note = text().trim();
    const { optionId, optionIds } = picks;
    if (!note && !optionId && !optionIds?.length) return;
    void app.questions.adoptReply(q, { optionId, optionIds, text: note }, forceStop).then((res) => {
      if (!res) return;
      if (res.question) {
        clearEntered(q.id);
        setConflictFor(null);
        if (res.adopt?.chat_sid) {
          const did =
            optionId === OBSERVED_ALLOW_OPTION
              ? 'allowed the action'
              : optionId === OBSERVED_DENY_OPTION
                ? 'told the agent not to run it'
                : 'sent your reply';
          app.toast.showInfo(`Adopted into ${displayId(res.adopt.chat_sid)} and ${did}.`);
        }
        return;
      }
      if (res.adopt && !res.adopt.ok) {
        setConflictFor({ id: q.id, adopt: res.adopt, error: res.error, optionId, optionIds });
      }
    });
  };

  const choose = (o: QuestionOption) => {
    if (!ready()) return;
    const q = question();
    if (observed()) {
      adoptReply(false, { optionId: o.id });
      return;
    }
    const note = q.allow_text ? text().trim() : '';
    void app.questions.answer(q, note ? { option_id: o.id, text: note } : { option_id: o.id }).then((ok) => {
      if (ok) setTyped((cur) => (cur.id === q.id ? { id: q.id, text: '' } : cur));
    });
  };

  const toggle = (o: QuestionOption) => {
    if (!ready() || !layout().checks) return;
    const id = question().id;
    const shown = picked();
    // From the latest ticks, so two keys in a row both count.
    setTicked((cur) => {
      const ids = new Set(cur.id === id ? cur.ids : shown);
      if (!ids.delete(o.id)) ids.add(o.id);
      return { id, ids };
    });
    if (conflictFor()) setConflictFor(null);
  };

  const canSendPicked = createMemo(() => layout().checks && ready() && pickedIds().length > 0);

  const sendPicked = (): boolean => {
    if (!canSendPicked()) return false;
    const q = question();
    const optionIds = pickedIds();
    if (observed()) {
      adoptReply(false, { optionIds });
      return true;
    }
    const note = q.allow_text ? text().trim() : '';
    void app.questions
      .answer(q, note ? { option_ids: optionIds, text: note } : { option_ids: optionIds })
      .then((ok) => {
        if (ok) clearEntered(q.id);
      });
    return true;
  };

  const chooseIf = (o: QuestionOption | undefined): boolean => {
    if (!o || !ready()) return false;
    choose(o);
    return true;
  };

  const openHere = () => {
    const q = question();
    if (!app.questions.panelOpen() || app.questions.selectedId() !== q.id) app.decisions.open(`q:${q.id}`);
  };

  return {
    question,
    layout,
    pending,
    observed,
    adopting,
    canAct,
    answerable,
    busy,
    snoozed,
    dismissible,
    discussable,
    detail,
    delegable,
    takesText,
    waiting,
    recommendation,
    context,
    grace,
    graceHeld,
    hasProposal,
    vetoOpen,
    setVetoOpen: (open) => setVetoFor(open ? question().id : ''),
    text,
    setText,
    conflict,
    clearConflict: () => setConflictFor(null),
    choose,
    picked,
    toggle,
    canSendPicked,
    sendPicked,
    primary: () => {
      if (hasProposal() && !vetoOpen()) {
        if (busy()) return false;
        void app.questions.accept(question());
        return true;
      }
      return layout().checks ? sendPicked() : chooseIf(layout().primary);
    },
    acceptProposal: () => void app.questions.accept(question()),
    negative: () => chooseIf(layout().negative),
    pick: (index) => {
      const o = layout().others[index];
      if (layout().checks) {
        if (!o || !ready()) return false;
        toggle(o);
        return true;
      }
      return layout().list ? chooseIf(o) : false;
    },
    sendText: () => {
      const note = text().trim();
      if (!note || !canAct() || busy()) return;
      // A multi with options ticked: the text goes with them, as a note.
      if (sendPicked()) return;
      const q = question();
      if (observed()) {
        adoptReply(false);
        return;
      }
      void app.questions.answer(q, { text: note }).then((ok) => {
        if (ok) setTyped((cur) => (cur.id === q.id ? { id: q.id, text: '' } : cur));
      });
    },
    forceAdopt: () => adoptReply(true, { optionId: conflict()?.optionId, optionIds: conflict()?.optionIds }),
    discuss: () => {
      if (!pending()) return false;
      openHere();
      app.questions.threadOpen.set(true);
      return true;
    },
    delegate: () => {
      if (observed() || question().status !== 'open' || busy()) return false;
      void app.questions.delegate(question());
      return true;
    },
    snooze: (minutes) => void app.questions.snooze(question(), minutes),
    dismiss: () => void app.questions.dismiss(question()),
    openInDecisions: () => app.decisions.open(`q:${question().id}`),
  };
}
