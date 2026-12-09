import { render, screen } from '@solidjs/testing-library';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../../core/app-context';
import { ErrorCard } from './ErrorCard';

describe('ErrorCard', () => {
  afterEach(() => vi.useRealTimers());

  it('counts down to a usage limit reset as time passes (F12)', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-09T10:00:00Z'));
    const app = createAppContainer({ hostWindow: null });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ErrorCard error={{ kind: 'usage_limit', message: 'limit', resets_at: '2026-12-09T10:30:00Z' }} />
      </AppContext>
    ));
    expect(screen.getByTestId('error-reset').textContent).toContain('in 30m');
    await vi.advanceTimersByTimeAsync(10 * 60_000);
    expect(screen.getByTestId('error-reset').textContent).toContain('in 20m');
    unmount();
    app.dispose();
  });
});
