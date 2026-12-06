import { Show, createContext, createMemo, useContext } from 'solid-js';
import { Tooltip } from './Tooltip';

export interface PersonDirectoryEntry {
  login?: string;
  display_name?: string;
}

/**
 * Optional people directory context (`login -> { display_name }`).
 * Uses `null` default so `PersonBadge` works standalone even without a provider.
 */
export const PeopleContext = createContext<(() => Record<string, PersonDirectoryEntry>) | null>(null);

/** What a person shows as, and the tooltip (the login, only when it differs). */
export function personLabel(
  login: string,
  display: string | undefined,
): { text: string; tip: string } {
  const name = (display ?? '').trim();
  if (!name || name === login) return { text: login, tip: '' };
  return { text: name, tip: login };
}

export interface PersonBadgeProps {
  login: string;
  /** Explicit display name override; takes precedence over `peopleByLogin` / `PeopleContext`. */
  displayName?: string;
  /** Optional lookup map when not using `PeopleContext`. */
  peopleByLogin?: Record<string, PersonDirectoryEntry>;
  class?: string;
}

/**
 * A person, by display name ("Bryan Sant"), with the login ("bsant") on hover.
 * No tooltip when there is nothing more to say.
 */
export function PersonBadge(props: PersonBadgeProps) {
  const peopleFromCtx = useContext(PeopleContext);

  const label = createMemo(() => {
    const login = props.login || '';
    const display =
      props.displayName ??
      props.peopleByLogin?.[login]?.display_name ??
      peopleFromCtx?.()?.[login]?.display_name;
    return personLabel(login, display);
  });

  return (
    <Show
      when={label().tip}
      fallback={
        <span data-testid="person" data-login={props.login} class={props.class}>
          {label().text}
        </span>
      }
    >
      {(tip) => (
        <Tooltip text={tip()}>
          <span data-testid="person" data-login={props.login} class={props.class}>
            {label().text}
          </span>
        </Tooltip>
      )}
    </Show>
  );
}

export default PersonBadge;
