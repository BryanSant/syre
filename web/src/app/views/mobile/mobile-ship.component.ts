import { ChangeDetectionStrategy, Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ShipViewComponent } from '../../features/ship/ship-view.component';
import { IconComponent } from '../../shared/icon.component';

/**
 * Ship on a phone (/inbox/ship): the same environments, deploys and incidents as the
 * desktop view, one column, under a way back to the inbox. Approvals open in Decisions.
 */
@Component({
  selector: 'sy-mobile-ship',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, IconComponent, ShipViewComponent],
  host: { class: 'flex flex-col h-full min-h-0' },
  template: `
    <div class="px-4 pt-4 shrink-0">
      <a routerLink="/inbox" class="sy-btn sy-btn-sm h-[44px] -ml-2 no-underline">
        <span class="inline-flex rotate-180"><app-icon name="chevron-right" [size]="12" /></span>
        Inbox
      </a>
    </div>
    <sy-ship-view class="flex-1 min-h-0" data-testid="mobile-ship" />
  `,
})
export class MobileShipComponent {}
