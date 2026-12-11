import { For, Match, Show, Switch, createSignal } from 'solid-js';
import type { QuestionPermission } from '../../../core/models/question.models';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Collapse } from '../../../shared/motion/Collapse';
import { Tooltip } from '../../../shared/Tooltip';

interface PermissionDetailProps {
  permission: QuestionPermission;
}

/**
 * What a permission prompt would let the agent do: the command (and where), the files or
 * the URL, the agent's own note, and the raw request on demand.
 */
export function PermissionDetail(props: PermissionDetailProps) {
  const [rawOpen, setRawOpen] = createSignal(false);

  return (
    <div class="flex flex-col gap-2 min-w-0" data-testid="permission-detail">
      <Show when={props.permission.summary || props.permission.note}>
        <div class="flex flex-wrap items-center gap-2 fs-12.5 text-[var(--sy-text-secondary)]">
          <Show when={props.permission.summary}>
            {(summary) => (
              <span class="min-w-0 [overflow-wrap:anywhere]" data-testid="permission-summary">
                {summary()}
              </span>
            )}
          </Show>
          <Show when={props.permission.note}>
            {(note) => (
              <span class="sy-q-pill" data-tone="amber" data-testid="permission-note">
                {note()}
              </span>
            )}
          </Show>
        </div>
      </Show>

      <Switch>
        <Match when={props.permission.command}>
          {(cmd) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 py-2 font-mono-ide fs-12 leading-relaxed text-[var(--sy-text-code)] select-text"
              data-testid="permission-command"
            >
              <span class="select-none text-[var(--sy-text-muted)]">$ </span>
              <span class="whitespace-pre-wrap break-all">{cmd()}</span>
              <Show when={props.permission.cwd}>
                {(cwd) => (
                  <Tooltip text={cwd()}>
                    <div
                      class="mt-1 fs-10.5 text-[var(--sy-text-muted)] truncate"
                      data-testid="permission-cwd"
                    >
                      {cwd()}
                    </div>
                  </Tooltip>
                )}
              </Show>
            </div>
          )}
        </Match>
        <Match when={props.permission.paths?.length ? props.permission.paths : undefined}>
          {(paths) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text-code)] select-text"
              data-testid="permission-paths"
            >
              <For each={paths()}>{(path) => <div class="break-all">{path}</div>}</For>
            </div>
          )}
        </Match>
        <Match when={props.permission.url}>
          {(url) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text-code)] break-all select-text"
              data-testid="permission-url"
            >
              {url()}
            </div>
          )}
        </Match>
      </Switch>

      <Show when={props.permission.raw}>
        {(raw) => (
          <div>
            <DisclosureButton
              class="sy-q-quiet"
              expanded={rawOpen()}
              data-testid="permission-toggle-raw"
              onClick={() => setRawOpen((v) => !v)}
            >
              The raw request
            </DisclosureButton>
            <Collapse when={rawOpen()}>
              <pre
                class="m-0 mt-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-2 font-mono-ide fs-11 text-[var(--sy-text-muted)] overflow-x-auto whitespace-pre-wrap break-all"
                data-testid="permission-raw"
              >
                {raw()}
              </pre>
            </Collapse>
          </div>
        )}
      </Show>
    </div>
  );
}
