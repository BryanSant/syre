import { DestroyRef, Injectable, effect, inject, untracked } from '@angular/core';
import { QuestionView, isPending } from '../models/question.models';
import { Task, TaskStatus } from '../models/syre.models';
import { FleetStore, basenamePath } from '../state/fleet.store';
import { NeedsYouStore } from '../state/needs-you.store';
import {
  QuestionEscalationReason,
  formatSince,
  graceCountdown,
  questionEscalationReason,
} from '../state/questions-logic';
import { QuestionsStore } from '../state/questions.store';
import { HostService } from './host.service';
import { DESKTOP_NOTIFY_KEY } from './push.service';
import { SessionNavService } from './session-nav.service';

/** Coalescing window for bursts of arriving Needs You questions (2–3s). */
export const QUESTION_BURST_WINDOW_MS = 2_500;
/** How often pending questions are checked for Tier 2 escalation while any are open. */
export const ESCALATION_POLL_MS = 1_000;
/** Replacement tag for coalesced burst summary notifications. */
export const QUESTIONS_BURST_TAG = 'syre-questions-burst';

/** Replacement tag for a single question's Tier 1 arrival and Tier 2 escalation notifications. */
export function questionNotificationTag(questionId: string): string {
  return `syre-question-${questionId}`;
}

export type ChimeKind = 'waiting' | 'escalated' | 'completed' | 'failed';

/** A notification the hub sends to the desktop app's subscription (SYR-MAZXQ). */
export interface HubNotification {
  category: string;
  title: string;
  body: string;
  url: string;
  tag?: string;
}

@Injectable({ providedIn: 'root' })
export class NotificationService {
  private readonly fleet = inject(FleetStore);
  private readonly nav = inject(SessionNavService);
  private readonly host = inject(HostService);
  private readonly questionsStore = inject(QuestionsStore);
  private readonly needsYou = inject(NeedsYouStore);

  private audioCtx: AudioContext | null = null;
  private readonly pendingArrivals = new Map<string, QuestionView>();
  private burstTimer: ReturnType<typeof setTimeout> | null = null;
  private escalationTimer: ReturnType<typeof setInterval> | null = null;
  private readonly escalatedReasons = new Map<string, Set<QuestionEscalationReason>>();

  constructor() {
    effect(() => {
      const pending = this.questionsStore.pending();
      untracked(() => {
        this.pruneEscalations(pending);
        if (pending.length > 0) {
          this.startEscalationMonitor();
        } else {
          this.stopEscalationMonitor();
        }
      });
    });

    inject(DestroyRef).onDestroy(() => {
      this.clearBurstTimer();
      this.stopEscalationMonitor();
      this.pendingArrivals.clear();
      this.escalatedReasons.clear();
    });
  }

  async requestDesktopPermission(): Promise<NotificationPermission | 'unsupported'> {
    if (this.host.isDesktopApp) return this.host.requestPermission();
    if (typeof window === 'undefined' || !('Notification' in window)) {
      return 'unsupported';
    }
    if (Notification.permission === 'granted') {
      return 'granted';
    }
    try {
      return await Notification.requestPermission();
    } catch {
      return 'denied';
    }
  }

  notifyTaskTransition(prevStatus: TaskStatus | undefined, task: Task, workerName: string): void {
    if (!task || task.origin === 'scratch' || task.agent === 'shell') return;
    if (prevStatus === task.status) return;

    const isWaiting = task.status === 'waiting_input';
    const isDone = task.status === 'completed';
    const isFailed = task.status === 'failed';
    if (!isWaiting && !isDone && !isFailed) return;

    const pageUnfocused =
      typeof document !== 'undefined' && (document.hidden || (typeof document.hasFocus === 'function' && !document.hasFocus()));
    const isActiveTab = this.nav.isOpen(task.sid);

    const settings = this.fleet.settings();
    if (settings.notify_sound) {
      if (isWaiting) {
        this.playChime('waiting');
      } else if (isDone) {
        this.playChime('completed');
      } else if (isFailed) {
        this.playChime('failed');
      }
    }

    if (settings.notify_desktop && (pageUnfocused || !isActiveTab)) {
      this.showDesktopNotification(task, workerName, isWaiting ? 'waiting' : isDone ? 'completed' : 'failed');
    }
  }

  /**
   * Tier 1 (Arrival): queues every new Needs You question (ask_user, elicitation, prose)
   * into a short burst-coalescing window so rapid bursts play one gentle chime and emit
   * one summary notification ("N questions need you").
   */
  notifyQuestionArrival(question: QuestionView): void {
    if (!question?.id || !isPending(question)) return;
    this.pendingArrivals.set(question.id, question);
    if (!this.burstTimer) {
      this.burstTimer = setTimeout(() => {
        this.burstTimer = null;
        this.flushQuestionArrivals();
      }, QUESTION_BURST_WINDOW_MS);
    }
  }

  /**
   * Tier 2 (Escalation / Deadline Near): plays a crisper, brighter rising 3-note chime
   * and re-sends an OS desktop notification with the same replacement tag as Tier 1.
   */
  notifyQuestionEscalation(
    question: QuestionView,
    reason: QuestionEscalationReason,
    now = Date.now(),
  ): void {
    if (!question?.id || !isPending(question)) return;
    const settings = this.fleet.settings();
    if (settings.notify_sound) {
      this.playChime('escalated');
    }
    if (settings.notify_desktop) {
      const { title, body } = this.describeQuestionEscalation(question, reason, now);
      this.sendQuestionNotification({
        title,
        body,
        tag: questionNotificationTag(question.id),
        url: question.chat_sid ? `/command/${question.chat_sid}` : '/command',
        onClick: () => this.needsYou.open(`q:${question.id}`),
      });
    }
  }

  /** Evaluates all pending questions for Tier 2 escalation (called on a 1s tick while any are pending). */
  checkEscalations(now = Date.now()): void {
    const pending = this.questionsStore.pending();
    this.pruneEscalations(pending);
    for (const q of pending) {
      const held = this.questionsStore.isGraceHeld(q.id);
      const reason = questionEscalationReason(q, now, held);
      if (!reason) continue;
      let fired = this.escalatedReasons.get(q.id);
      if (fired?.has(reason)) continue;
      if (!fired) {
        fired = new Set<QuestionEscalationReason>();
        this.escalatedReasons.set(q.id, fired);
      }
      fired.add(reason);
      this.notifyQuestionEscalation(q, reason, now);
    }
  }

  private flushQuestionArrivals(): void {
    if (this.pendingArrivals.size === 0) return;
    const batch: QuestionView[] = [];
    for (const [id, queued] of this.pendingArrivals) {
      const live = this.questionsStore.question(id);
      const current = live ?? queued;
      if (isPending(current)) {
        batch.push(current);
      }
    }
    this.pendingArrivals.clear();
    if (batch.length === 0) return;

    const settings = this.fleet.settings();
    if (settings.notify_sound) {
      this.playChime('waiting');
    }
    if (!settings.notify_desktop) return;

    if (batch.length === 1) {
      const q = batch[0];
      const { title, body } = this.describeQuestionArrival(q);
      this.sendQuestionNotification({
        title,
        body,
        tag: questionNotificationTag(q.id),
        url: q.chat_sid ? `/command/${q.chat_sid}` : '/command',
        onClick: () => this.needsYou.open(`q:${q.id}`),
      });
    } else {
      const preview = batch
        .slice(0, 2)
        .map((q) => q.prompt.trim())
        .filter(Boolean)
        .join(' · ');
      const extra = batch.length > 2 ? ` (+${batch.length - 2} more)` : '';
      this.sendQuestionNotification({
        title: `${batch.length} questions need you`,
        body: `${preview.slice(0, 110)}${extra}`.trim() || 'Open Needs you to respond.',
        tag: QUESTIONS_BURST_TAG,
        url: '/command',
        onClick: () => this.needsYou.open(),
      });
    }
  }

  private startEscalationMonitor(): void {
    if (this.escalationTimer || typeof setInterval === 'undefined') return;
    this.escalationTimer = setInterval(() => this.checkEscalations(Date.now()), ESCALATION_POLL_MS);
  }

  private stopEscalationMonitor(): void {
    if (this.escalationTimer) {
      clearInterval(this.escalationTimer);
      this.escalationTimer = null;
    }
  }

  private clearBurstTimer(): void {
    if (this.burstTimer) {
      clearTimeout(this.burstTimer);
      this.burstTimer = null;
    }
  }

  private pruneEscalations(pending: readonly QuestionView[]): void {
    if (this.escalatedReasons.size === 0) return;
    const liveIds = new Set(pending.map((q) => q.id));
    for (const id of this.escalatedReasons.keys()) {
      if (!liveIds.has(id)) {
        this.escalatedReasons.delete(id);
      }
    }
  }

  private playChime(kind: ChimeKind): void {
    if (typeof window === 'undefined') return;
    const AudioCtor =
      window.AudioContext || (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
    if (!AudioCtor) return;
    try {
      if (!this.audioCtx) {
        this.audioCtx = new AudioCtor();
      }
      const ctx = this.audioCtx;
      if (ctx.state === 'suspended') {
        void ctx.resume();
      }
      const now = ctx.currentTime;
      if (kind === 'waiting') {
        // Tier 1: gentle two-tone arrival prompt
        this.tone(ctx, 587.33, now, 0.11, 0.055, 'sine');
        this.tone(ctx, 880.0, now + 0.12, 0.16, 0.05, 'sine');
      } else if (kind === 'escalated') {
        // Tier 2: crisper, brighter rising 3-note urgent pulse
        this.tone(ctx, 659.25, now, 0.09, 0.075, 'triangle');
        this.tone(ctx, 880.0, now + 0.1, 0.09, 0.08, 'triangle');
        this.tone(ctx, 1174.66, now + 0.2, 0.16, 0.085, 'triangle');
      } else if (kind === 'completed') {
        // Soft harmonic rising fifth
        this.tone(ctx, 523.25, now, 0.12, 0.045, 'sine');
        this.tone(ctx, 659.25, now + 0.09, 0.16, 0.04, 'sine');
      } else {
        // Subtle low descending error tone
        this.tone(ctx, 329.63, now, 0.14, 0.05, 'sine');
        this.tone(ctx, 246.94, now + 0.13, 0.18, 0.045, 'sine');
      }
    } catch {
      // Ignore browser autoplay restrictions when user hasn't interacted yet
    }
  }

  private tone(
    ctx: AudioContext,
    freq: number,
    start: number,
    dur: number,
    peakGain: number,
    type: OscillatorType = 'sine',
  ): void {
    const osc = ctx.createOscillator();
    const gain = ctx.createGain();
    osc.type = type;
    osc.frequency.setValueAtTime(freq, start);
    gain.gain.setValueAtTime(0.0001, start);
    gain.gain.exponentialRampToValueAtTime(peakGain, start + 0.015);
    gain.gain.exponentialRampToValueAtTime(0.0001, start + dur);
    osc.connect(gain);
    gain.connect(ctx.destination);
    osc.start(start);
    osc.stop(start + dur + 0.02);
  }

  private sendQuestionNotification(opts: {
    title: string;
    body: string;
    tag: string;
    url: string;
    onClick: () => void;
  }): void {
    if (this.host.isDesktopApp) {
      if (desktopNotificationsOn() && !pageFocused()) return;
      this.host.notify({ title: opts.title, body: opts.body, tag: opts.tag, url: opts.url });
      return;
    }
    if (typeof window === 'undefined' || !('Notification' in window)) return;
    if (Notification.permission !== 'granted') return;

    try {
      const n = new Notification(opts.title, {
        body: opts.body,
        tag: opts.tag,
        icon: 'logo.svg',
      });
      n.onclick = () => {
        try {
          window.focus();
        } catch {
          // ignore
        }
        opts.onClick();
        n.close();
      };
    } catch {
      // ignore notification errors
    }
  }

  private describeQuestionArrival(q: QuestionView): { title: string; body: string } {
    const who = q.executor ? 'Executor' : q.agent || 'Agent';
    const title = q.kind === 'permission' ? `${who} needs permission` : `${who} needs you`;
    const context = [q.machine_name, q.chat_title].filter(Boolean).join(' · ');
    const prompt = (q.prompt || '').trim().slice(0, 110);
    const body = context ? `${context} — ${prompt}` : prompt;
    return { title, body };
  }

  private describeQuestionEscalation(
    q: QuestionView,
    reason: QuestionEscalationReason,
    now: number,
  ): { title: string; body: string } {
    const who = q.executor ? 'Executor' : q.agent || 'Agent';
    if (reason === 'deadline') {
      const g = graceCountdown(q, now);
      const secs = g ? g.remainingSeconds : 15;
      const choice = q.delegation?.label || q.delegation?.text;
      const title = `Deadline near (${secs}s) · ${who}`;
      const body = choice
        ? `Auto-answering “${choice}” soon — ${q.prompt.slice(0, 90)}`
        : q.prompt.slice(0, 110);
      return { title, body };
    }
    const waited = formatSince(q.blocked_since || q.created_at, now) || '2m';
    return {
      title: `Still waiting (${waited}) · ${who} needs you`,
      body: (q.prompt || '').trim().slice(0, 110),
    };
  }

  /** The desktop app shows the hub's notification natively; a browser ignores it. */
  showHubNotification(n: HubNotification): void {
    if (!this.host.isDesktopApp || !n?.title) return;
    this.host.notify({ title: n.title, body: n.body ?? '', tag: n.tag, url: n.url });
  }

  private showDesktopNotification(task: Task, workerName: string, kind: 'waiting' | 'completed' | 'failed'): void {
    if (this.host.isDesktopApp) {
      // The hub's notifications cover an unfocused window; this one only adds the
      // focused window's "another session" alerts, which the hub never sends.
      if (desktopNotificationsOn() && !pageFocused()) return;
      const { title, body } = this.describe(task, workerName, kind);
      this.host.notify({ title, body, tag: `syre-task-${task.id}`, url: task.sid ? `/command/${task.sid}` : '/' });
      return;
    }
    if (typeof window === 'undefined' || !('Notification' in window)) return;
    if (Notification.permission !== 'granted') return;

    const { title, body } = this.describe(task, workerName, kind);

    try {
      const n = new Notification(title, {
        body,
        tag: `syre-task-${task.id}`,
        icon: 'logo.svg',
      });
      n.onclick = () => {
        try {
          window.focus();
        } catch {
          // ignore
        }
        this.nav.openTask(task);
        n.close();
      };
    } catch {
      // ignore notification errors
    }
  }

  private describe(task: Task, workerName: string, kind: 'waiting' | 'completed' | 'failed'): { title: string; body: string } {
    const dir = basenamePath(task.effective_dir || task.workdir) || task.agent;
    const title =
      kind === 'waiting'
        ? `${task.agent} needs your input`
        : kind === 'completed'
          ? `${task.agent} finished`
          : `${task.agent} failed`;
    const body = `${workerName || 'machine'} · ${dir}${task.summary ? ` — ${task.summary.slice(0, 90)}` : ''}`;
    return { title, body };
  }
}

function desktopNotificationsOn(): boolean {
  try {
    return localStorage.getItem(DESKTOP_NOTIFY_KEY) === '1';
  } catch {
    return false;
  }
}

function pageFocused(): boolean {
  return typeof document !== 'undefined' && !document.hidden && (typeof document.hasFocus !== 'function' || document.hasFocus());
}
