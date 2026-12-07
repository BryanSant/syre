import { createSignal, type Accessor } from 'solid-js';

const KEY = 'syre.changes.split';

function load(): boolean {
  try {
    return localStorage.getItem(KEY) === '1';
  } catch {
    return false;
  }
}

/** The person's side-by-side choice for the changes drawer, kept in this browser. */
export function splitPreference(): { on: Accessor<boolean>; toggle: () => void } {
  const [on, setOn] = createSignal(load());
  return {
    on,
    toggle: () => {
      const next = !on();
      setOn(next);
      try {
        localStorage.setItem(KEY, next ? '1' : '0');
      } catch {
        // storage unavailable: the choice lasts for this page
      }
    },
  };
}
