# System tray / menu bar icon (SYR-RREKJ)

While the hub or syred of a Syre home runs, a monochrome crown sits in the macOS menu bar,
the Windows notification area, or a Linux panel (StatusNotifierItem).

## Menu

**Hub machine** (the home runs a hub):

1. Open Syre (also a left click on Windows and Linux)
2. Settings…
3. Check for Updates… (or "Update to Syre X…" when the hub found one)
4. Machines: each with a load dot (🔵 light, 🟠 medium, 🔴 heavy, ⚪ offline), active
   sessions and load. A click opens it in Fleet.
5. Quit Syre…

**Spoke** (syred only; its hub runs elsewhere): the hub link ("Connected to desk"), this
machine's load and slots, and Quit Syred…. Spokes are managed by their hub, so they have
no Open, Settings or Check for Updates.

**Quit** asks first (a native warning; Cancel is the default), then runs `syre stop --all`
(hub) or `syred stop` (spoke). That stops the processes through their logon services, so
launchd, systemd or Task Scheduler does not start them again. On Windows it also closes the
Syre app window.

## How it works

`internal/tray` is the shared core. The platform shells only draw the menu that
`tray.BuildMenu` returns, and report clicks.

- **Launch**: `syre serve` (once listening) and `syred run` call `tray.Launch`, which starts
  `<binary> tray` detached when there is a desktop session (macOS: the Aqua session;
  Linux: a session bus; Windows: not session 0), the home is the default one (never a
  development or test home), and `SYRE_NO_TRAY` is not 1. Under a systemd user unit it
  starts in its own scope (`systemd-run --user --scope`), and on Windows it breaks away from
  the task's job, so it outlives the process that started it.
- **One icon per home**: the tray process holds `<home>/run/tray.lock` (flock /
  LockFileEx). A second launch exits at once.
- **Lifetime**: it exits about 30 s after neither the hub nor syred of the home runs (the
  margin covers an update's restart). When an update replaces its binary, it hands over to
  a tray on the new one.
- **Status**: the menu shows `syre tray-status --json` (the fleet, from this machine's hub,
  with each machine's smoothed load and active sessions, plus a pending update) or `syred
  tray-status --json` (this machine's link state file: the hub link, load computed from its
  latest vitals, active sessions). It is refreshed every 10 s and when the menu opens. The tray itself
  holds no credentials.
- **Actions**: `syre open [--path /settings | /updates | /fleet/<sid>]`. The path reaches the
  app as `syre://open<path>` (Syre.app), through a short-lived file the running app takes
  when asked to show itself (Windows, Linux), or as `?next=` on the sign-in link (a starting
  app, a browser). Only those paths are honoured.

## Shells

- **macOS**: a prebuilt universal Objective-C helper (`internal/tray/mactray`, `make
  mac-tray`, embedded in syre and syred, both still built without cgo) runs as an
  accessory app (no Dock icon) with a template image, and talks JSON lines with the Go side
  over stdin and stdout.
- **Windows**: pure Go Win32, a message-only window and `Shell_NotifyIcon`. The icon is the
  crown in white on a dark taskbar and black on a light one, and follows theme changes. The
  menu is a `TrackPopupMenu`, the confirmation a `MessageBoxW`. The WebView2 app has no
  tray icon of its own.
- **Linux**: pure Go D-Bus, `org.kde.StatusNotifierItem` with a `com.canonical.dbusmenu`
  menu (`godbus/dbus/v5`). It re-registers when the panel restarts, and exits quietly
  without a StatusNotifierWatcher. The icon is a symbolic SVG in `IconThemePath` (panels
  recolour it) with an ARGB pixmap as the fallback. Quit asks with zenity or kdialog;
  without either, the confirmation is a submenu item.

The icons are drawn at run time from the crown's two paths (`tray.Crown`; the same paths
as `web/public/crown.svg`, kept as `internal/setup/assets/crown-template.svg`).
