import { For, Match, Show, Switch, createMemo, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { PushPrefs } from '../../core/models/syre.models';

type Category = NonNullable<PushPrefs['off']>[number];

const CATEGORIES: readonly { id: Category; label: string }[] = [
  { id: 'waiting', label: 'A session waits for you' },
  { id: 'question', label: 'Questions (P1 at once, others after a while)' },
  { id: 'failed', label: 'A session failed' },
  { id: 'completed', label: 'A session finished' },
];

/** Settings → Devices: Web Push on this device (SYR-Z15J6). */
export function PushSettings() {
  const app = useApp();
  const off = createMemo(() => new Set(app.push.prefs().off ?? []));

  onSettled(() => {
    void app.push.load();
  });

  function isOn(c: Category): boolean {
    return !off().has(c);
  }

  function toggle(c: Category, on: boolean): void {
    const nextOff = new Set(app.push.prefs().off ?? []);
    if (on) nextOff.delete(c);
    else nextOff.add(c);
    void app.push.savePrefs({ ...app.push.prefs(), off: [...nextOff] });
  }

  function setQuiet(on: boolean): void {
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
    const { quiet: _q, ...rest } = app.push.prefs();
    void app.push.savePrefs(
      on ? { ...rest, quiet: { start: '22:00', end: '07:00' }, time_zone: tz } : rest,
    );
  }

  function setQuietTime(which: 'start' | 'end', value: string): void {
    const p = app.push.prefs();
    if (!p.quiet || !value) return;
    void app.push.savePrefs({ ...p, quiet: { ...p.quiet, [which]: value } });
  }

  return (
    <section
      class="mb-4 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] px-3 py-2.5 space-y-2"
      aria-labelledby="push-heading"
      data-testid="push-settings"
    >
      <h3 id="push-heading" class="m-0 fs-12.5 font-semibold text-[var(--sy-text)]">
        Notifications on this device
      </h3>

      <Switch
        fallback={
          <>
            <fieldset class="m-0 p-0 border-0 space-y-1">
              <legend class="text-[var(--sy-text-muted)] mb-1">Notify me when</legend>
              <For each={CATEGORIES}>
                {(c) => (
                  <label class="flex items-center gap-2">
                    <input
                      type="checkbox"
                      checked={isOn(c.id)}
                      onChange={(e) => toggle(c.id, e.currentTarget.checked)}
                      data-testid={`push-cat-${c.id}`}
                    />
                    {c.label}
                  </label>
                )}
              </For>
            </fieldset>

            <div class="flex flex-wrap items-center gap-2">
              <label class="flex items-center gap-2">
                <input
                  type="checkbox"
                  data-testid="push-quiet"
                  checked={!!app.push.prefs().quiet}
                  onChange={(e) => setQuiet(e.currentTarget.checked)}
                />
                Quiet hours
              </label>
              <Show when={app.push.prefs().quiet}>
                {(q) => (
                  <>
                    <input
                      type="time"
                      class="sy-field sy-field-sm"
                      aria-label="Quiet from"
                      data-testid="push-quiet-start"
                      value={q().start}
                      onChange={(e) => setQuietTime('start', e.currentTarget.value)}
                    />
                    <span>to</span>
                    <input
                      type="time"
                      class="sy-field sy-field-sm"
                      aria-label="Quiet until"
                      data-testid="push-quiet-end"
                      value={q().end}
                      onChange={(e) => setQuietTime('end', e.currentTarget.value)}
                    />
                    <span class="text-[var(--sy-text-muted)]">{app.push.prefs().time_zone}</span>
                  </>
                )}
              </Show>
            </div>

            <div class="flex flex-wrap gap-2">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="push-test"
                onClick={() => void app.push.test()}
              >
                Send test notification
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="push-disable"
                disabled={app.push.busy()}
                onClick={() => void app.push.disable()}
              >
                Turn off
              </button>
            </div>

            <Show when={app.push.testResult()}>
              {(res) => (
                <p
                  class="m-0 text-[var(--sy-text-muted)]"
                  role="status"
                  data-testid="push-test-result"
                >
                  {res()}
                </p>
              )}
            </Show>
          </>
        }
      >
        <Match when={!app.push.supported()}>
          <p class="m-0 text-[var(--sy-text-muted)]" data-testid="push-unsupported">
            This browser can&apos;t receive notifications from Syre here. Open Syre as an installed
            app or in Chrome, Edge or Safari.
          </p>
        </Match>
        <Match when={app.push.needsInstall()}>
          <p class="m-0 text-[var(--sy-text-muted)]" data-testid="push-install-first">
            On iPhone and iPad, add Syre to the Home Screen first (Share, then Add to Home Screen),
            open it from there, and turn notifications on.
          </p>
        </Match>
        <Match when={!app.push.subscribed()}>
          <p class="m-0 text-[var(--sy-text-muted)]">
            <Show
              when={app.push.desktopApp}
              fallback={
                <>
                  Get notified when a session waits for you, fails or finishes, and of questions
                  that need you, even with no Syre window open.
                </>
              }
            >
              Get notified when a session waits for you, fails or finishes, and of questions that
              need you, while the Syre app runs.
            </Show>
          </p>
          <button
            type="button"
            class="sy-btn sy-btn-primary sy-btn-sm"
            data-testid="push-enable"
            disabled={app.push.busy()}
            onClick={() => void app.push.enable()}
          >
            Turn on notifications
          </button>
        </Match>
      </Switch>

      <Show when={app.push.error()}>
        {(err) => (
          <p class="m-0 text-[var(--sy-red)]" role="alert" data-testid="push-error">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default PushSettings;
