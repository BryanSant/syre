import { Popover as KPopover } from '@kobalte/core/popover';
import { For, Show, createMemo, createSignal } from 'solid-js';
import type { Worker } from '../core/models/syre.models';
import { SHARE_PRESETS, type SharePreset, sharePillLabel, sharePresetName } from './capacity-logic';
import { Tooltip } from './Tooltip';

export { SHARE_PRESETS, sharePillLabel, sharePresetName };
export type { SharePreset };

export interface SharePatch {
  share_pct?: number;
  boost_when_away?: boolean;
  away_share_pct?: number;
  away_after_s?: number;
}

export interface ShareDialProps {
  worker: Worker;
  dropUp?: boolean;
  align?: 'left' | 'right';
  /** Optional custom handler to persist share updates; defaults to PATCH `/api/workers/:id/share`. */
  onPatchShare?: (workerId: string, patch: SharePatch) => Promise<void>;
  class?: string;
}

async function defaultPatchWorkerShare(workerId: string, patch: SharePatch): Promise<void> {
  const res = await fetch(`/api/workers/${encodeURIComponent(workerId)}/share`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(patch),
  });
  if (!res.ok) {
    let msg = `Failed to update share (${res.status})`;
    try {
      const data = (await res.json()) as { error?: string; message?: string };
      if (data.error || data.message) msg = data.error || data.message || msg;
    } catch {
      // keep default message
    }
    throw new Error(msg);
  }
}

/**
 * Clickable Syre Share pill + popover for live availability tuning and
 * "Boost when I'm away".
 */
export function ShareDial(props: ShareDialProps) {
  const [open, setOpen] = createSignal(false);
  const [saving, setSaving] = createSignal(false);
  const [error, setError] = createSignal('');
  const [draftPct, setDraftPct] = createSignal(100);
  const [draftBoost, setDraftBoost] = createSignal(false);
  const [draftAwayPct, setDraftAwayPct] = createSignal(100);
  const [draftAwayAfterS, setDraftAwayAfterS] = createSignal(300);

  const share = createMemo(() => props.worker.share);
  const sharePct = createMemo(() => share()?.share_pct ?? props.worker.policy?.share_pct ?? 100);
  const boostActive = createMemo(() => !!share()?.boost_active);
  const label = createMemo(() => sharePillLabel(share()));

  const pillTooltip = createMemo(() => {
    const s = share();
    if (s?.boost_active) {
      const mins = Math.max(1, Math.round((s.user_idle_s ?? 0) / 60));
      return `Boosted to ${s.effective_share_pct}% (away ${mins}m; normal share ${s.share_pct}%). Click to adjust.`;
    }
    if (s?.boost_when_away) {
      return `Syre Share ${s.share_pct}% · Boosts to ${s.away_share_pct}% after ${Math.round(s.away_after_s / 60)}m idle. Click to adjust.`;
    }
    return `Syre Share ${sharePct()}% of this machine. Click to adjust.`;
  });

  const placement = createMemo(() => {
    const side = props.dropUp ? 'top' : 'bottom';
    const edge = props.align === 'right' ? 'end' : 'start';
    return `${side}-${edge}` as const;
  });

  const handleOpenChange = (next: boolean) => {
    if (next && !open()) {
      const s = share();
      const p = props.worker.policy;
      setDraftPct(s?.share_pct ?? p?.share_pct ?? 100);
      setDraftBoost(s?.boost_when_away ?? p?.boost_when_away ?? false);
      setDraftAwayPct(s?.away_share_pct ?? p?.away_share_pct ?? 100);
      setDraftAwayAfterS(s?.away_after_s ?? p?.away_after_s ?? 300);
      setError('');
    }
    setOpen(next);
  };

  const patch = async (body: SharePatch) => {
    setSaving(true);
    setError('');
    try {
      const fn = props.onPatchShare ?? defaultPatchWorkerShare;
      await fn(props.worker.id, body);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to update share');
    } finally {
      setSaving(false);
    }
  };

  const applyShare = async (pct: number) => {
    setDraftPct(pct);
    await patch({ share_pct: pct });
  };

  const applyBoost = async (on: boolean) => {
    setDraftBoost(on);
    await patch({
      boost_when_away: on,
      away_share_pct: draftAwayPct(),
      away_after_s: draftAwayAfterS(),
    });
  };

  const applyBoostOptions = async (awayPct: number, awayAfterS: number) => {
    setDraftAwayPct(awayPct);
    setDraftAwayAfterS(awayAfterS);
    await patch({
      boost_when_away: true,
      away_share_pct: awayPct,
      away_after_s: awayAfterS,
    });
  };

  return (
    <span class={['relative inline-flex', props.class]}>
      <KPopover open={open()} onOpenChange={handleOpenChange} placement={placement()} gutter={6}>
        <Tooltip text={pillTooltip()}>
          <KPopover.Trigger
            type="button"
            class={[
              'inline-flex items-center gap-1 rounded-full px-2 py-0.5 fs-11 font-medium border transition-colors cursor-pointer',
              {
                'border-[var(--sy-green)] text-[var(--sy-green)] bg-[var(--sy-green-soft)]':
                  boostActive(),
                'border-[var(--sy-hairline)] bg-[var(--sy-surface-2)]': !boostActive(),
                'text-[var(--sy-text-secondary)]': !boostActive() && sharePct() > 0,
                'text-[var(--sy-amber)]': !boostActive() && sharePct() === 0,
              },
            ]}
            data-testid="share-dial-trigger"
            onClick={(ev) => ev.stopPropagation()}
          >
            <span>{label()}</span>
          </KPopover.Trigger>
        </Tooltip>

        <KPopover.Portal>
          <KPopover.Content
            class="z-50 w-[264px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] shadow-lg p-3 flex flex-col gap-2.5 fs-11.5 text-[var(--sy-text)] outline-none"
            data-testid="share-dial-popover"
            aria-label={`Syre Share · ${props.worker.name}`}
            onClick={(ev) => ev.stopPropagation()}
          >
            <div class="flex items-center justify-between">
              <span class="font-semibold text-[var(--sy-text)]">Syre Share · {props.worker.name}</span>
              <span class="font-mono-ide text-[var(--sy-text-secondary)]">{draftPct()}%</span>
            </div>

            <div class="flex flex-wrap gap-1">
              <For each={SHARE_PRESETS}>
                {(p) => (
                  <Tooltip text={p.hint}>
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm !px-2',
                        {
                          'sy-btn-soft !text-[var(--sy-blue)]': draftPct() === p.pct,
                        },
                      ]}
                      data-testid={`share-preset-${p.id}`}
                      disabled={saving()}
                      onClick={() => void applyShare(p.pct)}
                    >
                      {p.label}
                    </button>
                  </Tooltip>
                )}
              </For>
            </div>

            <label class="flex flex-col gap-1">
              <input
                type="range"
                min="0"
                max="100"
                step="5"
                class="w-full accent-[var(--sy-blue)]"
                data-testid="share-slider"
                value={draftPct()}
                disabled={saving()}
                onInput={(e) => setDraftPct(Number(e.currentTarget.value))}
                onChange={(e) => void applyShare(Number(e.currentTarget.value))}
              />
            </label>

            <div class="border-t border-[var(--sy-hairline)] pt-2 flex flex-col gap-1.5">
              <label class="flex items-center justify-between gap-2 cursor-pointer">
                <span class="font-medium">Boost when I&apos;m away</span>
                <input
                  type="checkbox"
                  data-testid="share-boost-toggle"
                  checked={draftBoost()}
                  disabled={saving()}
                  onChange={(e) => void applyBoost(e.currentTarget.checked)}
                />
              </label>
              <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
                Promotes to {draftAwayPct()}% after {Math.round(draftAwayAfterS() / 60)}m idle; holds
                smoothly when you return.
              </p>
              <Show when={draftBoost()}>
                <div class="flex items-center gap-2 pt-0.5">
                  <label class="flex items-center gap-1 fs-10.5 text-[var(--sy-text-secondary)]">
                    Away
                    <select
                      class="sy-field sy-field-sm !py-0.5"
                      data-testid="share-away-pct"
                      value={String(draftAwayPct())}
                      disabled={saving()}
                      onChange={(e) =>
                        void applyBoostOptions(Number(e.currentTarget.value), draftAwayAfterS())
                      }
                    >
                      <option value="75">75%</option>
                      <option value="100">100%</option>
                    </select>
                  </label>
                  <label class="flex items-center gap-1 fs-10.5 text-[var(--sy-text-secondary)]">
                    After
                    <select
                      class="sy-field sy-field-sm !py-0.5"
                      data-testid="share-away-after"
                      value={String(draftAwayAfterS())}
                      disabled={saving()}
                      onChange={(e) =>
                        void applyBoostOptions(draftAwayPct(), Number(e.currentTarget.value))
                      }
                    >
                      <option value="180">3m</option>
                      <option value="300">5m</option>
                      <option value="600">10m</option>
                      <option value="900">15m</option>
                    </select>
                  </label>
                </div>
              </Show>
            </div>

            <Show when={error()}>
              {(msg) => <p class="m-0 fs-10.5 text-[var(--sy-red)]">{msg()}</p>}
            </Show>
          </KPopover.Content>
        </KPopover.Portal>
      </KPopover>
    </span>
  );
}

export default ShareDial;
