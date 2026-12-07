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
});
