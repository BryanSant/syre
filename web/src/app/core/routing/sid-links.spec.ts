import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router, UrlSegment } from '@angular/router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { isPhoneWidth } from '../../app.routes';
import { parseSid, resolveSidRoute, SID_PREFIXES, sidMatcher, sidUrl, routeSid } from './sid-links';
import parseCases from '../../../../../internal/ids/testdata/parse_cases.json';

@Component({ standalone: true, template: '' })
class DummyComponent {}

describe('sid-links', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  describe('parseSid', () => {
    it('parses every known sid prefix from internal/ids', () => {
      for (const prefix of SID_PREFIXES) {
        expect(parseSid(`${prefix}7qk3m`)).toEqual({ prefix, suffix: '7qk3m' });
      }
    });

    it('agrees with the hub (internal/ids/testdata/parse_cases.json, also run by ids_test.go)', () => {
      for (const c of parseCases) {
        expect(parseSid(c.ref), c.ref).toEqual(c.kind ? { prefix: c.kind, suffix: c.suffix } : null);
      }
    });

    it('rejects unknown prefixes, hyphenated IDs, mode names, and malformed values', () => {
      for (const bad of [
        '',
        'command',
        'fleet',
        'work',
        'wall',
        'inbox',
        'pair',
        'approve',
        't-',
        't-7qk3m',
        'i-7qk3m',
        '-abcde',
        'x7qk3m',
        'foo-7qk3m',
        't7qk_3m',
        't7qk3m/extra',
        'mc7qkm',
      ]) {
        expect(parseSid(bad), bad).toBeNull();
      }
    });
  });

  describe('any case (SYR-B98N4)', () => {
    it('reads an uppercase ID (and issue ID-slug) as the same ID and routes it lowercase', () => {
      expect(parseSid('T7QK3M')).toEqual({ prefix: 't', suffix: '7qk3m' });
      expect(resolveSidRoute('T7QK3M', { phone: false })).toBe('/work/t7qk3m');
      expect(resolveSidRoute('I7QK3M-auth-retry', { phone: false })).toBe('/plan/i7qk3m');
      expect(routeSid('CYVP2F')).toBe('cyvp2f');
      expect(routeSid('I7QK3M-stale-slug')).toBe('i7qk3m');
      expect(routeSid('SYR-3N286')).toBe('SYR-3N286');
    });
  });

  describe('resolveSidRoute', () => {
    it('routes tasks, chats, issues, and machines on desktop width', () => {
      expect(resolveSidRoute('t7qk3m', { phone: false })).toBe('/work/t7qk3m');
      expect(resolveSidRoute('cyvp2f', { phone: false })).toBe('/work/cyvp2f');
      expect(resolveSidRoute('i7qk3m', { phone: false })).toBe('/plan/i7qk3m');
      expect(resolveSidRoute('i7qk3m-some-slug', { phone: false })).toBe('/plan/i7qk3m');
      expect(resolveSidRoute('mk4n8p', { phone: false })).toBe('/fleet/mk4n8p');
    });

    it('routes tasks and chats to inbox/<sid> on phone width, and machines to fleet/<sid>', () => {
      expect(resolveSidRoute('t7qk3m', { phone: true })).toBe('/inbox/t7qk3m');
      expect(resolveSidRoute('cyvp2f', { phone: true })).toBe('/inbox/cyvp2f');
      expect(resolveSidRoute('mk4n8p', { phone: true })).toBe('/fleet/mk4n8p');
    });

    it('routes every other known sid prefix to an appropriate mode', () => {
      expect(resolveSidRoute('mc7qk3m', { phone: false })).toBe('/fleet');
      expect(resolveSidRoute('mc7qk3m', { phone: true })).toBe('/fleet');

      for (const prefix of ['rv', 'p', 'r', 'pl'] as const) {
        expect(resolveSidRoute(`${prefix}7qk3m`, { phone: false })).toBe('/plan');
        expect(resolveSidRoute(`${prefix}7qk3m`, { phone: true })).toBe('/inbox');
      }

      // Incidents and environments open outlined in Ship; releases open Ship.
      expect(resolveSidRoute('nc7qk3m', { phone: false })).toBe('/ship/nc7qk3m');
      expect(resolveSidRoute('NC7QK3M', { phone: false })).toBe('/ship/nc7qk3m');
      expect(resolveSidRoute('en7qk3m', { phone: false })).toBe('/ship/en7qk3m');
      expect(resolveSidRoute('rl7qk3m', { phone: false })).toBe('/ship');
      for (const prefix of ['nc', 'en', 'rl'] as const) {
        expect(resolveSidRoute(`${prefix}7qk3m`, { phone: true })).toBe('/inbox/ship');
      }

      for (const prefix of ['q', 'rq', 'o', 'v', 'h', 'dv', 'pc', 'dr', 'pp'] as const) {
        expect(resolveSidRoute(`${prefix}7qk3m`, { phone: false })).toBe('/work');
        expect(resolveSidRoute(`${prefix}7qk3m`, { phone: true })).toBe('/inbox');
      }
    });

    it('returns null for unrecognized strings', () => {
      expect(resolveSidRoute('command')).toBeNull();
      expect(resolveSidRoute('zz7qk3m')).toBeNull();
    });
  });

  describe('sidMatcher', () => {
    const segs = (...parts: string[]) => parts.map((p) => new UrlSegment(p, {}));

    it('matches a single valid sid segment and exposes sid param', () => {
      const res = sidMatcher(segs('t7qk3m'));
      expect(res?.consumed.map((s) => s.path)).toEqual(['t7qk3m']);
      expect(res?.posParams?.['sid']?.path).toBe('t7qk3m');

      const issueWithSlug = sidMatcher(segs('i7qk3m-auth-retry'));
      expect(issueWithSlug?.posParams?.['sid']?.path).toBe('i7qk3m-auth-retry');
    });

    it('rejects multi-segment paths and non-sid paths', () => {
      expect(sidMatcher(segs('t7qk3m', 'extra'))).toBeNull();
      expect(sidMatcher(segs('command'))).toBeNull();
      expect(sidMatcher(segs('foo-12345'))).toBeNull();
      expect(sidMatcher([])).toBeNull();
    });

    it("leaves the app's own paths to their routes, even one shaped like an ID", () => {
      // `observe` parses as an override request (o + bserve): the view must still open.
      expect(parseSid('observe')).not.toBeNull();
      for (const path of ['observe', 'Observe', 'work', 'plan', 'ship', 'fleet', 'inbox', 'updates', 'settings']) {
        expect(sidMatcher(segs(path))).toBeNull();
      }
    });
  });

  describe('sidUrl', () => {
    it('builds origin + / + sid without double slashes', () => {
      expect(sidUrl('t7qk3m', 'https://syre.example')).toBe('https://syre.example/t7qk3m');
      expect(sidUrl('mk4n8p', 'http://127.0.0.1:8420/')).toBe('http://127.0.0.1:8420/mk4n8p');
    });
  });

  describe('Angular Router short-link redirect', () => {
    const origMatchMedia = window.matchMedia;

    afterEach(() => {
      Object.defineProperty(window, 'matchMedia', {
        writable: true,
        configurable: true,
        value: origMatchMedia,
      });
    });

    function setupRouter(phone: boolean): Router {
      Object.defineProperty(window, 'matchMedia', {
        writable: true,
        configurable: true,
        value: (query: string) =>
          ({
            matches: phone,
            media: query,
            onchange: null,
            addListener: vi.fn(),
            removeListener: vi.fn(),
            addEventListener: vi.fn(),
            removeEventListener: vi.fn(),
            dispatchEvent: vi.fn(),
          }) as unknown as MediaQueryList,
      });
      TestBed.resetTestingModule();
      TestBed.configureTestingModule({
        providers: [
          provideRouter([
            {
              matcher: sidMatcher,
              redirectTo: (info) => {
                const sid = info.params['sid'] ?? info.url[0]?.path ?? '';
                return resolveSidRoute(sid, { phone: isPhoneWidth() }) ?? '/';
              },
            },
            { path: 'work/:sid', component: DummyComponent },
            { path: 'work', component: DummyComponent },
            { path: 'fleet/:sid', component: DummyComponent },
            { path: 'fleet', component: DummyComponent },
            { path: 'plan/:sid', component: DummyComponent },
            { path: 'plan', component: DummyComponent },
            { path: 'ship/:sid', component: DummyComponent },
            { path: 'ship', component: DummyComponent },
            { path: 'inbox/ship', component: DummyComponent },
            { path: 'inbox/:sid', component: DummyComponent },
            { path: 'inbox', component: DummyComponent },
            { path: '**', redirectTo: 'work' },
          ]),
        ],
      });
      return TestBed.inject(Router);
    }

    it('redirects /<sid> to the right mode URL on desktop', async () => {
      const router = setupRouter(false);

      await router.navigateByUrl('/t7qk3m');
      expect(router.url).toBe('/work/t7qk3m');

      await router.navigateByUrl('/cyvp2f');
      expect(router.url).toBe('/work/cyvp2f');

      await router.navigateByUrl('/i7qk3m-auth-retry');
      expect(router.url).toBe('/plan/i7qk3m');

      await router.navigateByUrl('/mk4n8p');
      expect(router.url).toBe('/fleet/mk4n8p');

      await router.navigateByUrl('/rvab12c');
      expect(router.url).toBe('/plan');

      await router.navigateByUrl('/nc7qk3m');
      expect(router.url).toBe('/ship/nc7qk3m');
    });

    it('redirects /<sid> to /inbox/<sid> for tasks and chats on phone width', async () => {
      const router = setupRouter(true);

      await router.navigateByUrl('/t7qk3m');
      expect(router.url).toBe('/inbox/t7qk3m');

      await router.navigateByUrl('/cyvp2f');
      expect(router.url).toBe('/inbox/cyvp2f');

      await router.navigateByUrl('/mk4n8p');
      expect(router.url).toBe('/fleet/mk4n8p');

      await router.navigateByUrl('/nc7qk3m');
      expect(router.url).toBe('/inbox/ship');
    });
  });
});
