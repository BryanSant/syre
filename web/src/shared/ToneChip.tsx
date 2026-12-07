import type { DeployTone } from '../features/deploy/deploy.models';
import './ToneChip.css';

/** How a state reads at a glance: ended well, ended badly, waits for a person, under way, or muted. */
export type Tone = DeployTone;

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
