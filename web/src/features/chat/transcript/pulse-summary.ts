import type { BoardPulse, PulseAutopilot, PulseTrigger, PulseTriggerKind } from '../../../core/models/agent-chat.models';

/** Visual emphasis for a board pulse indicator. */
export type PulseTone = 'warn' | 'neutral';

const WARN_TRIGGERS = new Set<PulseTriggerKind>([
  'failed',
  'task_failed',
  'awaiting_decision',
  'task_waiting_input',
  'stalled_session',
  'pipeline_failed',
  'deploy_awaiting_approval',
  'deploy_rolled_back',
  'incident_opened',
  'maintenance_tripped',
]);

/** Human-readable chip label for a pulse trigger kind. */
export function triggerKindLabel(kind: PulseTriggerKind): string {
  switch (kind) {
    case 'review':
      return 'review';
    case 'failed':
      return 'failed';
    case 'awaiting_decision':
      return 'awaiting decision';
    case 'followups':
      return 'followups';
    case 'needs_decomposition':
      return 'decomposition';
    case 'directive_expiring':
      return 'directive expiring';
    case 'board_idle':
      return 'board idle';
    case 'task_completed':
      return 'task done';
    case 'task_failed':
      return 'task failed';
    case 'task_waiting_input':
      return 'waiting input';
    case 'stalled_session':
      return 'stalled';
    case 'pipeline_failed':
      return 'pipeline failed';
    case 'deploy_awaiting_approval':
      return 'deploy approval';
    case 'deploy_rolled_back':
      return 'deploy rolled back';
    case 'incident_opened':
      return 'incident';
    case 'incident_resolved':
      return 'incident resolved';
    case 'maintenance_tripped':
      return 'maintenance';
    case 'exec_checkin':
      return 'exec check-in';
    case 'exec_finished':
      return 'exec finished';
    case 'batch_completed':
      return 'batch settled';
  }
}

/** Whether a pulse warrants amber emphasis in its collapsed indicator. */
export function pulseTone(pulse: BoardPulse): PulseTone {
  const triggers = pulse.triggers ?? [];
  return triggers.some((t) => WARN_TRIGGERS.has(t.kind)) ? 'warn' : 'neutral';
}

/** Autopilot badge label shown inside the expanded pulse card. */
export function autopilotLabel(state: PulseAutopilot): string {
  switch (state) {
    case 'on':
      return 'Autopilot on';
    case 'paused':
      return 'Fleet paused';
    case 'off':
      return 'Autopilot off';
  }
}

function clip(s: string, max: number): string {
  const flat = s.replace(/\s+/g, ' ').trim();
  return flat.length > max ? `${flat.slice(0, max - 1).trimEnd()}…` : flat;
}

function followupNoun(n: number): string {
  return n === 1 ? 'followup' : 'followups';
}

/** Detail line for one trigger inside the expanded pulse card. */
export function formatTriggerDetail(tr: PulseTrigger): string {
  const summary = tr.summary?.trim() ?? '';
  switch (tr.kind) {
    case 'review': {
      let s = tr.issue_sid ? `${tr.issue_sid} → review` : 'review';
      if (tr.unblocked_sids?.length) s += ` (unblocked ${tr.unblocked_sids.join(', ')})`;
      if (tr.followups && tr.followups > 0) s += `; ${tr.followups} ${followupNoun(tr.followups)}`;
      return s;
    }
    case 'failed': {
      let s = tr.issue_sid ? `${tr.issue_sid} → failed` : 'failed';
      if (tr.category) s += ` (${tr.category})`;
      if (tr.followups && tr.followups > 0) s += `; ${tr.followups} ${followupNoun(tr.followups)}`;
      return s;
    }
    case 'awaiting_decision': {
      let s = tr.issue_sid ? `${tr.issue_sid} → awaiting decision` : 'awaiting decision';
      if (summary) s += `: ${summary}`;
      else if (tr.category) s += ` (${tr.category})`;
      if (tr.followups && tr.followups > 0) s += `; ${tr.followups} ${followupNoun(tr.followups)}`;
      return s;
    }
    case 'followups': {
      const count = tr.followups ?? 0;
      const tail = count > 0 ? `${count} ${followupNoun(count)}` : 'followups';
      return tr.issue_sid ? `${tr.issue_sid}: ${tail}` : tail;
    }
    case 'needs_decomposition': {
      const sids = tr.issue_sids?.length ? tr.issue_sids : tr.issue_sid ? [tr.issue_sid] : [];
      return sids.length ? sids.join(', ') : 'needs decomposition';
    }
    case 'directive_expiring':
      return summary || 'directive expiring';
    case 'board_idle':
      return tr.project ? `${tr.project} board idle` : 'board idle';
    case 'stalled_session': {
      const base = tr.issue_sid || 'session';
      return summary ? `${base}: ${summary}` : `${base} stalled`;
    }
    case 'task_completed':
    case 'task_failed':
    case 'task_waiting_input':
    case 'pipeline_failed':
    case 'deploy_awaiting_approval':
    case 'deploy_rolled_back':
    case 'incident_opened':
    case 'incident_resolved':
    case 'maintenance_tripped':
    case 'exec_checkin':
    case 'exec_finished':
    case 'batch_completed':
      return summary || triggerKindLabel(tr.kind);
  }
}

/** Short 1-line summary for the collapsed pulse pill. */
export function pulseHeadline(pulse: BoardPulse): string {
  const triggers = pulse.triggers ?? [];
  if (triggers.length === 0) {
    return `Fleet ${pulse.fleet_up}/${pulse.fleet_total} up`;
  }
  if (triggers.length === 1) {
    return clip(singleTriggerHeadline(triggers[0]), 64);
  }
  const firstKind = triggers[0].kind;
  if (triggers.every((t) => t.kind === firstKind)) {
    return `${triggers.length} ${triggerKindLabel(firstKind)}`;
  }
  return `${clip(singleTriggerHeadline(triggers[0]), 48)} (+${triggers.length - 1} more)`;
}

function singleTriggerHeadline(tr: PulseTrigger): string {
  switch (tr.kind) {
    case 'review':
      return tr.issue_sid ? `${tr.issue_sid} → review` : 'Issue ready for review';
    case 'failed':
      return tr.issue_sid
        ? `${tr.issue_sid} → failed${tr.category ? ` (${tr.category})` : ''}`
        : 'Issue failed';
    case 'awaiting_decision':
      return tr.issue_sid ? `${tr.issue_sid} awaiting decision` : 'Awaiting decision';
    case 'followups':
      return formatTriggerDetail(tr);
    case 'needs_decomposition': {
      const sids = tr.issue_sids?.length ? tr.issue_sids : tr.issue_sid ? [tr.issue_sid] : [];
      return sids.length ? `Needs decomposition: ${sids.slice(0, 2).join(', ')}` : 'Needs decomposition';
    }
    case 'board_idle':
      return tr.project ? `${tr.project} board idle` : 'Board idle';
    case 'exec_finished':
    case 'exec_checkin':
    case 'pipeline_failed':
    case 'deploy_awaiting_approval':
    case 'deploy_rolled_back':
    case 'incident_opened':
    case 'incident_resolved':
    case 'maintenance_tripped':
    case 'batch_completed':
    case 'directive_expiring':
    case 'stalled_session':
    case 'task_completed':
    case 'task_failed':
    case 'task_waiting_input': {
      const detail = formatTriggerDetail(tr);
      const label = triggerKindLabel(tr.kind);
      return detail.toLowerCase().startsWith(label.toLowerCase()) ? detail : `${label}: ${detail}`;
    }
  }
}

/** Single-line board snapshot for the expanded pulse card. */
export function pulseBoardSummary(pulse: BoardPulse): string {
  const readyPart =
    pulse.ready > 0 || pulse.dispatchable > 0
      ? `${pulse.ready} ready (${pulse.dispatchable} dispatchable)`
      : '0 ready';
  const awaitingPart =
    pulse.awaiting_decision > 0 && pulse.awaiting_decision_sids?.length
      ? `${pulse.awaiting_decision} awaiting decision (${pulse.awaiting_decision_sids.join(', ')})`
      : `${pulse.awaiting_decision} awaiting decision`;
  return `${readyPart} · ${pulse.running} running · ${awaitingPart} · ${pulse.review} review`;
}

/**
 * Strips the rendered `[SYRE PULSE ...]` block from a combined SyreNoteItem's text,
 * returning only any accompanying non-pulse fleet-event note lines.
 */
export function pulseExtraNote(text: string): string {
  const trimmed = text.trim();
  if (!trimmed) return '';
  const blocks = trimmed.split(/\r?\n\r?\n+/);
  const kept = blocks.filter((b) => !b.trim().startsWith('[SYRE PULSE'));
  return kept.join('\n\n').trim();
}

/** Concise 1-line preview for a non-pulse Syre note. */
export function syreNoteHeadline(text: string): string {
  const lines = text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  if (!lines.length) return 'Syre note';
  const first = lines[0].replace(/^\[Syre\]\s*/i, '').trim();
  if (/^since your last turn:?$/i.test(first) && lines.length > 1) {
    const bulletCount = lines.filter((l) => l.startsWith('- ')).length;
    if (bulletCount > 1) return `${bulletCount} fleet updates`;
    return clip(lines[1].replace(/^-\s*/, ''), 68);
  }
  return clip(first || 'Syre note', 68);
}
