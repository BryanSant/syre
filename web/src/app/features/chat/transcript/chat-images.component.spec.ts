import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import type { AgentImage } from '../../../core/models/agent-chat.models';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { TRANSCRIPT_HOST } from '../../../shared/file-viewer/transcript-source';
import { ChatImagesComponent, chatImageUrl } from './chat-images.component';

describe('ChatImagesComponent (SYR-5FQ0H)', () => {
  it('builds hub image URLs from inline id or file path, skipping too_large', () => {
    const src: TranscriptSource = { scope: 'chats', id: 'c-1' };
    expect(chatImageUrl(src, { id: 'abc123', media_type: 'image/png' })).toBe('/api/chats/c-1/image?id=abc123');
    expect(chatImageUrl(src, { path: '/work/repo/shot.png', media_type: 'image/png' })).toBe(
      '/api/chats/c-1/image?path=%2Fwork%2Frepo%2Fshot.png',
    );
    expect(chatImageUrl(src, { path: '/work/repo/big.png', too_large: true })).toBeNull();
    expect(chatImageUrl(null, { path: '/work/repo/shot.png' })).toBeNull();
  });

  async function render(images: AgentImage[], src: TranscriptSource | null = { scope: 'chats', id: 'c-1' }) {
    TestBed.configureTestingModule({
      imports: [ChatImagesComponent],
      providers: src ? [{ provide: TRANSCRIPT_HOST, useValue: { source: signal(src) } }] : [],
    });
    const fixture = TestBed.createComponent(ChatImagesComponent);
    fixture.componentRef.setInput('images', images);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement };
  }

  it('renders thumbnails for path and inline images, opens lightbox on click, and handles errors and too_large', async () => {
    const { fixture, el } = await render([
      { path: '/work/repo/shot.png', name: 'shot.png', media_type: 'image/png' },
      { id: 'img42', name: 'acp.png', media_type: 'image/png' },
      { path: '/work/repo/huge.png', name: 'huge.png', size: 8 * 1024 * 1024, too_large: true },
    ]);

    const thumbs = el.querySelectorAll<HTMLImageElement>('[data-testid="chat-image-thumb"]');
    expect(thumbs).toHaveLength(2);
    expect(thumbs[0].getAttribute('src')).toBe('/api/chats/c-1/image?path=%2Fwork%2Frepo%2Fshot.png');
    expect(thumbs[1].getAttribute('src')).toBe('/api/chats/c-1/image?id=img42');

    const tooLarge = el.querySelector('[data-testid="chat-image-too-large"]');
    expect(tooLarge?.textContent).toContain('huge.png');
    expect(tooLarge?.textContent).toContain('too large to preview');

    // Click opens lightbox; Escape closes it.
    el.querySelectorAll<HTMLButtonElement>('[data-testid="chat-image-btn"]')[0].click();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="chat-image-lightbox"]')).toBeTruthy();

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="chat-image-lightbox"]')).toBeNull();

    // Error event replaces thumbnail with unavailable chip.
    thumbs[0].dispatchEvent(new Event('error'));
    fixture.detectChanges();
    expect(el.querySelectorAll('[data-testid="chat-image-thumb"]')).toHaveLength(1);
    expect(el.querySelector('[data-testid="chat-image-unavailable"]')?.textContent).toContain('unavailable');
  });
});
