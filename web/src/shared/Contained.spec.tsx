import { render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import { Contained } from './Contained';

afterEach(() => vi.restoreAllMocks());

describe('Contained', () => {
  it('blanks only the part that failed, and Retry renders it again', () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const app = createAppContainer({ hostWindow: null });
    let broken = true;
    function Fragile() {
      if (broken) throw new Error('bad item');
      return <p>fine now</p>;
    }
    const { unmount } = render(() => (
      <AppContext value={app}>
        <Contained name="This message" inline>
          <Fragile />
        </Contained>
        <p>sibling</p>
      </AppContext>
    ));
    expect(screen.getByTestId('contained-error')).toHaveTextContent("This message hit an error and can't be shown.");
    expect(screen.getByText('sibling')).toBeInTheDocument();

    broken = false;
    screen.getByRole('button', { name: 'Retry' }).click();
    flush();
    expect(screen.getByText('fine now')).toBeInTheDocument();
    expect(screen.queryByTestId('contained-error')).toBeNull();
    unmount();
  });

  it('says what failed in plain words and keeps the error text behind Details', () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const app = createAppContainer({ hostWindow: null });
    function Fragile(): never {
      throw new RangeError('Invalid array length');
    }
    const { unmount } = render(() => (
      <AppContext value={app}>
        <Contained name="The Work view">
          <Fragile />
        </Contained>
      </AppContext>
    ));
    const details = screen.getByTestId('contained-error-details') as HTMLDetailsElement;
    expect(details.open).toBe(false);
    expect(details).toHaveTextContent('Invalid array length');
    expect(details.querySelector('summary')).toHaveTextContent('Details');
    unmount();
  });

  it('gives no error text in a one-line notice, and is a list item where its parent is a list', () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const app = createAppContainer({ hostWindow: null });
    function Fragile(): never {
      throw new Error('bad row');
    }
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ul>
          <Contained name="This item" inline as="li">
            <Fragile />
          </Contained>
          <li>next row</li>
        </ul>
      </AppContext>
    ));
    const notice = screen.getByTestId('contained-error');
    expect(notice.parentElement?.tagName).toBe('LI');
    expect(notice).not.toHaveTextContent('bad row');
    expect(screen.getByText('next row')).toBeInTheDocument();
    unmount();
  });
});
