import { Show, createMemo } from 'solid-js';
import { useApp } from '../core/app-context';
import type { WorkItem } from '../core/state/work-logic';
import { ActivitySpinner } from '../shared/ActivitySpinner';
import { SPINNER_LABEL_COLORS } from '../shared/spinner-logic';

export interface ItemSpinnerProps {
  item: Pick<WorkItem, 'id'>;
  size?: number;
  wordless?: boolean;
  class?: string;
}

export function ItemSpinner(props: ItemSpinnerProps) {
  const app = useApp();
  const sp = createMemo(() => app.work.spinnerById()[props.item.id]);
  const color = createMemo(() => SPINNER_LABEL_COLORS[sp()?.state ?? 'done']);

  return (
    <span class={['inline-flex min-w-0 items-center gap-1.5', props.class]}>
      <Show when={sp()}>
        {(s) => (
          <>
            <ActivitySpinner
              state={s().state}
              machines={s().machines}
              coarse={s().coarse}
              tps={s().tps}
              size={props.size ?? 22}
              detail={s().detail ?? null}
            />
            <Show when={!props.wordless}>
              <span class="truncate fs-11.5" style={{ color: color() }} data-testid="activity-word">
                {s().word}
              </span>
            </Show>
          </>
        )}
      </Show>
    </span>
  );
}
