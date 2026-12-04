import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it } from 'vitest';
import { ConfirmDialogHostComponent } from './confirm-dialog-host.component';
import { ConfirmDialogService } from './confirm-dialog.service';

@Component({
  standalone: true,
  imports: [ConfirmDialogHostComponent],
  template: `
    <button id="opener" type="button">Open</button>
    <textarea id="next-target"></textarea>
    <sy-confirm-dialog-host />
  `,
})
class TestHostComponent {}

describe('ConfirmDialogService & ConfirmDialogHostComponent', () => {
  afterEach(() => {
    TestBed.resetTestingModule();
  });

  it('opens an accessible modal, resolves false on cancel, and restores opener focus', async () => {
    const fixture = TestBed.createComponent(TestHostComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      const opener = fixture.nativeElement.querySelector('#opener') as HTMLButtonElement;
      opener.focus();

      const svc = TestBed.inject(ConfirmDialogService);
      const pending = svc.confirm({
        title: 'Delete chat?',
        message: 'Delete "Demo" and its history?',
        confirmLabel: 'Delete chat',
        danger: true,
      });

      fixture.detectChanges();
      await fixture.whenStable();

      const cancelBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-cancel"]') as HTMLButtonElement;
      const acceptBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-accept"]') as HTMLButtonElement;
      expect(cancelBtn).toBeTruthy();
      expect(acceptBtn.textContent?.trim()).toBe('Delete chat');
      expect(acceptBtn.classList.contains('sy-btn-danger')).toBe(true);
      expect(document.activeElement).toBe(cancelBtn);

      cancelBtn.click();
      fixture.detectChanges();
      await fixture.whenStable();

      expect(await pending).toBe(false);
      expect(fixture.nativeElement.querySelector('dialog')).toBeNull();
      expect(document.activeElement).toBe(opener);
    } finally {
      fixture.destroy();
    }
  });

  it('resolves true on accept and lets callers focus another element immediately', async () => {
    const fixture = TestBed.createComponent(TestHostComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      const opener = fixture.nativeElement.querySelector('#opener') as HTMLButtonElement;
      const nextTarget = fixture.nativeElement.querySelector('#next-target') as HTMLTextAreaElement;
      opener.focus();

      const svc = TestBed.inject(ConfirmDialogService);
      const pending = svc.confirm({
        title: 'Delete chat?',
        message: 'Delete "Demo" and its history?',
        confirmLabel: 'Delete chat',
        danger: true,
      });

      fixture.detectChanges();
      await fixture.whenStable();

      const acceptBtn = fixture.nativeElement.querySelector('[data-testid="confirm-dialog-accept"]') as HTMLButtonElement;
      acceptBtn.click();
      expect(await pending).toBe(true);

      nextTarget.focus();
      fixture.detectChanges();
      await fixture.whenStable();

      expect(fixture.nativeElement.querySelector('dialog')).toBeNull();
      expect(document.activeElement).toBe(nextTarget);
    } finally {
      fixture.destroy();
    }
  });

  it('cancels a prior pending prompt when another confirm() is opened', async () => {
    const svc = TestBed.inject(ConfirmDialogService);
    const first = svc.confirm({ title: 'First', message: 'One' });
    const second = svc.confirm({ title: 'Second', message: 'Two' });
    expect(await first).toBe(false);
    svc.resolve(true);
    expect(await second).toBe(true);
  });
});
