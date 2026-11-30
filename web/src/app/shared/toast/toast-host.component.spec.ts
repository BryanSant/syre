import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FileViewerService } from '../file-viewer/file-viewer.service';
import { ToastHostComponent } from './toast-host.component';
import { ToastService } from './toast.service';

describe('ToastHostComponent', () => {
  afterEach(() => {
    TestBed.inject(ToastService).dismiss();
    TestBed.resetTestingModule();
  });

  it('shows Session saved toast with full path and opens the file in Monaco viewer', () => {
    const open = vi.fn();
    TestBed.configureTestingModule({
      imports: [ToastHostComponent],
      providers: [{ provide: FileViewerService, useValue: { open, editorAvailable: vi.fn().mockResolvedValue(false) } }],
    });
    const fixture = TestBed.createComponent(ToastHostComponent);
    const toast = TestBed.inject(ToastService);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('[data-testid="session-saved-toast"]')).toBeNull();

    toast.showSessionSaved({
      path: '/home/u/.syre/sessions/2026-11-30-demo-c-abc12.md',
      filename: '2026-11-30-demo-c-abc12.md',
      updated: false,
      bytes: 512,
    });
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="toast-title"]')?.textContent?.trim()).toBe('Session saved');
    const pathBtn = el.querySelector('[data-testid="toast-open-file"]') as HTMLButtonElement;
    expect(pathBtn.textContent?.trim()).toBe('/home/u/.syre/sessions/2026-11-30-demo-c-abc12.md');

    pathBtn.click();
    fixture.detectChanges();

    expect(open).toHaveBeenCalledWith({
      source: null,
      path: '/home/u/.syre/sessions/2026-11-30-demo-c-abc12.md',
      mode: 'file',
      savedSession: '2026-11-30-demo-c-abc12.md',
    });
    expect(el.querySelector('[data-testid="session-saved-toast"]')).toBeNull();
  });

  it('shows Session saved (updated) when overwriting and supports dismiss', () => {
    TestBed.configureTestingModule({
      imports: [ToastHostComponent],
      providers: [{ provide: FileViewerService, useValue: { open: vi.fn(), editorAvailable: vi.fn().mockResolvedValue(false) } }],
    });
    const fixture = TestBed.createComponent(ToastHostComponent);
    const toast = TestBed.inject(ToastService);
    const el = fixture.nativeElement as HTMLElement;

    toast.showSessionSaved({
      path: '/home/u/.syre/sessions/2026-11-30-demo-t-7qk3m.txt',
      filename: '2026-11-30-demo-t-7qk3m.txt',
      updated: true,
      bytes: 1024,
    });
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="toast-title"]')?.textContent?.trim()).toBe(
      'Session saved (updated)',
    );
    (el.querySelector('[data-testid="toast-dismiss"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="session-saved-toast"]')).toBeNull();
  });

  const saved = {
    path: '/home/u/.syre/sessions/2026-11-30-demo-c-abc12.md',
    filename: '2026-11-30-demo-c-abc12.md',
    updated: false,
    bytes: 512,
  };

  it('offers Open in editor when the hub says this browser may, and opens the saved file', async () => {
    const openInEditor = vi.fn().mockResolvedValue(undefined);
    const editorAvailable = vi.fn().mockResolvedValue(true);
    TestBed.configureTestingModule({
      imports: [ToastHostComponent],
      providers: [{ provide: FileViewerService, useValue: { open: vi.fn(), editorAvailable, openInEditor } }],
    });
    const fixture = TestBed.createComponent(ToastHostComponent);
    const el = fixture.nativeElement as HTMLElement;
    TestBed.inject(ToastService).showSessionSaved(saved);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(editorAvailable).toHaveBeenCalledWith(
      expect.objectContaining({ savedSession: saved.filename }),
    );
    const btn = el.querySelector('[data-testid="toast-open-editor"]') as HTMLButtonElement;
    expect(btn.textContent).toContain('Open in editor');
    btn.click();
    await fixture.whenStable();
    expect(openInEditor).toHaveBeenCalledWith(
      expect.objectContaining({ savedSession: saved.filename }),
      saved.path,
    );
  });

  it('hides Open in editor on a browser that is not on the hub machine', async () => {
    TestBed.configureTestingModule({
      imports: [ToastHostComponent],
      providers: [
        {
          provide: FileViewerService,
          useValue: { open: vi.fn(), editorAvailable: vi.fn().mockResolvedValue(false) },
        },
      ],
    });
    const fixture = TestBed.createComponent(ToastHostComponent);
    TestBed.inject(ToastService).showSessionSaved(saved);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(
      (fixture.nativeElement as HTMLElement).querySelector('[data-testid="toast-open-editor"]'),
    ).toBeNull();
  });
});
