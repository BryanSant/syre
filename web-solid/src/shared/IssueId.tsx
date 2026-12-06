import { createMemo } from 'solid-js';
import { type LabeledIssue, issueInternalNote, issueLabel } from '../core/models/issue-label';

export interface IssueIdProps {
  issue?: LabeledIssue | null;
  label?: string | null;
  note?: string | null;
  class?: string;
}

/**
 * Renders an issue's canonical `ID-slug` (e.g. `I7QK3M-auth-retry` or `PLAT-1043-auth-retry`)
 * inside a non-wrapping `<span>` so it never breaks across lines anywhere in the UI.
 */
export function IssueId(props: IssueIdProps) {
  const resolvedLabel = createMemo(() => {
    if (props.label) return props.label;
    return issueLabel(props.issue);
  });

  const resolvedNote = createMemo(() => {
    if (props.note) return props.note;
    return issueInternalNote(props.issue);
  });

  return (
    <span class={['inline-flex items-center shrink-0', props.class]}>
      <span
        class="sy-issue-id font-mono-ide whitespace-nowrap shrink-0"
        title={resolvedNote() || undefined}
      >
        {resolvedLabel()}
      </span>
    </span>
  );
}

export default IssueId;
