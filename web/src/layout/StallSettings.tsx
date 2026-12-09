import { For, Match, Show, Switch, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { StallSettings as StallSettingsModel } from '../core/models/syre.models';

/** The ladder's minute thresholds, in the order they apply. */
export const STALL_FIELDS: ReadonlyArray<{
  key: Exclude<keyof StallSettingsModel, 'note_user_sessions'>;
  label: string;
  hint: string;
}> = [
  {
    key: 'quiet_minutes',
    label: 'Quiet before the first note',
    hint: 'No progress this long: Syre sends the session the facts.',
  },
  {
    key: 'interrupt_minutes',
    label: 'Interrupt an inert command after',
    hint: 'Automatic work only, and never a command that still does I/O.',
  },
  {
    key: 'second_note_minutes',
    label: 'Second note after',
    hint: 'Minutes after the first note, still with no progress.',
  },
  {
    key: 'third_note_minutes',
    label: 'Third note after',
    hint: 'Minutes after the second note.',
  },
  {
    key: 'orchestrator_minutes',
    label: 'Wake the Orchestrator after',
    hint: 'Automatic work: minutes after the third note.',
  },
  {
    key: 'end_minutes',
    label: 'End as stalled after',
    hint: 'Automatic work: minutes after the Orchestrator was woken.',
  },
  {
    key: 'max_wait_minutes',
    label: 'Declared waiting per attempt',
    hint: 'Automatic work: the cap on wait_for / waiting_on per attempt.',
  },
];

/**
 * Settings → Stalled sessions (docs/design/stall-handling.md): when Syre notes, interrupts,
 * wakes the Orchestrator about and ends a session that makes no progress.
 */
export function StallSettings() {
  const app = useApp();

  const [draft, setDraft] = createSignal<StallSettingsModel | null>(null);
  const [saving, setSaving] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [error, setError] = createSignal('');

  onSettled(() => {
    let active = true;
    void app.api
      .getSettings()
      .then((s) => {
        if (active && s.stall) setDraft({ ...s.stall });
      })
      .catch((e) => {
        if (active) {
          setError(e instanceof Error ? e.message : 'Could not load the stall settings');
        }
      });
    return () => {
      active = false;
    };
  });

  function setField(key: Exclude<keyof StallSettingsModel, 'note_user_sessions'>, v: string): void {
    setDraft((d) => (d ? { ...d, [key]: Math.round(Number(v)) || 0 } : d));
    setNote('');
  }

  function setNoteUser(on: boolean): void {
    setDraft((d) => (d ? { ...d, note_user_sessions: on } : d));
    setNote('');
  }

  async function save(): Promise<void> {
    const d = draft();
    if (!d) return;
    setSaving(true);
    setError('');
    try {
      const saved = await app.api.updateSettings({ stall: d });
      if (saved.stall) setDraft({ ...saved.stall });
      setNote('Saved');
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save the stall settings');
    } finally {
      setSaving(false);
    }
  }

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-stall"
      aria-labelledby="sy-stall-title"
    >
      <div
        id="sy-stall-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Stalled sessions
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        A session that shows no progress gets notes with the facts. Automatic work also gets an
        interrupt of an inert command, one Orchestrator wake, and then ends as stalled. Sessions
        that declare a wait are left alone until its deadline.
      </p>

      <Switch>
        <Match when={draft()}>
          {(d) => (
            <>
              <div class="grid grid-cols-[1fr_auto] items-center gap-x-2 gap-y-1.5">
                <For each={STALL_FIELDS}>
                  {(f) => (
                    <>
                      <label
                        for={`sy-stall-${f.key}`}
                        class="text-[var(--sy-text)]"
                        title={f.hint}
                      >
                        {f.label}
                      </label>
                      <span class="flex items-center gap-1.5">
                        <input
                          id={`sy-stall-${f.key}`}
                          type="number"
                          min="1"
                          class="sy-field sy-field-sm w-20 font-mono-ide"
                          data-testid={`stall-${f.key}`}
                          value={d()[f.key]}
                          onInput={(e) => setField(f.key, e.currentTarget.value)}
                        />
                        <span class="fs-10.5 text-[var(--sy-text-muted)]">min</span>
                      </span>
                    </>
                  )}
                </For>
              </div>

              <label class="flex items-center gap-2 text-[var(--sy-text)]">
                <input
                  type="checkbox"
                  data-testid="stall-note-user"
                  checked={d().note_user_sessions}
                  onChange={(e) => setNoteUser(e.currentTarget.checked)}
                />
                Also send notes to the sessions I drive myself
              </label>

              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="stall-save"
                  disabled={saving()}
                  onClick={() => void save()}
                >
                  Save
                </button>
                <Show when={note()}>
                  {(msg) => (
                    <span class="fs-11 text-[var(--sy-green)]" role="status">
                      {msg()}
                    </span>
                  )}
                </Show>
              </div>
            </>
          )}
        </Match>
        <Match when={!error()}>
          <p class="m-0 text-[var(--sy-text-muted)]">Loading…</p>
        </Match>
      </Switch>

      <Show when={error()}>
        {(err) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default StallSettings;
