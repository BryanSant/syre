import { ShipView } from '../../features/ship/ShipView';
import { Icon } from '../../shared/Icon';

/**
 * Ship on a phone (/inbox/ship): the same environments, deploys and incidents as the
 * desktop view, one column, under a way back to the inbox. Approvals open in Decisions.
 */
export function MobileShip() {
  return (
    <div class="flex flex-col h-full min-h-0 bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      <div class="px-4 pt-4 shrink-0">
        <a href="/inbox" class="sy-btn sy-btn-sm h-[44px] -ml-2 no-underline">
          <span class="inline-flex rotate-180">
            <Icon name="chevron-right" size={12} />
          </span>
          Inbox
        </a>
      </div>
      <div class="flex-1 min-h-0" data-testid="mobile-ship">
        <ShipView />
      </div>
    </div>
  );
}

export default MobileShip;
