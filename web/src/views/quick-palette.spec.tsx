import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import { QuickPalette } from './QuickPalette';

describe('QuickPalette', () => {
  const original = Element.prototype.scrollIntoView;
  afterEach(() => {
    Element.prototype.scrollIntoView = original;
  });

  it('scrolls the option the keyboard moves to into view', async () => {
    const app = createAppContainer({ hostWindow: null });
    const scrolled: Element[] = [];
    Element.prototype.scrollIntoView = vi.fn(function (this: Element) {
      scrolled.push(this);
    });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuickPalette onClose={() => {}} />
      </AppContext>
    ));
    const input = await screen.findByRole('combobox');
    fireEvent.keyDown(input, { key: 'End' });
    const options = screen.getAllByRole('option');
    expect(scrolled.at(-1)).toBe(options[options.length - 1]);
    flush();
    fireEvent.keyDown(input, { key: 'ArrowDown' });
    expect(scrolled.at(-1)).toBe(options[0]);
    unmount();
    app.dispose();
  });
});
