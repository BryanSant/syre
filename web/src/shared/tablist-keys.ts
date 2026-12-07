import { radioKeyTarget } from './SegmentedRadio';

/**
 * Keyboard for a horizontal WAI-ARIA tab list (put it on the `role="tablist"` element, and
 * give only the selected tab `tabindex="0"`): ArrowLeft/ArrowRight move to the previous or
 * next tab, wrapping, Home and End to the first and last, and the tab moved to is selected
 * (it is clicked, so its own handler runs) and focused.
 */
export function onTabListKeyDown(ev: KeyboardEvent & { currentTarget: HTMLElement }): void {
  if (ev.key === 'ArrowUp' || ev.key === 'ArrowDown') return;
  const tabs = [...ev.currentTarget.querySelectorAll<HTMLElement>('[role="tab"]')].filter(
    (t) => !(t as HTMLButtonElement).disabled,
  );
  const from = tabs.indexOf(ev.target as HTMLElement);
  if (from < 0) return;
  const next = radioKeyTarget(ev.key, from, tabs.length);
  if (next === null) return;
  ev.preventDefault();
  const tab = tabs[next];
  tab.focus();
  if (tab.getAttribute('aria-selected') !== 'true') tab.click();
}
