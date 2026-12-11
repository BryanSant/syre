/**
 * What a question's card shows, read from the question alone (no state): the kind of ask,
 * which option is the primary action and which says no, the labels, the recommendation
 * and the context. The card, the Decisions queue and the batch all read the same answers.
 */
import {
  type QuestionOption,
  type QuestionView,
  isPending,
} from '../../core/models/question.models';
import { isSnoozed } from '../../core/state/questions-logic';
import { observedClientLabel } from '../../core/state/work-logic';

/**
 * The kind of ask, as its chip and its queue row name it: a yes or no to a proposal, a
 * pick of one listed alternative, any number of the listed items, words, an observed
 * session's own prompt, or a permission.
 */
export type AskKind = 'confirm' | 'choice' | 'multi' | 'open' | 'prompt' | 'permission';

/** The chip's text for a kind. */
export function askKindLabel(kind: AskKind): string {
  switch (kind) {
    case 'confirm':
      return 'Confirm';
    case 'choice':
      return 'Choice';
    case 'multi':
      return 'Pick any';
    case 'open':
      return 'Question';
    case 'prompt':
      return 'Prompt';
    case 'permission':
      return 'Permission';
  }
}

/** A kind as a queue row names it, in lower case: the kind's own word, a multi "pick any". */
export function askKindRowLabel(kind: AskKind): string {
  return kind === 'multi' ? 'pick any' : kind;
}

export function askKind(q: Pick<QuestionView, 'kind' | 'source' | 'prose_shape' | 'options'>): AskKind {
  if (q.kind === 'permission') return 'permission';
  if (q.source === 'observed') return 'prompt';
  if (q.prose_shape) return q.prose_shape;
  return q.options?.length ? 'choice' : 'open';
}

/** What the "elevated" chip says of a prose question whose yes is not routine (`prose_stakes`). */
export const ELEVATED_STAKES_HINT = 'Elevated stakes: a yes could publish, delete or spend something';

/** The option ids the hub gives a prose question (internal/question/prose.go). */
export const GO_AHEAD_OPTION = 'go_ahead';
export const NO_OPTION = 'no';
export const YOU_DECIDE_OPTION = 'you_decide';

/**
 * The option ids the hub gives an observed session's native permission prompt
 * (internal/question/observed_allow.go): Allow adopts the session and lets the one call
 * the prompt showed run; Deny adopts it and tells the agent not to run it.
 */
export const OBSERVED_ALLOW_OPTION = 'observed_allow';
export const OBSERVED_DENY_OPTION = 'observed_deny';

function isReject(o: QuestionOption): boolean {
  return (o.kind ?? '').startsWith('reject') || /^(deny|reject)\b/i.test(o.label);
}

/** How a question's options are laid out. */
export interface AskLayout {
  kind: AskKind;
  /** The one primary action (Enter): go ahead, allow, the recommended choice, "You decide". */
  primary?: QuestionOption;
  /** The option that says no (N): "No", "Deny". */
  negative?: QuestionOption;
  /**
   * A choice and a multi: every option, in order, numbered 1–9. Otherwise the options that
   * are neither the primary nor the negative (a permission's "Always allow").
   */
  others: QuestionOption[];
  /** A choice: one full-width button per option. */
  list: boolean;
  /** A multi: one checkbox per option and a Send for the ones ticked. */
  checks: boolean;
}

export function askLayout(q: Pick<QuestionView, 'kind' | 'source' | 'prose_shape' | 'options'>): AskLayout {
  const kind = askKind(q);
  const options = q.options ?? [];
  switch (kind) {
    case 'permission': {
      const negative = options.find(isReject);
      const primary = options.find((o) => o.kind === 'allow_once') ?? options.find((o) => o !== negative);
      return { kind, primary, negative, others: options.filter((o) => o !== primary && o !== negative), list: false, checks: false };
    }
    case 'confirm': {
      const primary = options.find((o) => o.id === GO_AHEAD_OPTION) ?? options.find((o) => o.recommended) ?? options[0];
      const negative = options.find((o) => o.id === NO_OPTION) ?? options.find((o) => o !== primary);
      return { kind, primary, negative, others: options.filter((o) => o !== primary && o !== negative), list: false, checks: false };
    }
    case 'choice':
      return { kind, primary: options.find((o) => o.recommended), others: options, list: true, checks: false };
    case 'multi':
      return { kind, others: options, list: false, checks: true };
    case 'open':
    case 'prompt': {
      const primary = options.find((o) => o.id === YOU_DECIDE_OPTION);
      return { kind, primary, others: options.filter((o) => o !== primary), list: options.length > (primary ? 1 : 0), checks: false };
    }
  }
}

/** Whether answering goes through "adopt and reply" (an observed session Syre can adopt). */
export function answersByAdopting(q: Pick<QuestionView, 'observed' | 'adopt_eligible' | 'status'>): boolean {
  return !!q.observed && !!q.adopt_eligible && isPending(q);
}

/**
 * The primary button's text. An option's own label, except where the click also adopts an
 * observed session: then it says so ("Adopt and go ahead", "Adopt and allow").
 */
export function primaryLabel(q: QuestionView, layout: AskLayout): string {
  const o = layout.primary;
  if (!o) return '';
  if (!answersByAdopting(q) || layout.list) return o.label;
  if (layout.kind === 'permission') return 'Adopt and allow';
  if (o.id === GO_AHEAD_OPTION) return 'Adopt and go ahead';
  return o.label;
}

/** "Claude", "Orchestrator", or for an observed session "Claude in a terminal". */
export function askerName(q: Pick<QuestionView, 'agent' | 'orchestrator' | 'observed' | 'observed_client'>): string {
  if (q.orchestrator) return 'Orchestrator';
  const a = q.agent || 'agent';
  const name = a.charAt(0).toUpperCase() + a.slice(1);
  if (!q.observed) return name;
  return `${name} in ${observedClientLabel(q.observed_client) ?? 'a terminal'}`;
}

/** The agent's name alone, for "Claude recommends" and "Recommended by Claude". */
export function agentName(q: Pick<QuestionView, 'agent' | 'orchestrator'>): string {
  if (q.orchestrator) return 'The orchestrator';
  const a = q.agent || 'the agent';
  return a.charAt(0).toUpperCase() + a.slice(1);
}

/**
 * The recommendation block's text: what a confirm's "Go ahead" agrees to, verbatim (the
 * hub keeps it as that option's consequence). A choice marks its recommended option
 * instead.
 */
export function recommendationText(q: QuestionView, layout: AskLayout): string {
  if (layout.kind !== 'confirm' || layout.primary?.id !== GO_AHEAD_OPTION) return '';
  return (layout.primary.consequence ?? '').trim();
}

/** The context disclosure: its label and whether it starts open. */
export interface AskContext {
  label: string;
  open: boolean;
}

/**
 * A prose question's context is the end of the agent's message, which the transcript
 * already shows: collapsed. An open question has nothing else to go on, and an
 * `ask_user` context was written for this decision: open.
 */
export function askContext(q: QuestionView, kind: AskKind): AskContext | null {
  const context = (q.context ?? '').trim();
  const why = (q.why_now ?? '').trim();
  if (!context && !why) return null;
  if (q.source !== 'prose') return { label: 'Context and why now', open: true };
  const paragraphs = context.split(/\n\s*\n/).filter((p) => p.trim()).length;
  const count = paragraphs > 1 ? ` (${paragraphs} paragraphs)` : '';
  return { label: `the end of its message${count}`, open: kind === 'open' };
}

/** A waiting time as a screen reader says it: "4 minutes", "1 hour 5 minutes", "2 days". */
export function spokenDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return '';
  const unit = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 's'}`;
  const s = Math.round(ms / 1000);
  if (s < 60) return unit(s, 'second');
  const m = Math.floor(s / 60);
  if (m < 60) return unit(m, 'minute');
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${unit(h, 'hour')} ${unit(m % 60, 'minute')}` : unit(h, 'hour');
  const d = Math.floor(h / 24);
  return h % 24 ? `${unit(d, 'day')} ${unit(h % 24, 'hour')}` : unit(d, 'day');
}

/**
 * Whether a question is part of "Go ahead on all N confirms": a confirm with a Go ahead
 * option that is open, not set aside, and answered directly. An observed session's
 * question never is, whatever its kind (a confirm, or a native permission prompt with
 * Allow and Deny): answering it adopts the session and closes its CLI.
 */
export function inConfirmBatch(q: QuestionView, now = Date.now()): boolean {
  if (q.observed || q.status !== 'open' || isSnoozed(q, now)) return false;
  return askKind(q) === 'confirm' && !!q.options?.some((o) => o.id === GO_AHEAD_OPTION);
}
