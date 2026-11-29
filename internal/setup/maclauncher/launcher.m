// Syre.app's executable (SYR-RAA5X). `syre setup` writes the prebuilt universal binary
// beside this file (syre-launcher, embedded in syre) to Syre.app/Contents/MacOS.
// Rebuild it on a Mac with `make mac-launcher` after changing this file.
//
// It runs `syre open` and nothing else. macOS delivers a syre:// URL to an app as an
// Apple Event (kAEGetURL), never as an argument, and a second launch of a running app as
// another event (kAEReopenApplication), so a shell script would miss both: this handles
// them. Every way in runs the same plain `syre open`: the URL is never read, so nothing
// in a link can change what runs. The launcher quits a few seconds after the last
// request; `syre open` keeps running on its own.
//
// The syre it runs is Info.plist's SyreExecutable (a package manager's stable path) or,
// without one, the syre beside this executable.

#import <Cocoa/Cocoa.h>

static const NSTimeInterval kCoalesce = 1.0; // requests this close together run once
static const NSTimeInterval kLinger = 3.0;   // quit this long after the last request

@interface Launcher : NSObject <NSApplicationDelegate>
@property(nonatomic) NSDate *last;
@end

@implementation Launcher

- (NSString *)syre {
  NSString *p = [[NSBundle mainBundle] objectForInfoDictionaryKey:@"SyreExecutable"];
  if ([p isKindOfClass:[NSString class]] && p.length > 0) return p;
  NSString *dir = [[[NSBundle mainBundle] executablePath] stringByDeletingLastPathComponent];
  return [dir stringByAppendingPathComponent:@"syre"];
}

- (void)open {
  NSDate *now = [NSDate date];
  if (!self.last || [now timeIntervalSinceDate:self.last] >= kCoalesce) {
    NSTask *t = [[NSTask alloc] init];
    t.executableURL = [NSURL fileURLWithPath:[self syre]];
    t.arguments = @[ @"open" ];
    NSError *err = nil;
    if (![t launchAndReturnError:&err]) NSLog(@"syre-launcher: %@", err);
  }
  self.last = now;
  [NSObject cancelPreviousPerformRequestsWithTarget:NSApp];
  [NSApp performSelector:@selector(terminate:) withObject:nil afterDelay:kLinger];
}

- (void)applicationWillFinishLaunching:(NSNotification *)n {
  [[NSAppleEventManager sharedAppleEventManager]
      setEventHandler:self
          andSelector:@selector(getURL:reply:)
        forEventClass:kInternetEventClass
           andEventID:kAEGetURL];
}

- (void)getURL:(NSAppleEventDescriptor *)event reply:(NSAppleEventDescriptor *)reply {
  [self open]; // the URL is deliberately ignored
}

- (void)applicationDidFinishLaunching:(NSNotification *)n {
  [self open]; // coalesced with a launch's own GetURL event
}

- (BOOL)applicationShouldHandleReopen:(NSApplication *)app hasVisibleWindows:(BOOL)visible {
  [self open];
  return NO;
}

@end

int main(int argc, const char *argv[]) {
  @autoreleasepool {
    NSApplication *app = [NSApplication sharedApplication];
    Launcher *d = [[Launcher alloc] init];
    app.delegate = d;
    [app run];
  }
  return 0;
}
