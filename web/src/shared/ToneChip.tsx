import type { Tone } from './tone';
import './ToneChip.css';

/** A small status chip; its tone shows in color and its words carry the meaning. */
export function ToneChip(props: { tone: Tone; children: string; testId?: string; title?: string; class?: string }) {
  return (
    <span
      class={['sy-tone-chip font-semibold', props.class]}
      data-tone={props.tone}
      data-testid={props.testId}
      title={props.title}
    >
      {props.children}
    </span>
  );
}
