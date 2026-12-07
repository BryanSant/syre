/**
 * Pure machine switch logic: when a chat may move, what a machine offers it (a checkout of
 * its repos, headroom), and what the transcript's divider says.
 */
import type { ChatStatus, MachineSwitch } from '../../../core/models/agent-chat.models';
import type { Repo, Worker } from '../../../core/models/syre.models';

/** A chat moves only between turns. */
export function switchable(status: ChatStatus | undefined): boolean {
  switch (status) {
    case 'ready':
    case 'idle':
    case 'done':
    case 'failed':
    case 'cancelled':
    case 'dormant':
      return true;
    case 'starting':
    case 'working':
    case 'awaiting_decision':
    case 'suspended':
    case 'released':
    case undefined:
      return false;
  }
}

/** Why a chat cannot move now ('' when it can). */
export function notSwitchableWhy(status: ChatStatus | undefined): string {
  switch (status) {
    case 'starting':
    case 'working':
    case 'awaiting_decision':
      return 'Switch machines once the turn ends';
    case 'suspended':
      return 'Resume or stop the chat first';
    case 'released':
      return 'The chat was released to another client';
    case undefined:
      return 'The chat is not loaded';
    default:
      return '';
  }
}

/** A remote URL in one form: no scheme, user, `.git` or trailing slash, ssh's ':' as '/'. */
export function normalizeRemote(url: string): string {
  return url
    .trim()
    .toLowerCase()
    .replace(/^[a-z+]+:\/\//, '')
    .replace(/^[^@/]+@/, '')
    .replace(/^([^/:]+):(?!\d)/, '$1/')
    .replace(/\.git$/, '')
    .replace(/\/+$/, '');
}

/** Whether the machine has a checkout of every repo (by remote); null when the chat has none. */
export type Locality = 'local' | 'partial' | 'clone' | null;

export function checkoutLocality(w: Pick<Worker, 'facts'>, repos: readonly Pick<Repo, 'remote_url'>[]): Locality {
  const wanted = repos.map((r) => normalizeRemote(r.remote_url ?? '')).filter(Boolean);
  if (wanted.length === 0) return null;
  const have = new Set((w.facts?.checkouts ?? []).map((c) => normalizeRemote(c.remote_url)));
  const n = wanted.filter((u) => have.has(u)).length;
  if (n === wanted.length) return 'local';
  return n > 0 ? 'partial' : 'clone';
}

export function localityLabel(l: Locality): string {
  switch (l) {
    case 'local':
      return 'has a checkout';
    case 'partial':
      return 'has some checkouts';
    case 'clone':
      return 'clones from the remote';
    case null:
      return '';
  }
}

/** "12.4 GB RAM free · 6 cores free · accepting". */
export function headroomLabel(w: Pick<Worker, 'headroom' | 'admission'>): string {
  const parts: string[] = [];
  const h = w.headroom;
  if (h) {
    parts.push(`${(h.avail_ram_mb / 1024).toFixed(1)} GB RAM free`);
    if (typeof h.cpu === 'number') parts.push(`${h.cpu.toFixed(1)} cores free`);
  }
  const state = w.admission?.state;
  if (state) parts.push(String(state).replace(/_/g, ' '));
  return parts.join(' · ');
}

/** "Moved from desk to mini — session came along", or the replay's turns. */
export function switchHeadline(s: MachineSwitch): { title: string; how: string } {
  const title = `Moved from ${s.from_name || s.from} to ${s.to_name || s.to}`;
  let how: string;
  switch (s.session) {
    case 'native':
      how = 'session came along';
      break;
    case 'replay': {
      const turns = s.replay_turns ?? 0;
      const left = s.replay_omitted ? ` (${s.replay_omitted} older left out)` : '';
      how = `new session, ${turns} ${turns === 1 ? 'turn' : 'turns'} replayed${left}`;
      break;
    }
    case 'none':
      how = 'no conversation to carry';
      break;
  }
  return { title, how };
}
