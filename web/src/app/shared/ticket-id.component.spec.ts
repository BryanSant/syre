import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import { TicketIdComponent } from './ticket-id.component';

describe('TicketIdComponent', () => {
  it('renders uppercase ID + lowercase slug inside a non-wrapping span', () => {
    const fixture = TestBed.createComponent(TicketIdComponent);
    fixture.componentRef.setInput('ticket', { sid: 'i7qk3m', slug: 'auth-retry' });
    fixture.detectChanges();

    const span = fixture.nativeElement.querySelector('span.sy-ticket-id') as HTMLSpanElement | null;
    expect(span).not.toBeNull();
    expect(span!.textContent?.trim()).toBe('I7QK3M-auth-retry');
    expect(span!.classList.contains('whitespace-nowrap')).toBe(true);
    expect(span!.getAttribute('title')).toBeNull();
  });

  it('uses external_id as prefix with internal Syre ID in tooltip', () => {
    const fixture = TestBed.createComponent(TicketIdComponent);
    fixture.componentRef.setInput('ticket', { sid: 'i7qk3m', slug: 'auth-retry', external_id: 'PLAT-1043' });
    fixture.detectChanges();

    const span = fixture.nativeElement.querySelector('span.sy-ticket-id') as HTMLSpanElement | null;
    expect(span).not.toBeNull();
    expect(span!.textContent?.trim()).toBe('PLAT-1043-auth-retry');
    expect(span!.getAttribute('title')).toBe('Syre I7QK3M');
  });
});
