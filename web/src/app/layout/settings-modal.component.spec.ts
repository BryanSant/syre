import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../core/services/api-client.service';
import { AuthService } from '../core/services/auth.service';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
} from '../core/services/chat-activity-preference.service';
import { SettingsModalComponent } from './settings-modal.component';

/**
 * Settings on desktop (SYR-KD02Y): a left section nav beside one scrolling column. Every
 * nav entry lands on a section, the nav follows clicks and the focusSection deep link,
 * and the nav is hidden below md so phones keep the single column.
 */
describe('SettingsModalComponent layout', () => {
  beforeEach(() => {
    // The sections' own API calls fail (each section shows its error); getPeople names an
    // owner so "Your name" (and its nav entry) shows.
    const api = new Proxy(
      {
        getSettings: vi.fn(async () => ({})),
        getPeople: vi.fn(async () => ({ people: [], owner: 'octo' })),
      } as Record<string, unknown>,
      { get: (t, k: string) => t[k] ?? (t[k] = vi.fn(async () => Promise.reject(new Error('offline')))) },
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: ApiClientService, useValue: api },
        { provide: AuthService, useValue: { provider: signal(''), model: signal(''), user: signal('tester'), authRequired: signal(false) } },
      ],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function render(focus: 'forges' | 'orchestrator' | null = null) {
    const fixture = TestBed.createComponent(SettingsModalComponent);
    fixture.componentRef.setInput('focusSection', focus);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('every nav entry names a section in the column, in order', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const nav = root.querySelector('[data-testid="settings-nav"]')!;
    expect(nav.getAttribute('aria-label')).toBe('Settings sections');
    // Hidden below md: phones keep the single scrolling column.
    expect(nav.classList).toContain('hidden');
    expect(nav.classList).toContain('md:block');

    const ids = Array.from(nav.querySelectorAll<HTMLButtonElement>('button')).map((b) => b.dataset['section']!);
    expect(ids).toEqual(['appearance', 'session', 'delivery', 'forges', 'credentials', 'agent-profiles', 'devices', 'orchestrator', 'name', 'workspace', 'autopilot', 'policy', 'shells', 'editor', 'storage', 'llm', 'questions', 'security', 'updates']);
    const column = root.querySelector('[data-testid="settings-sections"]')!;
    const els = ids.map((id) => column.querySelector(`#settings-${id}`));
    els.forEach((el, i) => expect(el, ids[i]).toBeTruthy());
    for (let i = 1; i < els.length; i++) {
      expect(els[i - 1]!.compareDocumentPosition(els[i]!) & Node.DOCUMENT_POSITION_FOLLOWING, ids[i]).toBeTruthy();
    }
    // Wide enough for the long delivery labels: the panel grows past max-w-lg on desktop.
    const panel = root.querySelector('.sy-modal')!;
    expect(panel.className).toMatch(/\blg:max-w-5xl\b/);
    expect(panel.className).toMatch(/\bmax-w-lg\b/);
    fixture.nativeElement.remove();
  });

  it('a nav click marks its section current and moves focus into it', async () => {
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const scroll = vi.fn();
    const target = root.querySelector<HTMLElement>('#settings-storage')!;
    target.scrollIntoView = scroll;

    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('appearance');
    root.querySelector<HTMLButtonElement>('[data-section="storage"]')!.click();
    fixture.detectChanges();

    expect(scroll).toHaveBeenCalled();
    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('storage');
    expect(document.activeElement).toBe(target);
    fixture.nativeElement.remove();
  });

  it('the forges deep link scrolls to Forges and marks it current', async () => {
    // jsdom has no scrollIntoView.
    const scroll = vi.fn();
    HTMLElement.prototype.scrollIntoView = scroll;
    const fixture = await render('forges');
    await new Promise((r) => queueMicrotask(() => r(null)));
    fixture.detectChanges();
    const root = fixture.nativeElement as HTMLElement;
    expect(scroll.mock.contexts).toContain(root.querySelector('#settings-forges'));
    expect(root.querySelector('[aria-current="true"]')?.getAttribute('data-section')).toBe('forges');
    delete (HTMLElement.prototype as Partial<HTMLElement>).scrollIntoView;
    fixture.nativeElement.remove();
  });

  it('shows a prominent theme toggle defaulting to Dark and switching Light/System immediately', async () => {
    localStorage.clear();
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const toggle = root.querySelector('[data-testid="theme-toggle"]')!;
    expect(toggle.getAttribute('role')).toBe('radiogroup');

    const systemBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="system"]')!;
    const lightBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="light"]')!;
    const darkBtn = toggle.querySelector<HTMLButtonElement>('[data-theme-option="dark"]')!;

    expect(darkBtn.getAttribute('aria-checked')).toBe('true');

    lightBtn.click();
    fixture.detectChanges();
    expect(lightBtn.getAttribute('aria-checked')).toBe('true');
    expect(document.documentElement.dataset['theme']).toBe('light');

    systemBtn.click();
    fixture.detectChanges();
    expect(systemBtn.getAttribute('aria-checked')).toBe('true');

    darkBtn.click();
    fixture.detectChanges();
    expect(darkBtn.getAttribute('aria-checked')).toBe('true');
    expect(document.documentElement.dataset['theme']).toBe('dark');
    localStorage.clear();
    fixture.nativeElement.remove();
  });

  it('defaults chat font size to 14px, saves changes, and updates --sy-chat-font-size', async () => {
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, ReturnType<typeof vi.fn>>;
    api['updateSettings'] = vi.fn(async (payload: Record<string, unknown>) => ({ ...payload, llm_api_key_set: false }));

    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const slider = root.querySelector<HTMLInputElement>('[data-testid="settings-chat-font-size"]')!;
    expect(slider).toBeTruthy();
    expect(slider.value).toBe('14');
    expect(document.documentElement.style.getPropertyValue('--sy-chat-font-size')).toBe('14');

    slider.value = '17';
    slider.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(fixture.componentInstance.chatFontSize()).toBe(17);

    await fixture.componentInstance.save();
    fixture.detectChanges();
    expect(api['updateSettings']).toHaveBeenCalledWith(expect.objectContaining({ chat_font_size: 17 }));
    expect(document.documentElement.style.getPropertyValue('--sy-chat-font-size')).toBe('17');

    fixture.nativeElement.remove();
  });

  it('switches chat activity display between Live preview and Compact immediately and persists locally', async () => {
    localStorage.clear();
    const fixture = await render();
    const root = fixture.nativeElement as HTMLElement;
    const prefs = TestBed.inject(ChatActivityPreferenceService);
    const group = root.querySelector('[data-testid="activity-display-toggle"]')!;
    expect(group.getAttribute('role')).toBe('radiogroup');

    const previewBtn = group.querySelector<HTMLButtonElement>('[data-activity-option="preview"]')!;
    const compactBtn = group.querySelector<HTMLButtonElement>('[data-activity-option="compact"]')!;
    expect(previewBtn.getAttribute('aria-checked')).toBe('true');
    expect(compactBtn.getAttribute('aria-checked')).toBe('false');

    compactBtn.click();
    fixture.detectChanges();
    expect(compactBtn.getAttribute('aria-checked')).toBe('true');
    expect(prefs.mode()).toBe('compact');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('compact');

    previewBtn.click();
    fixture.detectChanges();
    expect(previewBtn.getAttribute('aria-checked')).toBe('true');
    expect(prefs.mode()).toBe('preview');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('preview');

    localStorage.clear();
    fixture.nativeElement.remove();
  });
});
