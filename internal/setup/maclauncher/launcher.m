// Syre.app's executable: the desktop app on macOS (SYR-MAZXQ, docs/design/desktop-app.md).
// `syre setup` writes the prebuilt universal binary beside this file (syre-launcher,
// embedded in syre) to Syre.app/Contents/MacOS. Rebuild it on a Mac with
// `make mac-launcher` after changing this file.
//
// It shows the hub's web UI in its own window, in WKWebView, signed in with the link
// `syre open --json` prints (that also starts the hub and syred when needed). The window
// only ever shows the hub's origin:
//   - other http(s) and mailto links open in the default browser;
//   - syre:// (the signed-out page's Sign in button) signs the window in again;
//     syre://open/<path> (the tray, `syre open --path`) also opens <path> in the window,
//     for the few deep links that exist (/updates, /settings);
//   - anything else is dropped.
// The page talks to the app through the "syre" script message handler: native
// notifications, the notification permission, and opening links outside. A
// notification click brings the window forward on that session.
//
// Closing the window hides it: the app keeps running with its page connected, so
// notifications still arrive. Cmd+Q quits. A launch, a Dock click or a syre:// URL
// (an Apple Event: the URL is never read) shows the window.
//
// The window has no visible title bar (SYR-JZ082): the web view fills it, the traffic
// lights sit over the page's 48px top bar, and the page asks the app to drag or zoom the
// window when the bar's empty space is pressed (windowDrag, windowDoubleClick).
//
// The syre it runs is Info.plist's SyreExecutable (a package manager's stable path) or,
// without one, the syre beside this executable.

#import <Cocoa/Cocoa.h>
#import <UserNotifications/UserNotifications.h>
#import <WebKit/WebKit.h>

static NSString *const kHandler = @"syre";
static const NSUInteger kMaxTitle = 200, kMaxBody = 1000, kMaxTag = 200, kMaxURL = 2048;
// The page's top bar is this many CSS pixels tall until the page says otherwise
// (titleBarHeight: it follows the font size); the traffic lights are centered in it.
static const CGFloat kTitleBarHeight = 39;
// Points from the window's left edge to the close button, and from the zoom button to
// the page content beside it.
static const CGFloat kLightsLeft = 18, kLightsGap = 14;

typedef NS_ENUM(NSInteger, SyreAction) { SyreStay, SyreExternal, SyreLauncher, SyreIgnore };

static NSString *Clip(id v, NSUInteger n) {
  if (![v isKindOfClass:[NSString class]]) return @"";
  NSString *s = v;
  if (s.length <= n) return s;
  NSRange r = [s rangeOfComposedCharacterSequencesForRange:NSMakeRange(0, n)];
  return [[s substringWithRange:NSMakeRange(0, MIN(r.length, n))] stringByAppendingString:@"…"];
}

// A path in the app: "/work/t-1", never "//host" or a URL.
static BOOL IsAppPath(id v) {
  if (![v isKindOfClass:[NSString class]]) return NO;
  NSString *p = v;
  return p.length > 0 && p.length <= kMaxURL && [p hasPrefix:@"/"] && ![p hasPrefix:@"//"] &&
         [p rangeOfCharacterFromSet:[NSCharacterSet characterSetWithCharactersInString:@"\\\r\n"]].location == NSNotFound;
}

static NSString *PortOf(NSString *scheme, NSNumber *port) {
  if (port) return [NSString stringWithFormat:@"%@", port];
  return [scheme.lowercaseString isEqualToString:@"https"] ? @"443" : @"80";
}

static BOOL IsSpellingMenuItem(NSMenuItem *item) {
  NSString *ident = item.identifier;
  return [ident isEqualToString:@"WKMenuItemIdentifierSpellingGuess"] ||
         [ident isEqualToString:@"WKMenuItemIdentifierNoGuessesFound"] ||
         [ident isEqualToString:@"WKMenuItemIdentifierIgnoreSpelling"] ||
         [ident isEqualToString:@"WKMenuItemIdentifierLearnSpelling"];
}

@interface SyreWebView : WKWebView
@end

@implementation SyreWebView
- (void)willOpenMenu:(NSMenu *)menu withEvent:(NSEvent *)event {
  // Suppress built-in browser context menu items; keep only spelling fixes on
  // misspelled words and ask the page to open Syre's HTML edit menu otherwise.
  // When Web Inspector is enabled (`defaults write dev.syre.app inspectable -bool YES`),
  // Option+Right-Click keeps only "Inspect Element".
  BOOL keepInspect = NO;
  if (@available(macOS 13.3, *)) {
    keepInspect = self.inspectable && ((event.modifierFlags & NSEventModifierFlagOption) != 0);
  }
  if (keepInspect) {
    for (NSInteger i = menu.numberOfItems - 1; i >= 0; i--) {
      NSMenuItem *item = [menu itemAtIndex:i];
      if (![item.identifier isEqualToString:@"WKMenuItemIdentifierInspectElement"]) {
        [menu removeItemAtIndex:i];
      }
    }
    return;
  }

  NSInteger count = menu.numberOfItems;
  NSMutableIndexSet *keep = [NSMutableIndexSet indexSet];
  BOOL seenSpelling = NO;
  NSInteger pendingSep = NSNotFound;
  for (NSInteger i = 0; i < count; i++) {
    NSMenuItem *item = [menu itemAtIndex:i];
    if (IsSpellingMenuItem(item)) {
      if (pendingSep != NSNotFound) {
        [keep addIndex:(NSUInteger)pendingSep];
        pendingSep = NSNotFound;
      }
      [keep addIndex:(NSUInteger)i];
      seenSpelling = YES;
    } else if (item.isSeparatorItem) {
      if (seenSpelling && pendingSep == NSNotFound) {
        pendingSep = i;
      }
    }
  }

  if (!seenSpelling) {
    [menu removeAllItems];
    dispatch_async(dispatch_get_main_queue(), ^{
      [self evaluateJavaScript:
                @"window.dispatchEvent(new CustomEvent('syrehost', { detail: { type: 'contextMenuFallback' } }));"
             completionHandler:nil];
    });
    return;
  }

  for (NSInteger i = count - 1; i >= 0; i--) {
    if (![keep containsIndex:(NSUInteger)i]) {
      [menu removeItemAtIndex:i];
    }
  }
}

// Forward native Finder file/folder drop paths to the page as a "fileDrop" syrehost event
// (SYR-7Z8RR) before letting WebKit deliver the normal DOM drop event.
- (BOOL)performDragOperation:(id<NSDraggingInfo>)sender {
  NSPasteboard *pb = [sender draggingPasteboard];
  NSArray<NSURL *> *urls = [pb readObjectsForClasses:@[ [NSURL class] ]
                                             options:@{NSPasteboardURLReadingFileURLsOnlyKey : @YES}];
  if (urls.count > 0) {
    NSMutableArray<NSString *> *paths = [NSMutableArray arrayWithCapacity:MIN(urls.count, 32)];
    for (NSURL *u in urls) {
      if (u.isFileURL && u.path.length > 0 && u.path.length <= 4096) {
        [paths addObject:u.path];
        if (paths.count >= 32) break;
      }
    }
    if (paths.count > 0) {
      NSData *json = [NSJSONSerialization dataWithJSONObject:@{@"type" : @"fileDrop", @"paths" : paths}
                                                     options:0
                                                       error:nil];
      if (json) {
        NSString *s = [[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding];
        NSString *js = [NSString stringWithFormat:@"window.dispatchEvent(new CustomEvent('syrehost', { detail: %@ }));", s];
        [self evaluateJavaScript:js completionHandler:nil];
      }
    }
  }
  return [super performDragOperation:sender];
}
@end

@interface SyreApp : NSObject <NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate,
                               WKScriptMessageHandler, UNUserNotificationCenterDelegate>
@property(nonatomic) NSWindow *window;
@property(nonatomic) WKWebView *web;
// The hub's origin ("http://127.0.0.1:8420"), from syre open --json.
@property(nonatomic, copy) NSString *origin;
@property(nonatomic) BOOL signingIn;
// A page of the hub has loaded (else the window shows a status page).
@property(nonatomic) BOOL loaded;
// A notification clicked before the hub's page loaded.
@property(nonatomic, copy) NSString *pendingOpen;
@property(nonatomic) id<NSObject> activity;
// The window is in full screen: no traffic lights over the page.
@property(nonatomic) BOOL fullScreen;
// The page's top bar height in CSS pixels.
@property(nonatomic) CGFloat barHeight;
@end

@implementation SyreApp

- (NSString *)syre {
  NSString *p = [[NSBundle mainBundle] objectForInfoDictionaryKey:@"SyreExecutable"];
  if ([p isKindOfClass:[NSString class]] && p.length > 0) return p;
  NSString *dir = [[[NSBundle mainBundle] executablePath] stringByDeletingLastPathComponent];
  return [dir stringByAppendingPathComponent:@"syre"];
}

- (NSString *)version {
  NSString *v = [[NSBundle mainBundle] objectForInfoDictionaryKey:@"CFBundleShortVersionString"];
  return [v isKindOfClass:[NSString class]] ? v : @"0";
}

// A deterministic build fingerprint combining the bundle version with the installed syre
// binary's size and mtime, so upgrades and local dev rebuilds purge cached WebKit assets.
- (NSString *)cacheEpoch {
  NSString *v = [self version];
  NSString *syre = [[self syre] stringByResolvingSymlinksInPath];
  NSDictionary<NSFileAttributeKey, id> *attrs = [[NSFileManager defaultManager] attributesOfItemAtPath:syre error:nil];
  if (attrs) {
    unsigned long long size = [attrs[NSFileSize] unsignedLongLongValue];
    NSDate *mtime = attrs[NSFileModificationDate];
    long long ns = mtime ? (long long)llround(mtime.timeIntervalSince1970 * 1e9) : 0;
    return [NSString stringWithFormat:@"%@:%llu:%lld", v, size, ns];
  }
  return v;
}

// Removes HTTP/memory/offline/SW caches from WKWebsiteDataStore while preserving cookies,
// localStorage, and IndexedDB.
- (void)clearWebCacheWithCompletion:(void (^)(void))done {
  NSSet<NSString *> *types = [NSSet setWithArray:@[
    WKWebsiteDataTypeDiskCache,
    WKWebsiteDataTypeMemoryCache,
    WKWebsiteDataTypeOfflineWebApplicationCache,
    WKWebsiteDataTypeServiceWorkerRegistrations,
  ]];
  [[WKWebsiteDataStore defaultDataStore] removeDataOfTypes:types
                                             modifiedSince:[NSDate distantPast]
                                         completionHandler:^{
                                           if (done) done();
                                         }];
}

// desktop.InjectScript("macos", "webkit", version) plus titleBar: the page draws the
// title bar and leaves insetLeft CSS pixels for the traffic lights.
- (NSString *)injectScript {
  NSDictionary *info = @{
    @"bridge" : @"webkit",
    @"platform" : @"macos",
    @"version" : [self version],
    @"titleBar" : @{@"style" : @"overlay", @"insetLeft" : @([self lightsInset])},
    @"spellCheckMenu" : @YES,
  };
  NSData *json = [NSJSONSerialization dataWithJSONObject:info options:NSJSONWritingSortedKeys error:nil];
  NSString *s = [[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding];
  return [NSString stringWithFormat:@"if (window.top === window) { Object.defineProperty(window, '__syreHost', "
                                    @"{ value: Object.freeze(%@), configurable: false, writable: false }); }",
                                    s];
}

#pragma mark Launch

- (void)applicationWillFinishLaunching:(NSNotification *)n {
  [[NSAppleEventManager sharedAppleEventManager] setEventHandler:self
                                                     andSelector:@selector(getURL:reply:)
                                                   forEventClass:kInternetEventClass
                                                      andEventID:kAEGetURL];
  // Set before launch finishes: a click on a notification can be what launched the app.
  [UNUserNotificationCenter currentNotificationCenter].delegate = self;
}

- (void)applicationDidFinishLaunching:(NSNotification *)n {
  [self buildMenu];
  [self buildWindow];
  // The page must keep its socket while the window is hidden: no App Nap.
  self.activity = [[NSProcessInfo processInfo] beginActivityWithOptions:NSActivityUserInitiatedAllowingIdleSystemSleep
                                                                 reason:@"Syre shows notifications from the hub"];
  [self showWindow];
  [self signIn];
}

// DeepLinkPath is the in-app path of syre://open/<path> for the deep links the tray and
// `syre open --path` use; nil for any other URL (which only shows the window).
static NSString *DeepLinkPath(NSString *raw) {
  NSURL *u = [NSURL URLWithString:raw ?: @""];
  if (![u.scheme.lowercaseString isEqualToString:@"syre"] || ![u.host.lowercaseString isEqualToString:@"open"]) return nil;
  NSString *p = u.path ?: @"";
  for (NSString *allowed in @[ @"/updates", @"/settings" ]) {
    if ([p isEqualToString:allowed]) return p;
  }
  if ([p hasPrefix:@"/fleet/"] && p.length < 64 && IsAppPath(p)) return p;
  return nil;
}

- (void)getURL:(NSAppleEventDescriptor *)event reply:(NSAppleEventDescriptor *)reply {
  // syre://… from a browser or the tray: only the allowed deep links are read.
  NSString *path = DeepLinkPath([[event paramDescriptorForKeyword:keyDirectObject] stringValue]);
  if (path) {
    [self openAppPath:path];
    return;
  }
  [self showWindow];
  if (!self.loaded) [self signIn];
}

// openAppPath shows the window on an in-app path (once the page has loaded).
- (void)openAppPath:(NSString *)path {
  [self showWindow];
  if (self.loaded) {
    [self sendEvent:@{@"type" : @"open", @"url" : path}];
  } else {
    self.pendingOpen = path;
    [self signIn];
  }
}

- (void)checkForUpdates:(id)sender {
  [self openAppPath:@"/updates"];
}

- (void)openSettings:(id)sender {
  [self openAppPath:@"/settings"];
}

- (BOOL)applicationShouldHandleReopen:(NSApplication *)app hasVisibleWindows:(BOOL)visible {
  [self showWindow];
  return NO;
}

- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication *)app {
  return NO;
}

#pragma mark Title bar

- (CGFloat)zoomFactor {
  if (@available(macOS 11.0, *)) return self.web ? self.web.pageZoom : 1.0;
  return 1.0;
}

- (NSArray<NSButton *> *)lights {
  NSButton *c = [self.window standardWindowButton:NSWindowCloseButton];
  NSButton *m = [self.window standardWindowButton:NSWindowMiniaturizeButton];
  NSButton *z = [self.window standardWindowButton:NSWindowZoomButton];
  return (c && m && z) ? @[ c, m, z ] : @[];
}

// The CSS pixels the page leaves at its top bar's left for the traffic lights.
- (CGFloat)lightsInset {
  NSArray<NSButton *> *b = [self lights];
  CGFloat right = b.count ? NSMaxX(b.lastObject.frame) : 70;
  return ceil((right + kLightsGap) / [self zoomFactor]);
}

// Centers the traffic lights in the page's top bar, whose height in points follows
// the page zoom. AppKit puts them back at its own spot on some window changes, so
// this runs after each (as Electron does). The titlebar container is the buttons'
// grandparent; it only draws them, clicks elsewhere in it reach the web view.
- (void)layoutLights {
  NSArray<NSButton *> *b = [self lights];
  if (b.count != 3 || self.fullScreen) return;
  NSView *container = b[0].superview.superview;
  if (!container) return;
  CGFloat h = round((self.barHeight > 0 ? self.barHeight : kTitleBarHeight) * [self zoomFactor]);
  NSRect cf = container.frame;
  cf.size.height = h;
  cf.origin.y = NSHeight(self.window.frame) - h;
  container.frame = cf;
  CGFloat w = NSWidth(b[0].frame);
  CGFloat gap = NSMinX(b[1].frame) - NSMaxX(b[0].frame);
  if (gap <= 0 || gap > 20) gap = 6;
  for (NSUInteger i = 0; i < 3; i++) {
    NSRect f = b[i].frame;
    f.origin.x = kLightsLeft + i * (w + gap);
    f.origin.y = round((h - NSHeight(f)) / 2);
    b[i].frame = f;
  }
}

// Tells the page where the traffic lights are and whether the window is full screen.
- (void)sendWindowState {
  [self sendEvent:@{
    @"type" : @"window",
    @"fullScreen" : @(self.fullScreen),
    @"insetLeft" : @(self.fullScreen ? 0 : [self lightsInset]),
  }];
}

- (void)windowDidResize:(NSNotification *)n {
  [self layoutLights];
}

- (void)windowDidBecomeKey:(NSNotification *)n {
  [self layoutLights];
}

- (void)windowWillEnterFullScreen:(NSNotification *)n {
  self.fullScreen = YES;
  [self sendWindowState];
}

- (void)windowDidExitFullScreen:(NSNotification *)n {
  self.fullScreen = NO;
  [self layoutLights];
  [self sendWindowState];
}

// The page's top bar was pressed where it has no control: move the window with the
// mouse. The message arrives while the button is still down, so the current event is
// that press (or the drag it started).
- (void)dragWindow {
  NSEvent *e = NSApp.currentEvent;
  if (!e || self.fullScreen) return;
  switch (e.type) {
    case NSEventTypeLeftMouseDown:
    case NSEventTypeLeftMouseDragged:
      [self.window performWindowDragWithEvent:e];
      break;
    default:
      break;
  }
}

// A double click on the top bar does what System Settings says (Desktop & Dock,
// "Double-click a window's title bar to"): zoom, minimize or nothing.
- (void)titleBarDoubleClick {
  NSString *action = [[NSUserDefaults standardUserDefaults] stringForKey:@"AppleActionOnDoubleClick"];
  if ([action isEqualToString:@"None"]) return;
  if ([action isEqualToString:@"Minimize"]) {
    [self.window performMiniaturize:nil];
  } else if (!self.fullScreen) {
    [self.window performZoom:nil];
  }
}

- (BOOL)windowShouldClose:(NSWindow *)w {
  [w orderOut:nil];
  return NO;
}

- (void)showWindow {
  [self.window makeKeyAndOrderFront:nil];
  [NSApp activateIgnoringOtherApps:YES];
}

#pragma mark Window

- (void)buildWindow {
  NSRect frame = NSMakeRect(0, 0, 1280, 820);
  self.window = [[NSWindow alloc]
      initWithContentRect:frame
                styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable | NSWindowStyleMaskMiniaturizable |
                          NSWindowStyleMaskResizable | NSWindowStyleMaskFullSizeContentView
                  backing:NSBackingStoreBuffered
                    defer:NO];
  self.window.title = @"Syre"; // the Window menu and Mission Control still show it
  self.window.titlebarAppearsTransparent = YES;
  self.window.titleVisibility = NSWindowTitleHidden;
  self.window.minSize = NSMakeSize(720, 480);
  self.window.releasedWhenClosed = NO;
  self.window.delegate = self;
  self.window.tabbingMode = NSWindowTabbingModeDisallowed;
  self.window.backgroundColor = [NSColor colorWithSRGBRed:0x11 / 255.0 green:0x12 / 255.0 blue:0x14 / 255.0 alpha:1];
  [self.window center];
  if (![self.window setFrameUsingName:@"SyreMain"]) {
    NSScreen *screen = self.window.screen ?: [NSScreen mainScreen];
    if (screen) {
      [self.window setFrame:screen.visibleFrame display:NO];
    }
  }
  [self.window setFrameAutosaveName:@"SyreMain"];
  [self layoutLights]; // before injectScript reads where the buttons are

  WKWebViewConfiguration *cfg = [[WKWebViewConfiguration alloc] init];
  cfg.websiteDataStore = [WKWebsiteDataStore defaultDataStore];
  cfg.applicationNameForUserAgent = [@"SyreDesktop/" stringByAppendingString:[self version]];
  WKUserContentController *ucc = [[WKUserContentController alloc] init];
  [ucc addUserScript:[[WKUserScript alloc] initWithSource:[self injectScript]
                                            injectionTime:WKUserScriptInjectionTimeAtDocumentStart
                                         forMainFrameOnly:YES]];
  [ucc addScriptMessageHandler:self name:kHandler];
  cfg.userContentController = ucc;
  if (@available(macOS 15.0, *)) {
    // No Apple Intelligence Writing Tools button over selected text, nor its menu items.
    // The SDK declares writingToolsBehavior only for a macOS 15 deployment target, so set
    // it through KVC; it is read once, when the web view is created below.
    if ([cfg respondsToSelector:@selector(setWritingToolsBehavior:)]) {
      [cfg setValue:@(NSWritingToolsBehaviorNone) forKey:@"writingToolsBehavior"];
    }
  }

  self.web = [[SyreWebView alloc] initWithFrame:frame configuration:cfg];
  self.web.navigationDelegate = self;
  self.web.UIDelegate = self;
  self.web.allowsBackForwardNavigationGestures = NO;
  self.web.allowsMagnification = NO;
  self.web.allowsLinkPreview = NO;
  self.web.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
  if (@available(macOS 13.3, *)) {
    // `defaults write dev.syre.app inspectable -bool YES` turns on the Web Inspector.
    self.web.inspectable = [[NSUserDefaults standardUserDefaults] boolForKey:@"inspectable"];
  }
  self.window.contentView = self.web;
  [self layoutLights];
}

- (void)showStatus:(NSString *)title detail:(NSString *)detail retry:(BOOL)retry {
  NSString *(^esc)(NSString *) = ^NSString *(NSString *s) {
    s = [s stringByReplacingOccurrencesOfString:@"&" withString:@"&amp;"];
    s = [s stringByReplacingOccurrencesOfString:@"<" withString:@"&lt;"];
    return [s stringByReplacingOccurrencesOfString:@">" withString:@"&gt;"];
  };
  NSString *html = [NSString
      stringWithFormat:
          @"<!doctype html><meta charset=utf-8><style>html,body{height:100%%;margin:0;background:#111214;color:#ececed;"
          @"font:14px -apple-system,system-ui,sans-serif}main{height:100%%;display:flex;flex-direction:column;"
          @"align-items:center;justify-content:center;gap:10px;padding:0 32px;text-align:center}"
          @"p{color:#8e9098;max-width:560px;white-space:pre-wrap;margin:0}a{color:#ececed;background:#26282e;"
          @"padding:8px 16px;border-radius:8px;text-decoration:none;margin-top:8px}"
          @"#bar{position:fixed;top:0;left:0;right:0;height:39px}</style>"
          @"<div id=bar></div><script>document.getElementById('bar').addEventListener('mousedown',function(e){"
          @"if(e.button===0)window.webkit.messageHandlers.syre.postMessage(JSON.stringify({type:e.detail===2?"
          @"'windowDoubleClick':'windowDrag'}))})</script><main><h1 "
          @"style='font-size:16px;font-weight:600;margin:0'>%@</h1><p>%@</p>%@</main>",
          esc(title), esc(detail ?: @""), retry ? @"<a href='syre://open'>Try again</a>" : @""];
  self.loaded = NO;
  [self.web loadHTMLString:html baseURL:nil];
}

#pragma mark Sign-in

// Runs `syre open --json` (it starts the hub and syred when needed) and loads its link.
- (void)signIn {
  if (self.signingIn) return;
  self.signingIn = YES;
  if (!self.loaded) [self showStatus:@"Starting Syre…" detail:nil retry:NO];
  NSString *syre = [self syre];
  dispatch_async(dispatch_get_global_queue(QOS_CLASS_USER_INITIATED, 0), ^{
    NSString *err = nil;
    NSURL *link = nil;
    NSString *origin = nil;
    NSTask *t = [[NSTask alloc] init];
    t.executableURL = [NSURL fileURLWithPath:syre];
    t.arguments = @[ @"open", @"--json" ];
    NSMutableDictionary *env = [[[NSProcessInfo processInfo] environment] mutableCopy];
    env[@"SYRE_APP"] = @"1";
    t.environment = env;
    NSPipe *outPipe = [NSPipe pipe], *errPipe = [NSPipe pipe];
    t.standardOutput = outPipe;
    t.standardError = errPipe;
    t.standardInput = [NSFileHandle fileHandleWithNullDevice];
    NSError *launchErr = nil;
    if (![t launchAndReturnError:&launchErr]) {
      err = [NSString stringWithFormat:@"Could not run %@: %@", syre, launchErr.localizedDescription];
    } else {
      NSData *out = [outPipe.fileHandleForReading readDataToEndOfFile];
      NSData *errData = [errPipe.fileHandleForReading readDataToEndOfFile];
      [t waitUntilExit];
      NSString *outS = [[NSString alloc] initWithData:out encoding:NSUTF8StringEncoding] ?: @"";
      for (NSString *line in [[outS componentsSeparatedByString:@"\n"] reverseObjectEnumerator]) {
        NSData *d = [line dataUsingEncoding:NSUTF8StringEncoding];
        id obj = d.length ? [NSJSONSerialization JSONObjectWithData:d options:0 error:nil] : nil;
        if (![obj isKindOfClass:[NSDictionary class]] || ![obj[@"url"] isKindOfClass:[NSString class]]) continue;
        NSURL *u = [NSURL URLWithString:obj[@"url"]];
        NSString *o = [obj[@"origin"] isKindOfClass:[NSString class]] ? obj[@"origin"] : nil;
        NSString *uo = u.host ? [NSString stringWithFormat:@"%@://%@%@", u.scheme.lowercaseString, u.host.lowercaseString,
                                                           u.port ? [NSString stringWithFormat:@":%@", u.port] : @""]
                              : nil;
        if (u && uo && (!o || [o isEqualToString:uo])) {
          link = u;
          origin = uo;
        }
        break;
      }
      if (!link) {
        NSString *e = [[[NSString alloc] initWithData:errData encoding:NSUTF8StringEncoding]
            stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
        err = e.length ? e : [NSString stringWithFormat:@"syre open exited with status %d", t.terminationStatus];
      }
    }
    dispatch_async(dispatch_get_main_queue(), ^{
      self.signingIn = NO;
      if (link) {
        self.origin = origin;
        NSURLRequest *req = [NSURLRequest requestWithURL:link
                                             cachePolicy:NSURLRequestReloadIgnoringLocalCacheData
                                         timeoutInterval:60.0];
        NSString *epoch = [self cacheEpoch];
        NSUserDefaults *defs = [NSUserDefaults standardUserDefaults];
        NSString *prev = [defs stringForKey:@"SyreCacheEpoch"];
        if (![prev isEqualToString:epoch]) {
          NSLog(@"syre-launcher: purging WKWebView cache for build %@", epoch);
          [self clearWebCacheWithCompletion:^{
            [defs setObject:epoch forKey:@"SyreCacheEpoch"];
            [self.web loadRequest:req];
          }];
        } else {
          [self.web loadRequest:req];
        }
      } else {
        NSLog(@"syre-launcher: %@", err);
        [self showStatus:@"Syre didn't start" detail:err retry:YES];
      }
    });
  });
}

#pragma mark Navigation policy (desktop.Decide)

- (BOOL)isHubURL:(NSURL *)u {
  if (!self.origin) return NO;
  NSURL *o = [NSURL URLWithString:self.origin];
  NSString *s = u.scheme.lowercaseString;
  if (!([s isEqualToString:@"http"] || [s isEqualToString:@"https"])) return NO;
  return [o.scheme caseInsensitiveCompare:u.scheme] == NSOrderedSame && u.host &&
         [o.host caseInsensitiveCompare:u.host] == NSOrderedSame &&
         [PortOf(o.scheme, o.port) isEqualToString:PortOf(u.scheme, u.port)];
}

- (SyreAction)decide:(NSURL *)u {
  NSString *scheme = u.scheme.lowercaseString;
  if (!scheme) return SyreIgnore;
  if ([scheme isEqualToString:@"about"]) {
    NSString *r = u.resourceSpecifier;
    return ([r isEqualToString:@"blank"] || [r isEqualToString:@"srcdoc"]) ? SyreStay : SyreIgnore;
  }
  if ([scheme isEqualToString:@"syre"]) return SyreLauncher;
  if ([self isHubURL:u]) return SyreStay;
  if ([scheme isEqualToString:@"mailto"]) return SyreExternal;
  if (([scheme isEqualToString:@"http"] || [scheme isEqualToString:@"https"]) && u.host.length) return SyreExternal;
  return SyreIgnore;
}

- (void)act:(SyreAction)a url:(NSURL *)u {
  switch (a) {
    case SyreExternal:
      [[NSWorkspace sharedWorkspace] openURL:u];
      break;
    case SyreLauncher:
      [self signIn];
      break;
    default:
      break;
  }
}

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationAction:(WKNavigationAction *)action
                    decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
  if (action.targetFrame && !action.targetFrame.isMainFrame) {
    decisionHandler(WKNavigationActionPolicyAllow); // subframes are not policed
    return;
  }
  NSURL *u = action.request.URL;
  SyreAction a = [self decide:u];
  if (a == SyreStay) {
    decisionHandler(WKNavigationActionPolicyAllow);
    return;
  }
  decisionHandler(WKNavigationActionPolicyCancel);
  [self act:a url:u];
}

// target=_blank and window.open: the app has one window.
- (WKWebView *)webView:(WKWebView *)webView
    createWebViewWithConfiguration:(WKWebViewConfiguration *)configuration
               forNavigationAction:(WKNavigationAction *)action
                    windowFeatures:(WKWindowFeatures *)windowFeatures {
  NSURL *u = action.request.URL;
  SyreAction a = [self decide:u];
  if (a == SyreStay && ![u.scheme.lowercaseString isEqualToString:@"about"]) {
    [webView loadRequest:action.request];
  } else {
    [self act:a url:u];
  }
  return nil;
}

// Pre-allow microphone capture for the hub's own origin so voice dictation works
// without a blocked browser site-settings error (macOS TCC still governs app access).
- (void)webView:(WKWebView *)webView
    requestMediaCapturePermissionForOrigin:(WKSecurityOrigin *)origin
                          initiatedByFrame:(WKFrameInfo *)frame
                                      type:(WKMediaCaptureType)type
                           decisionHandler:(void (^)(WKPermissionDecision))decisionHandler
    API_AVAILABLE(macos(12.0)) {
  if (type == WKMediaCaptureTypeMicrophone && [self isHubURL:frame.request.URL]) {
    decisionHandler(WKPermissionDecisionGrant);
    return;
  }
  decisionHandler(WKPermissionDecisionPrompt);
}

// Native NSAlert panels for window.alert / confirm / prompt so WKWebView never silently
// returns false if any page script falls back to browser dialogs.
- (void)webView:(WKWebView *)webView
    runJavaScriptAlertPanelWithMessage:(NSString *)message
                      initiatedByFrame:(WKFrameInfo *)frame
                     completionHandler:(void (^)(void))completionHandler {
  NSAlert *alert = [[NSAlert alloc] init];
  alert.messageText = @"Syre";
  alert.informativeText = message ?: @"";
  [alert addButtonWithTitle:@"OK"];
  if (self.window) {
    [alert beginSheetModalForWindow:self.window
                  completionHandler:^(__unused NSModalResponse r) {
                    completionHandler();
                  }];
  } else {
    [alert runModal];
    completionHandler();
  }
}

- (void)webView:(WKWebView *)webView
    runJavaScriptConfirmPanelWithMessage:(NSString *)message
                        initiatedByFrame:(WKFrameInfo *)frame
                       completionHandler:(void (^)(BOOL result))completionHandler {
  NSAlert *alert = [[NSAlert alloc] init];
  alert.messageText = @"Syre";
  alert.informativeText = message ?: @"";
  [alert addButtonWithTitle:@"OK"];
  [alert addButtonWithTitle:@"Cancel"];
  if (self.window) {
    [alert beginSheetModalForWindow:self.window
                  completionHandler:^(NSModalResponse r) {
                    completionHandler(r == NSAlertFirstButtonReturn);
                  }];
  } else {
    completionHandler([alert runModal] == NSAlertFirstButtonReturn);
  }
}

- (void)webView:(WKWebView *)webView
    runJavaScriptTextInputPanelWithPrompt:(NSString *)prompt
                              defaultText:(NSString *)defaultText
                         initiatedByFrame:(WKFrameInfo *)frame
                        completionHandler:(void (^)(NSString *result))completionHandler {
  NSAlert *alert = [[NSAlert alloc] init];
  alert.messageText = @"Syre";
  alert.informativeText = prompt ?: @"";
  [alert addButtonWithTitle:@"OK"];
  [alert addButtonWithTitle:@"Cancel"];
  NSTextField *input = [[NSTextField alloc] initWithFrame:NSMakeRect(0, 0, 260, 24)];
  input.stringValue = defaultText ?: @"";
  alert.accessoryView = input;
  if (self.window) {
    [alert beginSheetModalForWindow:self.window
                  completionHandler:^(NSModalResponse r) {
                    completionHandler(r == NSAlertFirstButtonReturn ? input.stringValue : nil);
                  }];
  } else {
    completionHandler([alert runModal] == NSAlertFirstButtonReturn ? input.stringValue : nil);
  }
}

- (void)webView:(WKWebView *)webView didFinishNavigation:(WKNavigation *)navigation {
  if (![self isHubURL:webView.URL]) return;
  self.loaded = YES;
  [self sendWindowState];
  if (self.pendingOpen) {
    [self sendEvent:@{@"type" : @"open", @"url" : self.pendingOpen}];
    self.pendingOpen = nil;
  }
}

- (void)webView:(WKWebView *)webView
    didFailProvisionalNavigation:(WKNavigation *)navigation
                       withError:(NSError *)error {
  // A navigation the policy cancelled is not a failure.
  if ([error.domain isEqualToString:NSURLErrorDomain] && error.code == NSURLErrorCancelled) return;
  if ([error.domain isEqualToString:@"WebKitErrorDomain"] && error.code == 102) return;
  [self showStatus:@"Syre isn't answering" detail:error.localizedDescription retry:YES];
}

- (void)webViewWebContentProcessDidTerminate:(WKWebView *)webView {
  if (self.loaded) [webView reload];
  else [self signIn];
}

#pragma mark Page messages (desktop.ParseMessage)

- (void)userContentController:(WKUserContentController *)ucc didReceiveScriptMessage:(WKScriptMessage *)message {
  if (![message.name isEqualToString:kHandler] || !message.frameInfo.isMainFrame) return;
  // Moving the window is harmless, and the status page (no origin) needs it too; the
  // main frame only ever shows the hub, that page or about:blank.
  NSString *wtype = [message.body isKindOfClass:[NSString class]] ? [self windowMessageType:message.body] : nil;
  if ([wtype isEqualToString:@"windowDrag"]) {
    [self dragWindow];
    return;
  }
  if ([wtype isEqualToString:@"windowDoubleClick"]) {
    [self titleBarDoubleClick];
    return;
  }
  WKSecurityOrigin *so = message.frameInfo.securityOrigin;
  NSURL *o = self.origin ? [NSURL URLWithString:self.origin] : nil;
  NSString *soPort = so.port ? [NSString stringWithFormat:@"%ld", (long)so.port] : PortOf(so.protocol, nil);
  if (!o || [so.protocol caseInsensitiveCompare:o.scheme] != NSOrderedSame ||
      [so.host caseInsensitiveCompare:o.host] != NSOrderedSame || ![soPort isEqualToString:PortOf(o.scheme, o.port)])
    return; // only the hub's own page
  if (![message.body isKindOfClass:[NSString class]]) return;
  NSData *d = [message.body dataUsingEncoding:NSUTF8StringEncoding];
  NSDictionary *m = d ? [NSJSONSerialization JSONObjectWithData:d options:0 error:nil] : nil;
  if (![m isKindOfClass:[NSDictionary class]] || ![m[@"type"] isKindOfClass:[NSString class]]) return;
  NSString *type = m[@"type"];
  id ident = [m[@"id"] isKindOfClass:[NSNumber class]] ? m[@"id"] : @0;
  if ([type isEqualToString:@"notify"]) {
    [self notify:m];
  } else if ([type isEqualToString:@"permission"]) {
    [self answerPermission:ident];
  } else if ([type isEqualToString:@"requestPermission"]) {
    UNAuthorizationOptions opts = UNAuthorizationOptionAlert | UNAuthorizationOptionSound | UNAuthorizationOptionBadge;
    [[UNUserNotificationCenter currentNotificationCenter]
        requestAuthorizationWithOptions:opts
                      completionHandler:^(BOOL granted, NSError *error) {
                        if (error) NSLog(@"syre-launcher: notifications: %@", error);
                        [self answerPermission:ident];
                      }];
  } else if ([type isEqualToString:@"titleBarHeight"]) {
    double h = [m[@"height"] isKindOfClass:[NSNumber class]] ? [m[@"height"] doubleValue] : 0;
    if (h >= 20 && h <= 120 && h != self.barHeight) {
      self.barHeight = h;
      [self layoutLights];
    }
  } else if ([type isEqualToString:@"openExternal"]) {
    NSString *s = [m[@"url"] isKindOfClass:[NSString class]] ? m[@"url"] : @"";
    NSURL *u = s.length <= kMaxURL ? [NSURL URLWithString:s] : nil;
    if (u && [self decide:u] == SyreExternal && ![self isHubURL:u]) [[NSWorkspace sharedWorkspace] openURL:u];
  } else if ([type isEqualToString:@"paste"]) {
    [NSApp sendAction:@selector(paste:) to:nil from:nil];
  } else if ([type isEqualToString:@"hardReload"]) {
    NSLog(@"syre-launcher: hard reloading page (clearing WKWebView cache)");
    [self clearWebCacheWithCompletion:^{
      [self.web reloadFromOrigin];
    }];
  }
}

- (NSString *)windowMessageType:(NSString *)body {
  if (body.length > 64) return nil;
  NSData *d = [body dataUsingEncoding:NSUTF8StringEncoding];
  NSDictionary *m = d ? [NSJSONSerialization JSONObjectWithData:d options:0 error:nil] : nil;
  if (![m isKindOfClass:[NSDictionary class]] || ![m[@"type"] isKindOfClass:[NSString class]]) return nil;
  return m[@"type"];
}

- (void)notify:(NSDictionary *)m {
  NSString *title = Clip(m[@"title"], kMaxTitle);
  if (!title.length) return;
  UNMutableNotificationContent *c = [[UNMutableNotificationContent alloc] init];
  c.title = title;
  c.body = Clip(m[@"body"], kMaxBody);
  c.sound = [UNNotificationSound defaultSound];
  c.userInfo = @{@"url" : IsAppPath(m[@"url"]) ? m[@"url"] : @"/"};
  NSString *tag = Clip(m[@"tag"], kMaxTag);
  // The same tag replaces the earlier notification.
  NSString *ident = tag.length ? tag : [[NSUUID UUID] UUIDString];
  UNNotificationRequest *r = [UNNotificationRequest requestWithIdentifier:ident content:c trigger:nil];
  [[UNUserNotificationCenter currentNotificationCenter] addNotificationRequest:r
                                                         withCompletionHandler:^(NSError *error) {
                                                           if (error) NSLog(@"syre-launcher: notify: %@", error);
                                                         }];
}

- (void)answerPermission:(id)ident {
  [[UNUserNotificationCenter currentNotificationCenter] getNotificationSettingsWithCompletionHandler:^(
                                                            UNNotificationSettings *s) {
    NSString *state = @"default";
    switch (s.authorizationStatus) {
      case UNAuthorizationStatusAuthorized:
      case UNAuthorizationStatusProvisional:
        state = @"granted";
        break;
      case UNAuthorizationStatusDenied:
        state = @"denied";
        break;
      default:
        break;
    }
    dispatch_async(dispatch_get_main_queue(), ^{
      [self sendEvent:@{@"type" : @"permission", @"id" : ident, @"state" : state}];
    });
  }];
}

// desktop.EventScript: a "syrehost" CustomEvent on window.
- (void)sendEvent:(NSDictionary *)detail {
  NSData *json = [NSJSONSerialization dataWithJSONObject:detail options:0 error:nil];
  if (!json) return;
  NSString *s = [[NSString alloc] initWithData:json encoding:NSUTF8StringEncoding];
  [self.web evaluateJavaScript:[NSString stringWithFormat:@"window.dispatchEvent(new CustomEvent('syrehost', "
                                                          @"{ detail: %@ }));",
                                                          s]
             completionHandler:nil];
}

#pragma mark Notifications

// Shown even while the app is in front: the page only asks when the alert is useful.
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
       willPresentNotification:(UNNotification *)notification
         withCompletionHandler:(void (^)(UNNotificationPresentationOptions))completionHandler {
  completionHandler(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionList |
                    UNNotificationPresentationOptionSound);
}

- (void)userNotificationCenter:(UNUserNotificationCenter *)center
    didReceiveNotificationResponse:(UNNotificationResponse *)response
             withCompletionHandler:(void (^)(void))completionHandler {
  id url = response.notification.request.content.userInfo[@"url"];
  NSString *path = IsAppPath(url) ? url : @"/";
  dispatch_async(dispatch_get_main_queue(), ^{
    [self showWindow];
    if (self.loaded) [self sendEvent:@{@"type" : @"open", @"url" : path}];
    else self.pendingOpen = path;
    completionHandler();
  });
}

#pragma mark Menu

- (void)reloadPage:(id)sender {
  if (self.loaded) [self.web reloadFromOrigin];
  else [self signIn];
}

- (void)zoomIn:(id)sender {
  if (@available(macOS 11.0, *)) self.web.pageZoom = MIN(self.web.pageZoom + 0.1, 3.0);
  [self zoomChanged];
}

- (void)zoomOut:(id)sender {
  if (@available(macOS 11.0, *)) self.web.pageZoom = MAX(self.web.pageZoom - 0.1, 0.5);
  [self zoomChanged];
}

- (void)actualSize:(id)sender {
  if (@available(macOS 11.0, *)) self.web.pageZoom = 1.0;
  [self zoomChanged];
}

// The top bar's height in points and the inset in CSS pixels both follow the zoom.
- (void)zoomChanged {
  [self layoutLights];
  [self sendWindowState];
}

static NSMenuItem *Item(NSString *title, SEL action, NSString *key, NSEventModifierFlags mods, id target) {
  NSMenuItem *i = [[NSMenuItem alloc] initWithTitle:title action:action keyEquivalent:key];
  if (mods) i.keyEquivalentModifierMask = mods;
  i.target = target;
  return i;
}

- (void)buildMenu {
  NSMenu *bar = [[NSMenu alloc] init];
  const NSEventModifierFlags cmd = NSEventModifierFlagCommand;

  NSMenu *app = [[NSMenu alloc] initWithTitle:@"Syre"];
  [app addItem:Item(@"About Syre", @selector(orderFrontStandardAboutPanel:), @"", 0, NSApp)];
  [app addItem:Item(@"Check for Updates…", @selector(checkForUpdates:), @"", 0, self)];
  [app addItem:[NSMenuItem separatorItem]];
  [app addItem:Item(@"Settings…", @selector(openSettings:), @",", cmd, self)];
  [app addItem:[NSMenuItem separatorItem]];
  [app addItem:Item(@"Hide Syre", @selector(hide:), @"h", cmd, NSApp)];
  [app addItem:Item(@"Hide Others", @selector(hideOtherApplications:), @"h", cmd | NSEventModifierFlagOption, NSApp)];
  [app addItem:Item(@"Show All", @selector(unhideAllApplications:), @"", 0, NSApp)];
  [app addItem:[NSMenuItem separatorItem]];
  [app addItem:Item(@"Quit Syre", @selector(terminate:), @"q", cmd, NSApp)];

  NSMenu *edit = [[NSMenu alloc] initWithTitle:@"Edit"];
  [edit addItem:Item(@"Undo", @selector(undo:), @"z", cmd, nil)];
  [edit addItem:Item(@"Redo", @selector(redo:), @"z", cmd | NSEventModifierFlagShift, nil)];
  [edit addItem:[NSMenuItem separatorItem]];
  [edit addItem:Item(@"Cut", @selector(cut:), @"x", cmd, nil)];
  [edit addItem:Item(@"Copy", @selector(copy:), @"c", cmd, nil)];
  [edit addItem:Item(@"Paste", @selector(paste:), @"v", cmd, nil)];
  [edit addItem:Item(@"Paste and Match Style", @selector(pasteAsPlainText:), @"v",
                     cmd | NSEventModifierFlagOption | NSEventModifierFlagShift, nil)];
  [edit addItem:Item(@"Select All", @selector(selectAll:), @"a", cmd, nil)];

  NSMenu *view = [[NSMenu alloc] initWithTitle:@"View"];
  [view addItem:Item(@"Reload", @selector(reloadPage:), @"r", cmd, self)];
  [view addItem:[NSMenuItem separatorItem]];
  [view addItem:Item(@"Actual Size", @selector(actualSize:), @"0", cmd, self)];
  [view addItem:Item(@"Zoom In", @selector(zoomIn:), @"+", cmd, self)];
  [view addItem:Item(@"Zoom Out", @selector(zoomOut:), @"-", cmd, self)];
  [view addItem:[NSMenuItem separatorItem]];
  [view addItem:Item(@"Enter Full Screen", @selector(toggleFullScreen:), @"f", cmd | NSEventModifierFlagControl, nil)];

  NSMenu *win = [[NSMenu alloc] initWithTitle:@"Window"];
  [win addItem:Item(@"Minimize", @selector(performMiniaturize:), @"m", cmd, nil)];
  [win addItem:Item(@"Zoom", @selector(performZoom:), @"", 0, nil)];
  [win addItem:Item(@"Close", @selector(performClose:), @"w", cmd, nil)];
  [win addItem:[NSMenuItem separatorItem]];
  [win addItem:Item(@"Bring All to Front", @selector(arrangeInFront:), @"", 0, NSApp)];

  for (NSMenu *m in @[ app, edit, view, win ]) {
    NSMenuItem *top = [[NSMenuItem alloc] initWithTitle:m.title action:nil keyEquivalent:@""];
    top.submenu = m;
    [bar addItem:top];
  }
  NSApp.mainMenu = bar;
  NSApp.windowsMenu = win;
}

@end

int main(int argc, const char *argv[]) {
  @autoreleasepool {
    NSApplication *app = [NSApplication sharedApplication];
    app.activationPolicy = NSApplicationActivationPolicyRegular;
    SyreApp *d = [[SyreApp alloc] init];
    app.delegate = d;
    [app run];
  }
  return 0;
}
