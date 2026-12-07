import { For, Match, Show, Switch } from 'solid-js';
import { Icon } from '../../shared/Icon';
import { MarkdownView } from '../../shared/MarkdownView';
import { linesLabel } from './review-logic';
import type { ChangeGuide, GuideRef } from './review.models';

export interface GuidePanelProps {
  guide: ChangeGuide | null | undefined;
  /** Generating one now (the request is out). */
  asking: boolean;
  error?: string;
  onGenerate: () => void;
  onRef: (ref: GuideRef) => void;
}

/**
 * The Change Guide: a reviewer agent's ordered walk through the change. Each ref jumps to
 * its file and lines; round 2 and later say they explain what changed since the verdict.
 */
export function GuidePanel(props: GuidePanelProps) {
  return (
    <section class="flex min-h-0 flex-1 flex-col" aria-label="Change Guide" data-testid="review-guide">
      <header class="flex items-center gap-2 border-b border-[var(--sy-hairline)] px-3 py-2">
        <Icon name="list-todo" size={13} class="text-[var(--sy-text-secondary)]" />
        <h3 class="m-0 flex-1 fs-12.5 font-semibold text-[var(--sy-text)]">Change Guide</h3>
        <Show when={props.guide?.since_verdict}>
          <span class="sy-ch-chip" data-testid="guide-since-verdict" title="It explains what changed since the last verdict">
            since the last verdict
          </span>
        </Show>
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          disabled={props.asking || props.guide?.state === 'pending'}
          data-testid="guide-generate"
          onClick={() => props.onGenerate()}
        >
          <Icon name="sparkle" size={11} /> {props.guide ? 'Write again' : 'Generate guide'}
        </button>
      </header>
      <div class="min-h-0 flex-1 overflow-y-auto px-3 py-2.5 fs-12.5">
        <Show when={props.error}>
          {(e) => (
            <p class="m-0 mb-2 text-[var(--sy-red)]" role="alert">
              {e()}
            </p>
          )}
        </Show>
        <Switch
          fallback={
            <p class="m-0 text-[var(--sy-text-muted)]">
              No guide yet. A reviewer agent can walk through the change in the order to read it.
            </p>
          }
        >
          <Match when={props.guide?.state === 'pending'}>
            <p class="m-0 flex items-center gap-2 text-[var(--sy-text-secondary)]" role="status" data-testid="guide-pending">
              <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
              {props.guide?.reviewer_agent ? `${props.guide.reviewer_agent} is writing the guide…` : 'The guide is being written…'}
            </p>
          </Match>
          <Match when={props.guide?.state === 'failed'}>
            <p class="m-0 text-[var(--sy-red)]" role="alert" data-testid="guide-failed">
              The guide could not be written{props.guide?.error ? `: ${props.guide.error}` : '.'}
            </p>
          </Match>
          <Match when={props.guide?.state === 'ready' ? props.guide : undefined}>
            {(g) => (
              <div class="flex flex-col gap-3">
                <Show when={g().summary}>
                  {(s) => (
                    <div class="text-[var(--sy-text-secondary)]">
                      <MarkdownView content={s()} />
                    </div>
                  )}
                </Show>
                <ol class="m-0 flex list-none flex-col gap-3 p-0">
                  <For each={g().sections} keyed={false}>
                    {(sec, i) => (
                      <li class="flex flex-col gap-1" data-testid="guide-section">
                        <div class="font-semibold text-[var(--sy-text)]">
                          <span class="mr-1 text-[var(--sy-text-muted)]">{i + 1}.</span>
                          {sec().title}
                        </div>
                        <Show when={sec().rationale}>
                          <p class="m-0 whitespace-pre-wrap text-[var(--sy-text-secondary)]">{sec().rationale}</p>
                        </Show>
                        <ul class="m-0 flex list-none flex-wrap gap-1 p-0">
                          <For each={sec().refs} keyed={false}>
                            {(ref) => (
                              <li>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-soft max-w-full font-mono-ide fs-11"
                                  data-testid="guide-ref"
                                  title={`${ref().repo}: ${ref().path}, ${linesLabel(ref().start, ref().end)}`}
                                  onClick={() => props.onRef(ref())}
                                >
                                  <span class="truncate">
                                    {ref().path}
                                    {ref().start > 0 ? `:${ref().start}${ref().end > ref().start ? `-${ref().end}` : ''}` : ''}
                                  </span>
                                </button>
                              </li>
                            )}
                          </For>
                        </ul>
                      </li>
                    )}
                  </For>
                </ol>
              </div>
            )}
          </Match>
        </Switch>
      </div>
    </section>
  );
}
