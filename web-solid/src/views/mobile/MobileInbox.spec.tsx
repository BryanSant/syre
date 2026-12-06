import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { AppContext, createAppStores } from '../../core/app-context';
import MobileInbox from './MobileInbox';

describe('MobileInbox (Phase 0 vertical slice)', () => {
  it('renders pending decisions, answers them, and streams session deltas cleanly', () => {
    const stores = createAppStores({ host: null });
    stores.inbox.seed({
      sessions: [
        {
          id: 'chat-1',
          sid: 'c1ab2c',
          title: 'Refactor auth middleware',
          agent: 'claude',
          machine: 'mac-mini',
          status: 'working',
          now: 'Running tests…',
        },
      ],
      decisions: [
        {
          id: 'dec-1',
          sessionId: 'chat-1',
          sid: 'c1ab2c',
          agent: 'claude',
          machine: 'mac-mini',
          prompt: 'Allow running `go test -race ./...`?',
          options: ['Allow', 'Deny'],
          kind: 'approval',
        },
      ],
    });

    const { unmount } = render(() => (
      <AppContext value={stores}>
        <MobileInbox />
      </AppContext>
    ));

    expect(screen.getByTestId('mobile-banner')).toHaveTextContent('1 decision');
    expect(screen.getByTestId('mobile-banner')).toHaveTextContent('1 working');
    expect(screen.getByTestId('session-stream-chat-1')).toHaveTextContent('Running tests…');

    // Stream token delta directly into fine-grained Solid 2.0 store.
    stores.chat.appendTextDelta('chat-1', 't-1', 'All 42 tests passed.');
    flush();
    expect(screen.getByTestId('session-stream-chat-1')).toHaveTextContent('All 42 tests passed.');

    // Answer pending decision.
    fireEvent.click(screen.getByRole('button', { name: 'Allow' }));
    flush();
    expect(screen.getByTestId('mobile-banner')).toHaveTextContent('No pending decisions');

    unmount();
    stores.dispose();
  });
});
