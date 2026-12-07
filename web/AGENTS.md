# Syre Web Frontend Guidelines (Solid 2.0)

This frontend is a **static SPA** built with **Solid 2.0**, **Vite (Oxc)**, **Tailwind CSS v4**, **`@kobalte/core` 2.x**, **`solid-sonner` 1.x**, and **`vite-plugin-pwa`** (`injectManifest`), embedded into the Go controller binary (`internal/controller/webdist`).

Before writing or refactoring Solid code, consult Solid 2.0's built-in skills in `node_modules/solid-js/skills/`.

## Design Philosophy

- Preserve Syre's dark/light `--sy-*` visual identity, compact layout, and Apple-like HID polish.
- Build **idiomatically for Solid 2.0, Tailwind v4, and `@kobalte/core@2`**. Do not fight modern primitives to replicate old Angular 22 implementation quirks.
- **No Monaco.** Read-only code & diff views use lazy `shiki` (JS regex engine, zero WASM, on-demand language grammars).

## Strict Solid 2.0 Guardrails

1. **Never destructure component props.**
   - Read `props.foo` inside JSX or reactive scopes; use `merge` (not `mergeProps`) for defaults and `omit` (not `splitProps`) for forwarding attributes.
   - Use array/object `class={["base", props.class, { active: isActive() }]}` instead of `classList` or string `.join(" ")`.
2. **Read signals only inside tracked scopes.**
   - Never unwrap signals at component setup top-level unless intentionally capturing a one-time initial value.
   - Vitest fails on `[STRICT_READ_UNTRACKED]` diagnostics — fix them immediately.
3. **Use Solid 2.0 effects & lifecycle APIs (NOT Solid 1.x):**
   - Two-argument `createEffect(compute, apply)` — `compute` tracks signals, `apply` runs untracked and returns optional cleanup.
   - Use `onSettled(() => { ...; return cleanup; })` instead of `onMount` / `onCleanup`.
4. **Use Solid 2.0 list & async primitives:**
   - Plain `<For each={items()}>` keys by object identity and passes the item as a plain **value** (`{(item, i) => <div>{i()}: {item.title}</div>}`). Use it only for lists whose objects keep their identity (static arrays, store-backed lists).
   - A list rebuilt by a memo or a fetch makes new objects on every update, so identity keys remount every row (losing focus, hover and scroll). Key it: `<For each={rows()} keyed={(r) => r.id}>{(r) => <Row row={r()} />}</For>`; with a `keyed` function, `item` and `i` are **accessors**.
   - `<For each={values()} keyed={false}>` (item an accessor, index a number) instead of the removed `<Index>`. Never `.map()` reactive lists in JSX.
   - `<Loading fallback={...}>` and `<Errored fallback={...}>` (plus `isPending()`) instead of removed `<Suspense>` / `<ErrorBoundary>`.
5. **Use draft-first `createStore` for high-frequency streaming state:**
   - Mutate drafts directly inside `setState((draft) => { ... })` so token deltas update only the targeted DOM node without cloning parent maps or re-evaluating sibling cards/tiles.
6. **Use Solid 2.0 Context & Router APIs:**
   - `<AppContext value={stores}>` (no `.Provider`).
   - Static object route definitions via `defineRoutes` + `createRouter` in `src/router.ts`.
7. **Lazy-load every non-critical subsystem:**
   - All global modals, `shiki` grammars, `@xterm/xterm` (and its CSS), `mermaid`, `@viz-js/viz`, and `@asciidoctor/core` must be dynamically imported behind `<Loading>`.
8. **Static SPA build & Desktop WebView contract:**
   - Never pass `start: true` to `@solidjs/vite-plugin`.
   - Service worker registration is gated on `!import.meta.env.DEV && !hostInfo()` so desktop WebViews (WKWebView / WebView2 / WebKitGTK) never register a service worker.
9. **Finite state types:**
   - Every Go typed enum maps to a TypeScript string-literal union with exactly the Go values, next to the model that carries it: `src/core/models/*.models.ts` for the core protocol, `src/features/<feature>/<feature>.models.ts` for a feature's own (deploy, incident, pipeline, ship, githost, registry). A state the browser adds itself (e.g. the transcript's `cancelled` tool call) is a separate type, never mixed into the wire union.

## Verification

Before calling any frontend change done, run:
```bash
npm run lint        # warnings fail too (--max-warnings 0)
npm run typecheck
npm test
npm run build
```
