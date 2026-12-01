// Syre's menu bar icon on macOS (SYR-AVDQB). internal/tray writes the prebuilt universal
// binary beside this file (syre-tray, embedded in syre and syred) to <home>/app and runs
// it as a child of `syre tray` / `syred tray`. Rebuild it on a Mac with `make mac-tray`
// after changing this file.
//
// It only draws: the Go side builds the menu (internal/tray.BuildMenu) and runs every
// action. They talk in JSON lines:
//   Go -> here:  {"type":"menu","items":[{id,title,disabled,separator,default}],"tooltip":…}
//                {"type":"confirm","id":N,"title":…,"message":…,"confirm":…}
//                {"type":"quit","app":…}       app: a bundle id to quit too (Syre.app)
//   here -> Go:  {"type":"opening"}            the menu is about to open
//                {"type":"click","id":…}       an item was chosen
//                {"type":"confirmed","id":N,"ok":true|false}
// It exits when its stdin closes (the Go side is gone) or on "quit".
//
// No Dock icon and no Cmd-Tab entry (NSApplicationActivationPolicyAccessory); the icon
// is a template image, so it follows the menu bar's light or dark appearance.

#import <Cocoa/Cocoa.h>

@interface Tray : NSObject <NSApplicationDelegate, NSMenuDelegate>
@property(strong) NSStatusItem *item;
@property(strong) NSMenu *menu;
@property(copy) NSArray *items;
@property(copy) NSString *icon1x, *icon2x;
@end

static void Send(NSDictionary *msg) {
  NSData *json = [NSJSONSerialization dataWithJSONObject:msg options:0 error:nil];
  if (!json) return;
  @synchronized([NSFileHandle class]) {
    NSFileHandle *out = [NSFileHandle fileHandleWithStandardOutput];
    [out writeData:json];
    [out writeData:[@"\n" dataUsingEncoding:NSUTF8StringEncoding]];
  }
}

static NSString *Str(id v) { return [v isKindOfClass:[NSString class]] ? v : @""; }

@implementation Tray

- (void)applicationDidFinishLaunching:(NSNotification *)n {
  self.item = [[NSStatusBar systemStatusBar] statusItemWithLength:NSVariableStatusItemLength];
  NSImage *img = [[NSImage alloc] init];
  for (NSString *p in @[ self.icon1x ?: @"", self.icon2x ?: @"" ]) {
    if (p.length == 0) continue;
    NSImage *one = [[NSImage alloc] initWithContentsOfFile:p];
    for (NSImageRep *rep in one.representations) [img addRepresentation:rep];
  }
  if (img.representations.count) {
    NSImageRep *first = img.representations.firstObject;
    // The 1x image's pixel size is its size in points.
    NSSize pts = NSMakeSize(first.pixelsWide, first.pixelsHigh);
    for (NSImageRep *rep in img.representations) {
      if (rep.pixelsHigh < pts.height) pts = NSMakeSize(rep.pixelsWide, rep.pixelsHigh);
    }
    img.size = pts;
    for (NSImageRep *rep in img.representations) rep.size = pts;
    img.template = YES;
    self.item.button.image = img;
  } else {
    self.item.button.title = @"Syre";
  }
  self.item.button.toolTip = @"Syre";
  self.menu = [[NSMenu alloc] initWithTitle:@"Syre"];
  self.menu.delegate = self;
  self.menu.autoenablesItems = NO;
  self.item.menu = self.menu;
  [self render];
  [NSThread detachNewThreadSelector:@selector(readLoop) toTarget:self withObject:nil];
}

- (void)readLoop {
  NSFileHandle *in = [NSFileHandle fileHandleWithStandardInput];
  NSMutableData *buf = [NSMutableData data];
  while (YES) {
    NSData *chunk = [in availableData];
    if (chunk.length == 0) break; // EOF: the Go side is gone
    [buf appendData:chunk];
    while (YES) {
      const char *bytes = buf.bytes;
      NSUInteger nl = NSNotFound;
      for (NSUInteger i = 0; i < buf.length; i++) {
        if (bytes[i] == '\n') {
          nl = i;
          break;
        }
      }
      if (nl == NSNotFound) break;
      NSData *line = [buf subdataWithRange:NSMakeRange(0, nl)];
      [buf replaceBytesInRange:NSMakeRange(0, nl + 1) withBytes:NULL length:0];
      id msg = [NSJSONSerialization JSONObjectWithData:line options:0 error:nil];
      if ([msg isKindOfClass:[NSDictionary class]]) {
        dispatch_async(dispatch_get_main_queue(), ^{
          [self handle:msg];
        });
      }
    }
  }
  dispatch_async(dispatch_get_main_queue(), ^{
    [NSApp terminate:nil];
  });
}

- (void)handle:(NSDictionary *)msg {
  NSString *type = msg[@"type"];
  if ([type isEqualToString:@"menu"]) {
    if ([msg[@"items"] isKindOfClass:[NSArray class]]) self.items = msg[@"items"];
    if ([msg[@"tooltip"] isKindOfClass:[NSString class]]) self.item.button.toolTip = msg[@"tooltip"];
    [self render];
  } else if ([type isEqualToString:@"confirm"]) {
    [self confirm:msg];
  } else if ([type isEqualToString:@"quit"]) {
    // Quit Syre stopped the hub: the desktop app that shows it quits too.
    NSString *app = Str(msg[@"app"]);
    if (app.length) {
      for (NSRunningApplication *r in [NSRunningApplication runningApplicationsWithBundleIdentifier:app]) [r terminate];
    }
    [NSApp terminate:nil];
  }
}

// render rebuilds the menu from the last items (also while it is open).
- (void)render {
  [self.menu removeAllItems];
  if (self.items.count == 0) {
    NSMenuItem *i = [[NSMenuItem alloc] initWithTitle:@"Reading the status…" action:nil keyEquivalent:@""];
    i.enabled = NO;
    [self.menu addItem:i];
    return;
  }
  NSFont *font = [NSFont menuFontOfSize:0];
  NSFont *digits = [NSFont monospacedDigitSystemFontOfSize:font.pointSize weight:NSFontWeightRegular];
  for (id raw in self.items) {
    if (![raw isKindOfClass:[NSDictionary class]]) continue;
    NSDictionary *d = raw;
    if ([d[@"separator"] boolValue]) {
      [self.menu addItem:[NSMenuItem separatorItem]];
      continue;
    }
    NSString *ident = Str(d[@"id"]);
    NSMenuItem *i = [[NSMenuItem alloc] initWithTitle:Str(d[@"title"])
                                               action:(ident.length ? @selector(choose:) : nil)
                                        keyEquivalent:@""];
    i.target = self;
    i.representedObject = ident;
    i.enabled = ident.length > 0 && ![d[@"disabled"] boolValue];
    NSDictionary *attrs = @{NSFontAttributeName : ([d[@"default"] boolValue] ? [NSFont boldSystemFontOfSize:font.pointSize] : digits)};
    if (![d[@"disabled"] boolValue] || ident.length) {
      i.attributedTitle = [[NSAttributedString alloc] initWithString:i.title attributes:attrs];
    }
    [self.menu addItem:i];
  }
}

- (void)menuWillOpen:(NSMenu *)menu {
  Send(@{@"type" : @"opening"});
}

- (void)choose:(NSMenuItem *)sender {
  NSString *ident = sender.representedObject;
  if (ident.length) Send(@{@"type" : @"click", @"id" : ident});
}

- (void)confirm:(NSDictionary *)msg {
  [NSApp activateIgnoringOtherApps:YES];
  NSAlert *a = [[NSAlert alloc] init];
  a.alertStyle = NSAlertStyleWarning;
  a.messageText = Str(msg[@"title"]);
  a.informativeText = Str(msg[@"message"]);
  // Cancel is the default (Return); the destructive button is the second.
  [a addButtonWithTitle:@"Cancel"];
  NSButton *go = [a addButtonWithTitle:(Str(msg[@"confirm"]).length ? Str(msg[@"confirm"]) : @"Quit")];
  if (@available(macOS 11.0, *)) go.hasDestructiveAction = YES;
  go.keyEquivalent = @"";
  NSModalResponse r = [a runModal];
  Send(@{@"type" : @"confirmed", @"id" : msg[@"id"] ?: @0, @"ok" : (r == NSAlertSecondButtonReturn ? @YES : @NO)});
}

@end

int main(int argc, const char *argv[]) {
  @autoreleasepool {
    NSApplication *app = [NSApplication sharedApplication];
    [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
    Tray *t = [[Tray alloc] init];
    for (int i = 1; i + 1 < argc; i += 2) {
      NSString *k = [NSString stringWithUTF8String:argv[i]];
      NSString *v = [NSString stringWithUTF8String:argv[i + 1]];
      if ([k isEqualToString:@"--icon"]) t.icon1x = v;
      if ([k isEqualToString:@"--icon2x"]) t.icon2x = v;
    }
    app.delegate = t;
    [app run];
  }
  return 0;
}
