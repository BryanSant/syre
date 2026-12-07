import { afterEach, describe, expect, it } from 'vitest';
import { onTabListKeyDown } from './tablist-keys';

function tablist(selected: number, count = 3): { list: HTMLElement; tabs: HTMLButtonElement[]; clicks: number[] } {
  const list = document.createElement('div');
  list.setAttribute('role', 'tablist');
  const clicks: number[] = [];
  const tabs = Array.from({ length: count }, (_, i) => {
    const tab = document.createElement('button');
    tab.setAttribute('role', 'tab');
    tab.setAttribute('aria-selected', i === selected ? 'true' : 'false');
    tab.tabIndex = i === selected ? 0 : -1;
    tab.addEventListener('click', () => clicks.push(i));
    list.append(tab);
    return tab;
  });
  list.addEventListener('keydown', (ev) =>
    onTabListKeyDown(ev as KeyboardEvent & { currentTarget: HTMLElement }),
  );
  document.body.append(list);
  return { list, tabs, clicks };
}

function press(el: HTMLElement, key: string): KeyboardEvent {
  const ev = new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true });
  el.dispatchEvent(ev);
  return ev;
}

describe('onTabListKeyDown', () => {
  afterEach(() => {
    document.body.replaceChildren();
  });

  it('moves to and selects the next and previous tab, wrapping', () => {
    const { tabs, clicks } = tablist(0);
    tabs[0].focus();
    expect(press(tabs[0], 'ArrowRight').defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(tabs[1]);
    press(tabs[0], 'ArrowLeft');
    expect(document.activeElement).toBe(tabs[2]);
    expect(clicks).toEqual([1, 2]);
  });

  it('jumps with Home and End and leaves other keys alone', () => {
    const { tabs, clicks } = tablist(1);
    press(tabs[1], 'End');
    expect(document.activeElement).toBe(tabs[2]);
    press(tabs[2], 'Home');
    expect(document.activeElement).toBe(tabs[0]);
    expect(press(tabs[0], 'ArrowDown').defaultPrevented).toBe(false);
    expect(press(tabs[0], 'a').defaultPrevented).toBe(false);
    expect(clicks).toEqual([2, 0]);
  });
});
