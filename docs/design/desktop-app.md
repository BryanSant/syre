# The desktop app (SYR-MAZXQ)

The launcher `syre setup` installs used to open the sign-in link in the default browser:
a tab, next to any Chrome or Edge PWA shim for the same hub. Now the launcher is a small
desktop app. It shows the hub's web UI in its own window, with its own Dock or taskbar
icon, in the web engine the OS ships:

| OS | Web view | Where |
|---|---|---|
| macOS | WKWebView | `Syre.app`, compiled from `internal/setup/maclauncher/launcher.m` (prebuilt, embedded in syre) |
| Windows | WebView2 (Evergreen runtime, part of Windows 10/11) | `syre app`, in syre.exe (pure Go, no cgo) |
| Linux | WebKitGTK: webkitgtk-6.0 (GTK 4), else webkit2gtk-4.1 or 4.0 (GTK 3) | `cmd/syre-app`, a separate binary embedded in syre, which `syre app` writes to `<home>/app/` and runs |

The Linux host is separate because it loads WebKitGTK with purego, which makes a Go
binary dynamically linked against libc; syre itself stays static.

The browser PWA stays as it is: installable from any browser, and the main path for
remote browsers and phones.

## Starting

- The launcher runs the app: Syre.app itself, `syre app` (Start menu shortcut and
  syre.desktop).
- `syre open` (a terminal, the syre:// scheme handler) starts the app when it is
  installed, and else opens the default browser as before. `--browser` always opens the
  browser. On macOS it starts Syre.app only for the default home: Launch Services
  starts apps without the caller's environment.
- The app signs its window in with `syre open --json`. That does everything syre open
  does (it starts the hub and syred when needed) and then prints one line,
  `{"url":"http://127.0.0.1:8420/pair/<code>#launch","origin":"http://127.0.0.1:8420"}`.
  Its log goes only to `<home>/logs/open.log`. The app sets `SYRE_APP=1` in its
  environment, and a syre open that sees it never starts the app (no loop).
- Only one app runs per home. A second launch brings the first window forward (macOS:
  Launch Services; Windows and Linux: the first instance's single-instance channel).
- No web view (no WebView2 runtime, no WebKitGTK, no display): `syre open --fallback`.
  It opens a Chromium-family browser's app window (`--app=<link>`, and on Linux
  `--class=syre`, which groups the window under Syre's icon), and else the default
  browser.

## The window

- **Only the hub's origin.** Every main-frame navigation and every new-window request
  (target=_blank, window.open) goes through `desktop.Decide(origin, url)`:
  - `stay`: the hub's own origin (same scheme, host and port), and `about:blank`. A
    new-window request that stays loads in the same window.
  - `external`: other http(s) and mailto. Cancel it and open it with the OS's default
    handler.
  - `launcher`: `syre://…` (the signed-out page's Sign in button). Cancel it and load a
    fresh `syre open --json` link.
  - `ignore`: anything else (javascript:, file:, data:, blob:…). Cancel it.
  Subframes are not policed. Dropping a link or file on the window must not navigate
  it. Back and forward swipes are off.
- Closing the window:
  - macOS hides it. The app stays in the Dock and keeps the page running, so
    notifications still arrive. Cmd+Q quits, and a Dock click shows the window again.
  - Windows hides it; the Start menu shortcut, `syre open` or the tray's Open Syre shows it again, and the tray's Quit Syre quits it (docs/design/tray.md).
  - Linux quits, as GNOME apps do. Notifications arrive while the app runs.
- Window size and position persist. Standard edit shortcuts work (Cmd/Ctrl+C, V, X, A,
  Z), and so do reload (Cmd/Ctrl+R) and the inspector in development builds.
- **Native context menus are suppressed except spelling fixes** (SYR-G0PEH): the web app
  renders Syre's own right-click menu, and the underlying webview never shows browser
  chrome menus (including on status/error pages). On spellcheck-enabled editable fields,
  when `__syreHost.spellCheckMenu` is true, the page lets the native webview inspect for
  spelling fixes; each host keeps **only** spelling items and otherwise suppresses the
  native menu and emits `contextMenuFallback` so the page opens Syre's HTML edit menu:
  - macOS: `SyreWebView` (`WKWebView` subclass) overrides `willOpenMenu:withEvent:` to
    keep only `WKMenuItemIdentifierSpellingGuess`, `NoGuessesFound`, `IgnoreSpelling`,
    and `LearnSpelling` (Option+Right-Click keeps `WKMenuItemIdentifierInspectElement`
    when `inspectable` is enabled); `allowsLinkPreview` is off.
  - Windows: `ICoreWebView2_11::add_ContextMenuRequested` keeps only `"spellCheck"`
    items on editable targets and sets `Handled = true` otherwise (falling back to
    `AreDefaultContextMenusEnabled = false` on older runtimes without `ICoreWebView2_11`).
  - Linux: WebKitGTK enables spell checking on the view's `WebKitWebContext` using the
    POSIX locale, and the `context-menu` signal keeps only
    `WEBKIT_CONTEXT_MENU_ACTION_SPELLING_GUESS`, `NO_GUESSES_FOUND`, `IGNORE_SPELLING`,
    and `LEARN_SPELLING`, returning `TRUE` otherwise.
- The app's web data (cookies, local storage) is its own, separate from any browser:
  - macOS: WKWebsiteDataStore.default, for the bundle.
  - Windows: `<home>\app\WebView2` (window state in `<home>\app\window.json`). Not
    `%LOCALAPPDATA%\Syre`: older syreds kept their files there, and every syre run with
    the default home moves that directory's contents into the home.
  - Linux: `$XDG_DATA_HOME/syre/webkit` and `$XDG_CACHE_HOME/syre/webkit`.
- The user agent gets a ` SyreDesktop/<version>` suffix, so hub logs show the client.

## Host and page

Before any page script runs in the main frame, the host injects
`desktop.InjectScript(platform, bridge, version)`. It defines a frozen
`window.__syreHost = {platform: "macos"|"windows"|"linux", bridge: "webkit"|"webview2", version}`.
The web app's `HostService` is the only code that reads it.

**Page to host.** One JSON string per message:
- WebKit: `window.webkit.messageHandlers.syre.postMessage(json)`.
- WebView2: `window.chrome.webview.postMessage(json)`.

The host checks every message with `desktop.ParseMessage`. The bridge accepts these
messages from the hub's origin only:

| type | fields | host does |
|---|---|---|
| `notify` | title, body, tag, url (a path in the app) | shows a native notification; the same tag replaces the earlier one |
| `permission` | id | answers `permission` with the current state |
| `requestPermission` | id | asks the OS (macOS) or answers granted (Windows, Linux), then answers `permission` |
| `openExternal` | url (http, https, mailto) | opens it with the OS's default handler |
| `windowDrag` | | moves the window with the mouse (title bar, below) |
| `windowDoubleClick` | | zooms or minimizes the window, as the OS is set (title bar, below) |
| `titleBarHeight` | height (CSS px, 20–120) | centers the window's buttons in the page's title bar |
| `paste` | | triggers native AppKit `paste:` into the focused element (macOS WKWebView, avoids WebKit's Paste permission pill) |

**Host to page.** The host evaluates `desktop.EventScript(detail)`, which dispatches a
`syrehost` CustomEvent on `window`:

| type | fields | when |
|---|---|---|
| `permission` | id, state (`granted`, `denied`, `default`) | the answer to permission or requestPermission |
| `open` | url (a path in the app) | a notification was clicked. The host brings the window forward first |
| `window` | insetLeft, insetRight (CSS px), fullScreen | the title bar's buttons moved: page load, zoom, layout change, full screen |
| `contextMenuFallback` | | native webview suppressed its context menu on an editable field (no spelling fixes); open Syre's HTML edit menu |

## The title bar (SYR-M0SX9, SYR-QM9RW, SYR-N02RF)

On macOS — and on Linux when running under GTK 4 (`webkitgtk-6.0`) on a desktop
where client-side decorations are native (GNOME, Budgie, Pantheon, detected via
`XDG_CURRENT_DESKTOP` / `XDG_SESSION_DESKTOP`, respecting `GTK_CSD=0` and
`SYRE_APP_CSD=0`) — the page draws the window's title bar, as VS Code does.
Windows (SYR-E6VEG), Linux GTK 3, and other Linux desktops keep the OS's bar.

- `__syreHost.titleBar = {style: "overlay", insetLeft, insetRight}` says so.
  Without it the page lays out as in a browser.
- On macOS, the window has a full-size content view and a transparent, hidden
  title. Its title stays set for the Window menu and Mission Control.
- On Linux (GTK 4), the window sets a hidden empty titlebar widget (preserving
  CSD shadows, resize borders, and rounded corners), wraps the `WebKitWebView`
  in a `GtkOverlay`, and floats native `GtkWindowControls` (`GTK_PACK_START`
  and `GTK_PACK_END`) over the top corners so `gtk-decoration-layout` (right,
  left, or Pantheon's split `close:maximize`) is respected automatically.
- The page's top bar (the mode shell's header) carries `data-sy-titlebar`. It is
  3rem, so its height follows the font size, and the page reports it with
  `titleBarHeight` whenever it changes (39 CSS px on macOS, 48 CSS px on Linux
  until then). The host centers the window controls in it: height × page zoom
  points, re-laid after every resize, layout, zoom, and full-screen change.
- The page leaves `insetLeft` and `insetRight` CSS px at the bar's edges for the
  buttons. A `window` event updates them when page zoom or `gtk-decoration-layout`
  changes, and sets both to 0 in full screen, where the OS shows its own bar.
- WKWebView and WebKitGTK have no `app-region: drag`. Instead, a left press on
  the bar that misses its controls (links, buttons, inputs, `[data-sy-no-drag]`)
  posts `windowDrag`. On macOS the host calls `performWindowDragWithEvent:` with
  the current event; on Linux GTK 4 a capture-phase `GtkEventControllerLegacy`
  records the pointer press's device, surface coordinates, and timestamp for
  `gdk_toplevel_begin_move`. A double click posts `windowDoubleClick`, following
  `AppleActionOnDoubleClick` on macOS and `gtk-titlebar-double-click` on Linux.
- A page with no `data-sy-titlebar` bar (sign-in, approval) drags from its top 28 px.
  The host's own status page has a 39 px drag strip.
- The two window messages are accepted from the main frame whatever its origin (the
  status page has none). The main frame only ever shows the hub, that page or
  `about:blank`, and moving the window is harmless.

## Platform notes

- **Linux.**
  - Subframes: WebKitGTK does not say which frame a navigation targets. A navigation
    with no user gesture (an iframe's src, a script's location change) goes ahead, but
    a main-frame response that leaves the hub's origin is stopped
    (`webkit_response_policy_decision_is_main_frame_main_resource`, WebKitGTK 2.40+)
    and the URL opens outside. Link clicks and form posts are checked in every frame.
  - window.open skips decide-policy, so the `create` signal applies the policy.
  - WebKitGTK has no undo binding: the host maps Ctrl+Z, Ctrl+Shift+Z and Ctrl+Y
    when the page leaves them unhandled. Ctrl+Q quits.
  - The window position is remembered only on X11 with GTK 3.
  - With only DISPLAY set, the host forces GDK's X11 backend. Otherwise GDK would
    connect to a Wayland session that DISPLAY doesn't name.
- **Windows.**
  - The WebView2 COM interfaces are bound by hand (`cmd/syre/app_com_windows.go`).
    Only wailsapp/go-webview2's pure-Go loader is used, so no WebView2Loader.dll is
    needed.
  - A toast can't replace an earlier one with the same tag; go-toast can't set it.
  - The app registers the toast activator itself, so a click starts it with
    `-Embedding` if it isn't running.

## Notifications

- **The PWA** keeps Web Push (service worker, VAPID) and the in-page Notification API.
- **The desktop app** registers no service worker and never offers to install the PWA.
  Its notifications come from the hub's push pipeline with a desktop subscription:
  - The endpoint is `syre-desktop:<random id>`, with no keys.
  - The hub delivers each notification over that device's own sockets as a
    `notification` message: `{category, title, body, url, tag}`.
  - The page passes it to `notify`, and the host shows it natively:
    - macOS: UNUserNotificationCenter.
    - Windows: a toast, with the AppUserModelID `Syre.Syre`.
    - Linux: `org.freedesktop.Notifications`.
  - Categories, quiet hours, the presence rule (a focused window gets none) and the
    test button work as for Web Push. The test reports "the Syre app is not running"
    when no socket of the device is connected.

## Setup

- macOS: Syre.app's Info.plist has `SyreAppWindow` (syre open checks for it), no
  LSUIElement (a Dock icon), and ATS allows http in web content.
- Linux: syre.desktop runs `syre app %u` and has `StartupWMClass=syre`.
- Windows: Syre.lnk runs `conhost --headless syre.exe app`. Toasts use the AUMID
  `Syre.Syre`, registered under HKCU by the app itself.
- Setup removes older copies of our own launcher, and reports a browser PWA shim for
  this hub. `syre setup --remove-pwa` deletes the shim's file. The browser also has to
  remove the app (chrome://apps, edge://apps), or it recreates the shim.
