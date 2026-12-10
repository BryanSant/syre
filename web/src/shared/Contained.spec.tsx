import { render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../core/app-context';
import { Contained, RETRY_DELAYS_MS, SETTLED_MS } from './Contained';

let app: AppContainer;
let report: ReturnType<typeof vi.fn<(part: string, err: unknown) => void>>;

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(console, 'error').mockImplementation(() => undefined);
  app = createAppContainer({ hostWindow: null });
  report = vi.fn<(part: string, err: unknown) => void>();
  app.clientErrors.report = report;
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function mount(ui: () => JSX.Element) {
  return render(() => <AppContext value={app}>{ui()}</AppContext>);
}

/** Lets the boundary's next retry run. */
function wait(ms: number) {
  vi.advanceTimersByTime(ms);
  flush();
}

describe('Contained', () => {
  it('draws a part again by itself, without a notice, when it fails once', () => {
    let broken = true;
    function Fragile() {
      if (broken) throw new Error('bad item');
      return <p>fine now</p>;
    }
    const { unmount } = mount(() => (
      <>
        <Contained name="This message" inline>
          <Fragile />
        </Contained>
        <p>sibling</p>
      </>
    ));
    expect(screen.queryByTestId('contained-error')).toBeNull();
    expect(screen.getByTestId('contained-retrying')).not.toBeVisible();
    expect(screen.getByText('sibling')).toBeInTheDocument();

    broken = false;
    wait(RETRY_DELAYS_MS[0]);
    expect(screen.getByText('fine now')).toBeInTheDocument();
    expect(screen.queryByTestId('contained-retrying')).toBeNull();
    unmount();
  });

  it('shows the notice when the part still fails, keeps trying, then waits for Retry', () => {
    let renders = 0;
    let broken = true;
    function Fragile() {
      renders++;
      if (broken) throw new Error('bad item');
      return <p>fine now</p>;
    }
    const { unmount } = mount(() => (
      <Contained name="This message" inline>
        <Fragile />
      </Contained>
    ));
    wait(RETRY_DELAYS_MS[0]);
    expect(screen.getByTestId('contained-error')).toHaveTextContent("This message hit an error and can't be shown.");
    for (const d of RETRY_DELAYS_MS.slice(1)) wait(d);
    expect(renders).toBe(1 + RETRY_DELAYS_MS.length);

    // No more tries by itself.
    wait(10 * 60_000);
    expect(renders).toBe(1 + RETRY_DELAYS_MS.length);
    expect(screen.getByTestId('contained-error')).toBeInTheDocument();

    broken = false;
    screen.getByRole('button', { name: 'Retry' }).click();
    flush();
    expect(screen.getByText('fine now')).toBeInTheDocument();
    expect(screen.queryByTestId('contained-error')).toBeNull();
    unmount();
  });

  it('starts over for a part that drew for a while before it failed again', () => {
    let broken = true;
    function Fragile() {
      if (broken) throw new Error('bad item');
      return <p>fine now</p>;
    }
    const { unmount } = mount(() => (
      <Contained name="This message" inline>
        <Fragile />
      </Contained>
    ));
    wait(RETRY_DELAYS_MS[0]);
    expect(screen.getByTestId('contained-error')).toBeInTheDocument();

    // It stays broken until Retry, long after it would have settled: the next failure
    // is the first of a new run, so it is quiet again.
    wait(RETRY_DELAYS_MS[1]);
    wait(RETRY_DELAYS_MS[2]);
    wait(SETTLED_MS + 1);
    screen.getByRole('button', { name: 'Retry' }).click();
    flush();
    expect(screen.queryByTestId('contained-error')).toBeNull();
    expect(screen.getByTestId('contained-retrying')).toBeInTheDocument();
    broken = false;
    wait(RETRY_DELAYS_MS[0]);
    expect(screen.getByText('fine now')).toBeInTheDocument();
    unmount();
  });

  it('reports the failure to the hub with the part it names', () => {
    function Fragile(): never {
      throw new RangeError('Invalid array length');
    }
    const { unmount } = mount(() => (
      <Contained name="These meters" inline>
        <Fragile />
      </Contained>
    ));
    expect(report).toHaveBeenCalledWith('These meters', expect.any(RangeError));
    unmount();
  });

  it('says what failed in plain words and keeps the error text behind Details', () => {
    function Fragile(): never {
      throw new RangeError('Invalid array length');
    }
    const { unmount } = mount(() => (
      <Contained name="The Work view">
        <Fragile />
      </Contained>
    ));
    wait(RETRY_DELAYS_MS[0]);
    const details = screen.getByTestId('contained-error-details') as HTMLDetailsElement;
    expect(details.open).toBe(false);
    expect(details).toHaveTextContent('Invalid array length');
    expect(details.querySelector('summary')).toHaveTextContent('Details');
    unmount();
  });

  it('gives no error text in a one-line notice, and is a list item where its parent is a list', () => {
    function Fragile(): never {
      throw new Error('bad row');
    }
    const { unmount } = mount(() => (
      <ul>
        <Contained name="This item" inline as="li">
          <Fragile />
        </Contained>
        <li>next row</li>
      </ul>
    ));
    expect(screen.getByTestId('contained-retrying').parentElement?.tagName).toBe('LI');
    wait(RETRY_DELAYS_MS[0]);
    const notice = screen.getByTestId('contained-error');
    expect(notice.parentElement?.tagName).toBe('LI');
    expect(notice).not.toHaveTextContent('bad row');
    expect(screen.getByText('next row')).toBeInTheDocument();
    unmount();
  });

  it('stops its retry when it leaves the page', () => {
    let renders = 0;
    function Fragile(): never {
      renders++;
      throw new Error('bad item');
    }
    const { unmount } = mount(() => (
      <Contained name="This message" inline>
        <Fragile />
      </Contained>
    ));
    unmount();
    wait(60_000);
    expect(renders).toBe(1);
  });
});
