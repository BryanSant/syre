import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../../core/services/api-client.service';
import { resetTooltipWarmState } from '../tooltip.directive';
import { FileViewerComponent } from './file-viewer.component';
import { FileViewerService } from './file-viewer.service';
import type { ViewerCall } from './file-view-model';

const ROOTS = {
  home: '/Users/bsant',
  cwd: '/Users/bsant/src/oss/syre',
  roots: [{ path: '/Users/bsant/src/oss/syre', name: 'syre' }],
};

/** The dialog and docked-viewer heading (SYR-0FSFF): the file name, absolute path on hover. */
describe('file viewer title', () => {
  beforeEach(() => {
    localStorage.setItem('syre.path-roots.v1', JSON.stringify({ 'chats:c1': ROOTS }));
    resetTooltipWarmState();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
    TestBed.configureTestingModule({
      providers: [
        { provide: ApiClientService, useValue: { getPathRoots: vi.fn(async () => ROOTS) } },
        {
          provide: FileViewerService,
          useValue: {
            editorAvailable: vi.fn(async () => false),
            detail: vi.fn(async () => null),
          },
        },
      ],
    });
  });

  afterEach(() => {
    localStorage.removeItem('syre.path-roots.v1');
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
    TestBed.resetTestingModule();
  });

  function titleFor(path: string): HTMLElement {
    const fixture = TestBed.createComponent(FileViewerComponent);
    const call = {
      id: '1',
      name: 'Read',
      kind: 'read',
      title: 'Read',
      status: 'completed',
      input: '',
      output: '',
      paths: [path],
      has_detail: false,
    } as ViewerCall;
    fixture.componentRef.setInput('req', {
      source: { scope: 'chats', id: 'c1' },
      path,
      mode: 'file' as const,
      call,
    });
    fixture.detectChanges();
    return fixture.nativeElement.querySelector('[data-testid="file-viewer-title"]') as HTMLElement;
  }

  it('shows the file name and tooltips the absolute path', () => {
    const path = '/Users/bsant/src/oss/syre/web/src/app/shared/file-viewer/file-viewer.component.ts';
    const title = titleFor(path);
    expect(title.textContent?.trim()).toBe('file-viewer.component.ts');
    expect(title.querySelector('[data-testid="path-text"]')).toBeNull();
    expect(title.classList.contains('truncate')).toBe(true);
    const tip = document.getElementById(title.getAttribute('aria-describedby')!);
    expect(tip?.textContent).toBe(path);
  });

  it('resolves a relative path in the tooltip and still shows only the file name', () => {
    const title = titleFor('web/src/main.ts');
    expect(title.textContent?.trim()).toBe('main.ts');
    const tip = document.getElementById(title.getAttribute('aria-describedby')!);
    expect(tip?.textContent).toBe('/Users/bsant/src/oss/syre/web/src/main.ts');
  });
});
