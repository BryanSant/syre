import { render, screen } from '@solidjs/testing-library';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import { XtermPane } from './XtermPane';

vi.mock('@xterm/xterm', () => {
  throw new Error('Failed to fetch dynamically imported module');
});

describe('XtermPane', () => {
  it('says the terminal could not be loaded when its chunk fails, instead of a blank pane', async () => {
    const app = createAppContainer({ hostWindow: null });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <XtermPane taskId="t1" />
      </AppContext>
    ));
    expect(await screen.findByTestId('terminal-load-failed')).toHaveTextContent('could not be loaded');
    unmount();
    app.dispose();
  });
});
