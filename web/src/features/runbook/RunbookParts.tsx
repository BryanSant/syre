import { For, Show, createMemo, createSignal } from 'solid-js';
import type { DeployTone } from '../deploy/deploy.models';
import {
  type FileChange,
  type Proof,
  type StepReport,
  diffStat,
  imageLabel,
  parseUnifiedDiff,
  planLineKind,
  proofStateLabel,
  proofTone,
  stepGlyph,
  stepOutcomeLabel,
  stepTone,
} from './runbook.models';
import { ToneChip } from '../../shared/ToneChip';
import './runbook.css';

export { ToneChip };

/**
 * One machine's (or guest pass's) steps as chips: the outcome's glyph and words, the note on
 * hover and in the accessible name, and the output's tail behind a click.
 */
export function StepChips(props: { steps: readonly StepReport[]; label: string; testId?: string }) {
  const [open, setOpen] = createSignal<number | null>(null);
  const opened = createMemo(() => props.steps.find((s) => s.index === open()));
  return (
    <div class="flex flex-col gap-1 min-w-0">
      <ul class="m-0 p-0 list-none flex flex-wrap gap-1" aria-label={props.label} data-testid={props.testId}>
        <For each={props.steps} keyed={(s) => s.index} fallback={<li class="fs-11.5 text-[var(--sy-text-muted)]">No steps reported yet.</li>}>
          {(s) => {
            const tip = createMemo(() => [stepOutcomeLabel(s().outcome), s().note].filter(Boolean).join(': '));
            const expandable = createMemo(() => !!(s().tail || s().plan));
            return (
              <li class="min-w-0 max-w-full" data-step={s().name} data-outcome={s().outcome}>
                <Show
                  when={expandable()}
                  fallback={
                    <span class="sy-tone-chip" data-tone={stepTone(s().outcome)} title={tip()}>
                      <span aria-hidden="true">{stepGlyph(s().outcome)}</span>
                      <span class="sy-tone-chip-name">{s().name}</span>
                      <span class="sy-sr-only">: {tip()}</span>
                      <span aria-hidden="true">{stepOutcomeLabel(s().outcome)}</span>
                    </span>
                  }
                >
                  <button
                    type="button"
                    class="sy-tone-chip"
                    data-tone={stepTone(s().outcome)}
                    title={tip()}
                    aria-expanded={open() === s().index ? 'true' : 'false'}
                    aria-label={`${s().name}: ${tip()}. Show its output`}
                    onClick={() => setOpen((cur) => (cur === s().index ? null : s().index))}
                  >
                    <span aria-hidden="true">{stepGlyph(s().outcome)}</span>
                    <span class="sy-tone-chip-name">{s().name}</span>
                    <span aria-hidden="true">{stepOutcomeLabel(s().outcome)}</span>
                  </button>
                </Show>
              </li>
            );
          }}
        </For>
      </ul>
      <Show when={opened()}>
        {(s) => (
          <div class="flex flex-col gap-1" data-testid="runbook-step-output">
            <Show when={s().note}>
              {(note) => <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]">{note()}</p>}
            </Show>
            <Show when={s().plan}>{(plan) => <PlanBlock plan={plan()} label={`Plan of ${s().name}`} />}</Show>
            <Show when={s().tail}>
              {(tail) => (
                <pre class="sy-rb-code font-mono-ide" aria-label={`Output of ${s().name}`}>
                  <span>{tail()}</span>
                </pre>
              )}
            </Show>
          </div>
        )}
      </Show>
    </div>
  );
}

/** A tofu plan: lines that create, change or destroy infrastructure in their colors (and signs). */
export function PlanBlock(props: { plan: string; label: string }) {
  const lines = createMemo(() => props.plan.replace(/\r\n/g, '\n').split('\n').map((text) => ({ text, kind: planLineKind(text) })));
  return (
    <pre class="sy-rb-code font-mono-ide" aria-label={props.label} data-testid="runbook-plan">
      <For each={lines()} keyed={false}>
        {(l) => <span data-line={l().kind}>{l().text || ' '}</span>}
      </For>
    </pre>
  );
}

/** A unified diff in color, with + and - kept for anyone who does not see the colors. */
export function DiffBlock(props: { diff: string; label: string }) {
  const lines = createMemo(() => parseUnifiedDiff(props.diff));
  return (
    <pre class="sy-rb-code font-mono-ide" aria-label={props.label} data-testid="runbook-diff">
      <For each={lines()} keyed={false}>
        {(l) => <span data-line={l().kind}>{l().text || ' '}</span>}
      </For>
    </pre>
  );
}

const CHANGE_WORDS: Record<FileChange['change'], string> = {
  added: 'new',
  changed: 'changed',
  removed: 'removed',
  unchanged: 'unchanged',
};

/** One file of the runbook on its approval card: whole on a first apply, else its diff. */
export function FileChangeView(props: { file: FileChange; firstApply: boolean }) {
  const stat = createMemo(() => (props.file.diff ? diffStat(parseUnifiedDiff(props.file.diff)) : null));
  const tone = createMemo<DeployTone>(() => {
    switch (props.file.change) {
      case 'added':
        return 'ok';
      case 'changed':
        return 'waiting';
      case 'removed':
        return 'bad';
      case 'unchanged':
        return 'muted';
    }
  });
  return (
    <details
      class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] min-w-0"
      open={props.file.change !== 'unchanged'}
      data-testid="runbook-file"
      data-path={props.file.path}
      data-change={props.file.change}
    >
      <summary class="cursor-pointer flex flex-wrap items-center gap-2 px-3 py-2 fs-12">
        <span class="font-mono-ide text-[var(--sy-text)] break-all">{props.file.path}</span>
        <ToneChip tone={tone()}>{props.firstApply ? 'whole file' : CHANGE_WORDS[props.file.change]}</ToneChip>
        <Show when={props.file.privileged}>
          <ToneChip tone="bad" testId="runbook-file-privileged" title="A privileged step runs this script as root">
            runs as root
          </ToneChip>
        </Show>
        <Show when={stat()}>
          {(s) => (
            <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
              <span class="text-[var(--sy-green)]">+{s().added}</span>{' '}
              <span class="text-[var(--sy-red)]">-{s().removed}</span>
            </span>
          )}
        </Show>
      </summary>
      <div class="px-3 pb-3">
        <Show
          when={props.file.diff}
          fallback={
            <Show
              when={props.file.content !== undefined && props.file.change !== 'unchanged'}
              fallback={<p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">The same as the version last applied.</p>}
            >
              <pre class="sy-rb-code font-mono-ide" aria-label={`Content of ${props.file.path}`} data-testid="runbook-content">
                <span>{props.file.content || '(empty)'}</span>
              </pre>
            </Show>
          }
        >
          {(diff) => <DiffBlock diff={diff()} label={`Changes to ${props.file.path}`} />}
        </Show>
      </div>
    </details>
  );
}

/** A proof's one line: the guest's OS, its state in words, and why when it was not a pass. */
export function ProofLine(props: { proof: Proof }) {
  return (
    <div
      class="flex flex-wrap items-center gap-x-2 gap-y-0.5 fs-12 min-w-0"
      data-testid="runbook-proof"
      data-proof={props.proof.sid}
      data-state={props.proof.state}
    >
      <span class="text-[var(--sy-text)]">{imageLabel(props.proof.image)}</span>
      <Show when={props.proof.arch}>{(a) => <span class="text-[var(--sy-text-muted)]">{a()}</span>}</Show>
      <ToneChip tone={proofTone(props.proof.state)} testId="runbook-proof-state">
        {proofStateLabel(props.proof.state)}
      </ToneChip>
      <Show when={props.proof.backend}>{(b) => <span class="text-[var(--sy-text-muted)]">on {b()}</span>}</Show>
      <Show when={props.proof.error}>
        {(err) => <span class="basis-full fs-11.5 text-[var(--sy-text-secondary)] break-words">{err()}</span>}
      </Show>
    </div>
  );
}
