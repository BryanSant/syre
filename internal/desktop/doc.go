// Package desktop is the part of Syre's desktop app (SYR-MAZXQ) that every platform
// shares: the sign-in link the app loads, which navigations stay in its window, the
// JSON messages between the page and the app, the script the app injects, and the
// fallback when no web view can start.
//
// The app shows the hub's web UI in the web engine the OS ships: WKWebView on macOS
// (internal/setup/maclauncher/launcher.m), WebView2 on Windows (syre app) and WebKitGTK
// on Linux (cmd/syre-app). docs/design/desktop-app.md describes the contract.
package desktop
