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
  /** A side chat can be opened (not for a session Syre does not run yet). */
  discussable: Accessor<boolean>;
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
  /** Enter: the primary action (while a proposal waits for review: accept it). */
  primary: () => boolean;
  /** Commits the proposed answer now. */
  acceptProposal: () => void;
  /** N: the option that says no. */
  negative: () => boolean;
  /** 1–9: a choice's option. */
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

export function createQuestionCard(question: Accessor<QuestionView>): QuestionCardState {
  const app = useApp();
  // What is typed belongs to one question: a card kept across questions must not carry it over.
  const [typed, setTyped] = createSignal({ id: '', text: '' });
  const [conflictFor, setConflictFor] = createSignal<({ id: string } & AdoptConflict) | null>(null);
  const [vetoFor, setVetoFor] = createSignal('');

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
  const snoozed = createMemo(() => isSnoozed(question(), app.questions.now()));
  const dismissible = createMemo(() => isQuestionDismissible(question()));
  const discussable = createMemo(() => pending() && !observed());
  const delegable = createMemo(() => !observed() && question().status === 'open');
  const waiting = createMemo(() => elapsedSince(question().blocked_since, app.questions.now()));
  const recommendation = createMemo(() => recommendationText(question(), layout()));
  const context = createMemo(() => askContext(question(), layout().kind));
  const grace = createMemo(() => graceCountdown(question(), app.questions.now()));
  const graceHeld = createMemo(() => !!question().delegation?.held_at);
  const ready = () => canAct() && !busy() && (!hasProposal() || vetoOpen());

  const adoptReply = (forceStop: boolean, optionId?: string) => {
    const q = question();
    const note = text().trim();
    if (!note && !optionId) return;
    void app.questions.adoptReply(q, { optionId, text: note }, forceStop).then((res) => {
      if (!res) return;
      if (res.question) {
        setTyped((cur) => (cur.id === q.id ? { id: q.id, text: '' } : cur));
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
        setConflictFor({ id: q.id, adopt: res.adopt, error: res.error, optionId });
      }
    });
  };

  const choose = (o: QuestionOption) => {
    if (!ready()) return;
    const q = question();
    if (observed()) {
      adoptReply(false, o.id);
      return;
    }
    const note = q.allow_text ? text().trim() : '';
    void app.questions.answer(q, note ? { option_id: o.id, text: note } : { option_id: o.id }).then((ok) => {
      if (ok) setTyped((cur) => (cur.id === q.id ? { id: q.id, text: '' } : cur));
    });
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
    primary: () => {
      if (hasProposal() && !vetoOpen()) {
        if (busy()) return false;
        void app.questions.accept(question());
        return true;
      }
      return chooseIf(layout().primary);
    },
    acceptProposal: () => void app.questions.accept(question()),
    negative: () => chooseIf(layout().negative),
    pick: (index) => (layout().list ? chooseIf(layout().others[index]) : false),
    sendText: () => {
      const note = text().trim();
      if (!note || !canAct() || busy()) return;
      const q = question();
      if (observed()) {
        adoptReply(false);
        return;
      }
      void app.questions.answer(q, { text: note }).then((ok) => {
        if (ok) setTyped((cur) => (cur.id === q.id ? { id: q.id, text: '' } : cur));
      });
    },
    forceAdopt: () => adoptReply(true, conflict()?.optionId),
    discuss: () => {
      if (!pending() || observed()) return false;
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
