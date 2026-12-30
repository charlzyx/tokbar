#import <Cocoa/Cocoa.h>
#import <os/lock.h>
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <unistd.h>

enum {
    TOKBAR_CMD_NONE = 0,
    TOKBAR_CMD_TOGGLE_COMPACT = 1,
    TOKBAR_CMD_OPEN_COMFY = 2,
    TOKBAR_CMD_OPEN_SEARCH = 3,
    TOKBAR_CMD_REFRESH = 4,
    TOKBAR_CMD_SET_TRAY_MODE = 5,
    TOKBAR_CMD_SET_THEME = 6,
    TOKBAR_CMD_SET_ACCENT = 7,
    TOKBAR_CMD_TOGGLE_DOCK = 8,
    TOKBAR_CMD_QUIT = 9,
    TOKBAR_CMD_OUTSIDE_CLICK = 10,
    TOKBAR_CMD_SYSTEM_THEME_CHANGED = 11,
};

#define TOKBAR_QUEUE_CAP 128u
#define TOKBAR_MENU_TAG(cmd, arg) ((((NSInteger)(cmd)) << 8) | ((NSInteger)(arg) & 0xFF))
#define TOKBAR_TAG_CMD(tag) ((int32_t)((tag) >> 8))
#define TOKBAR_TAG_ARG(tag) ((int32_t)((tag) & 0xFF))

typedef struct {
    int32_t cmd;
    int32_t arg;
} TokBarQueueItem;

static os_unfair_lock g_lock = OS_UNFAIR_LOCK_INIT;
static TokBarQueueItem g_queue[TOKBAR_QUEUE_CAP];
static uint32_t g_q_head = 0u;
static uint32_t g_q_tail = 0u;
static uint32_t g_q_count = 0u;
static int g_wake_read_fd = -1;
static int g_wake_write_fd = -1;
static bool g_pipe_notified = false;

static int32_t g_tray_mode = 0;
static int32_t g_theme_mode = 0;
static int32_t g_accent_idx = 1;
static int32_t g_dock_visible = 0;

int32_t tokbar_system_is_dark(void);

static int32_t tokbar_clamp_i32(int32_t v, int32_t lo, int32_t hi) {
    if (v < lo) return lo;
    if (v > hi) return hi;
    return v;
}

static NSString *tokbar_str_from_bytes(const uint8_t *ptr, size_t len) {
    if (ptr == NULL || len == 0u) {
        return @"";
    }
    NSString *s = [[NSString alloc] initWithBytes:ptr length:len encoding:NSUTF8StringEncoding];
    return s != nil ? s : @"";
}

static void tokbar_on_main_sync(dispatch_block_t block) {
    if ([NSThread isMainThread]) {
        block();
    } else {
        dispatch_sync(dispatch_get_main_queue(), block);
    }
}

static void tokbar_on_main_async(dispatch_block_t block) {
    if ([NSThread isMainThread]) {
        block();
    } else {
        dispatch_async(dispatch_get_main_queue(), block);
    }
}

static bool tokbar_create_wake_pipe(int *out_r, int *out_w) {
    int fds[2] = {-1, -1};
    if (pipe(fds) != 0) {
        return false;
    }
    for (int i = 0; i < 2; i++) {
        int fl = fcntl(fds[i], F_GETFL, 0);
        if (fl < 0 || fcntl(fds[i], F_SETFL, fl | O_NONBLOCK) < 0) {
            close(fds[0]);
            close(fds[1]);
            return false;
        }
        int fdfl = fcntl(fds[i], F_GETFD, 0);
        if (fdfl < 0 || fcntl(fds[i], F_SETFD, fdfl | FD_CLOEXEC) < 0) {
            close(fds[0]);
            close(fds[1]);
            return false;
        }
    }
#ifdef F_SETNOSIGPIPE
    (void)fcntl(fds[1], F_SETNOSIGPIPE, 1);
#endif
    *out_r = fds[0];
    *out_w = fds[1];
    return true;
}

static void tokbar_drain_pipe_locked(void) {
    if (g_wake_read_fd < 0) {
        g_pipe_notified = false;
        return;
    }
    uint8_t buf[64];
    for (;;) {
        ssize_t n = read(g_wake_read_fd, buf, sizeof(buf));
        if (n > 0) {
            continue;
        }
        if (n < 0 && errno == EINTR) {
            continue;
        }
        break;
    }
    g_pipe_notified = false;
}

static void tokbar_push_cmd(int32_t cmd, int32_t arg) {
    os_unfair_lock_lock(&g_lock);
    if (g_wake_write_fd < 0) {
        os_unfair_lock_unlock(&g_lock);
        return;
    }
    if (g_q_count == TOKBAR_QUEUE_CAP) {
        g_q_head = (g_q_head + 1u) % TOKBAR_QUEUE_CAP;
        g_q_count -= 1u;
    }
    g_queue[g_q_tail].cmd = cmd;
    g_queue[g_q_tail].arg = arg;
    g_q_tail = (g_q_tail + 1u) % TOKBAR_QUEUE_CAP;
    g_q_count += 1u;

    if (!g_pipe_notified) {
        uint8_t b = 1u;
        for (;;) {
            ssize_t w = write(g_wake_write_fd, &b, 1u);
            if (w == 1) {
                g_pipe_notified = true;
                break;
            }
            if (w < 0 && errno == EINTR) {
                continue;
            }
            if (w < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) {
                g_pipe_notified = true;
            }
            break;
        }
    }
    os_unfair_lock_unlock(&g_lock);
}

static NSImage *tokbar_load_tray_icon(NSString *iconPath) {
    NSFileManager *fm = [NSFileManager defaultManager];
    NSString *chosen = nil;

    if (iconPath.length > 0 && [fm fileExistsAtPath:iconPath]) {
        chosen = iconPath;
    }
    if (chosen == nil) {
        NSString *bundled = [[NSBundle mainBundle] pathForResource:@"tray-icon" ofType:@"png"];
        if (bundled.length > 0 && [fm fileExistsAtPath:bundled]) {
            chosen = bundled;
        }
    }
    if (chosen == nil) {
        NSString *cwdPath = [[fm currentDirectoryPath] stringByAppendingPathComponent:@"resources/tray-icon.png"];
        if ([fm fileExistsAtPath:cwdPath]) {
            chosen = cwdPath;
        }
    }
    if (chosen == nil) {
        return nil;
    }

    NSImage *img = [[NSImage alloc] initWithContentsOfFile:chosen];
    if (img == nil) {
        return nil;
    }
    img.size = NSMakeSize(18.0, 18.0);
    img.template = YES;
    return img;
}

static NSString *tokbar_resolve_resource_file(NSString *name) {
    if (name.length == 0) {
        return nil;
    }
    NSFileManager *fm = [NSFileManager defaultManager];
    NSString *resDir = [[NSBundle mainBundle] resourcePath];
    if (resDir.length > 0) {
        NSString *candidate = [resDir stringByAppendingPathComponent:name];
        if ([fm fileExistsAtPath:candidate]) {
            return candidate;
        }
    }
    NSString *cwdRes = [[[fm currentDirectoryPath] stringByAppendingPathComponent:@"resources"]
        stringByAppendingPathComponent:name];
    if ([fm fileExistsAtPath:cwdRes]) {
        return cwdRes;
    }
    return nil;
}

@interface TokBarTrayController : NSObject <NSMenuDelegate>
@property (nonatomic, strong) NSStatusItem *statusItem;
@property (nonatomic, strong) id globalClickMonitor;
@property (nonatomic, assign) BOOL hasClickedRect;
@property (nonatomic, assign) NSRect lastClickedRect;
@property (nonatomic, assign) NSRect lastClickedWindowRect;
- (void)handleStatusItemClick:(id)sender;
- (void)handleMenuItem:(NSMenuItem *)item;
- (void)handleSystemThemeChanged:(NSNotification *)note;
- (NSRect)resolvedAnchorRect;
@end

static TokBarTrayController *g_controller = nil;

@implementation TokBarTrayController

- (void)recordClickRect:(NSEvent *)event {
    NSStatusBarButton *button = self.statusItem.button;
    NSWindow *win = button.window;
    if (button == nil || win == nil || event == nil || event.window != win) {
        return;
    }
    NSRect btnRect = [win convertRectToScreen:[button convertRect:button.bounds toView:nil]];
    NSPoint mouseLoc = [NSEvent mouseLocation];
    if (NSPointInRect(mouseLoc, btnRect)) {
        self.lastClickedRect = btnRect;
    } else {
        NSPoint evLoc = event.locationInWindow;
        self.lastClickedRect = NSMakeRect(
            mouseLoc.x - evLoc.x,
            mouseLoc.y - evLoc.y,
            btnRect.size.width,
            btnRect.size.height
        );
    }
    self.lastClickedWindowRect = btnRect;
    self.hasClickedRect = YES;
}

- (NSRect)resolvedAnchorRect {
    NSStatusBarButton *button = self.statusItem.button;
    NSWindow *win = button.window;
    if (button == nil || win == nil) {
        return NSZeroRect;
    }
    NSRect btnRect = [win convertRectToScreen:[button convertRect:button.bounds toView:nil]];
    if (self.hasClickedRect && NSEqualRects(btnRect, self.lastClickedWindowRect)) {
        return self.lastClickedRect;
    }
    return btnRect;
}

- (NSMenuItem *)makeItemWithTitle:(NSString *)title
                              cmd:(int32_t)cmd
                              arg:(int32_t)arg
                          checked:(BOOL)checked {
    NSMenuItem *item = [[NSMenuItem alloc] initWithTitle:title
                                                  action:@selector(handleMenuItem:)
                                           keyEquivalent:@""];
    item.target = self;
    item.tag = TOKBAR_MENU_TAG(cmd, arg);
    item.state = checked ? NSControlStateValueOn : NSControlStateValueOff;
    return item;
}

- (NSMenu *)buildContextMenu {
    os_unfair_lock_lock(&g_lock);
    int32_t curTray = g_tray_mode;
    int32_t curTheme = g_theme_mode;
    int32_t curAccent = g_accent_idx;
    int32_t curDock = g_dock_visible;
    os_unfair_lock_unlock(&g_lock);

    NSMenu *menu = [[NSMenu alloc] initWithTitle:@"TokBar"];
    menu.autoenablesItems = NO;

    [menu addItem:[self makeItemWithTitle:@"打开紧凑卡片" cmd:TOKBAR_CMD_TOGGLE_COMPACT arg:0 checked:NO]];
    [menu addItem:[self makeItemWithTitle:@"打开独立窗口" cmd:TOKBAR_CMD_OPEN_COMFY arg:0 checked:NO]];
    [menu addItem:[self makeItemWithTitle:@"搜索会话 (⌘K)" cmd:TOKBAR_CMD_OPEN_SEARCH arg:0 checked:NO]];
    [menu addItem:[self makeItemWithTitle:@"立即刷新" cmd:TOKBAR_CMD_REFRESH arg:0 checked:NO]];
    [menu addItem:[NSMenuItem separatorItem]];

    // 状态栏显示 submenu
    NSMenu *traySub = [[NSMenu alloc] initWithTitle:@"状态栏显示"];
    traySub.autoenablesItems = NO;
    [traySub addItem:[self makeItemWithTitle:@"今日 Token" cmd:TOKBAR_CMD_SET_TRAY_MODE arg:0 checked:(curTray == 0)]];
    [traySub addItem:[self makeItemWithTitle:@"总 Token" cmd:TOKBAR_CMD_SET_TRAY_MODE arg:1 checked:(curTray == 1)]];
    [traySub addItem:[self makeItemWithTitle:@"仅显示图标" cmd:TOKBAR_CMD_SET_TRAY_MODE arg:2 checked:(curTray == 2)]];
    NSMenuItem *trayRoot = [[NSMenuItem alloc] initWithTitle:@"状态栏显示" action:nil keyEquivalent:@""];
    trayRoot.submenu = traySub;
    [menu addItem:trayRoot];

    // 外观主题 submenu
    NSMenu *themeSub = [[NSMenu alloc] initWithTitle:@"外观主题"];
    themeSub.autoenablesItems = NO;
    [themeSub addItem:[self makeItemWithTitle:@"跟随系统" cmd:TOKBAR_CMD_SET_THEME arg:0 checked:(curTheme == 0)]];
    [themeSub addItem:[self makeItemWithTitle:@"深色" cmd:TOKBAR_CMD_SET_THEME arg:1 checked:(curTheme == 1)]];
    [themeSub addItem:[self makeItemWithTitle:@"浅色" cmd:TOKBAR_CMD_SET_THEME arg:2 checked:(curTheme == 2)]];
    NSMenuItem *themeRoot = [[NSMenuItem alloc] initWithTitle:@"外观主题" action:nil keyEquivalent:@""];
    themeRoot.submenu = themeSub;
    [menu addItem:themeRoot];

    // 主题色 submenu
    static NSString *const kAccentNames[6] = {
        @"暖橙", @"蔚蓝", @"翠绿", @"紫罗兰", @"玫红", @"石墨"
    };
    NSMenu *accentSub = [[NSMenu alloc] initWithTitle:@"主题色"];
    accentSub.autoenablesItems = NO;
    for (int32_t i = 0; i < 6; i++) {
        [accentSub addItem:[self makeItemWithTitle:kAccentNames[i]
                                               cmd:TOKBAR_CMD_SET_ACCENT
                                               arg:i
                                           checked:(curAccent == i)]];
    }
    NSMenuItem *accentRoot = [[NSMenuItem alloc] initWithTitle:@"主题色" action:nil keyEquivalent:@""];
    accentRoot.submenu = accentSub;
    [menu addItem:accentRoot];

    // Dock icon toggle
    [menu addItem:[self makeItemWithTitle:@"在 Dock 显示图标"
                                      cmd:TOKBAR_CMD_TOGGLE_DOCK
                                      arg:0
                                  checked:(curDock != 0)]];

    [menu addItem:[NSMenuItem separatorItem]];
    [menu addItem:[self makeItemWithTitle:@"退出 TokBar" cmd:TOKBAR_CMD_QUIT arg:0 checked:NO]];

    return menu;
}

- (void)showContextMenu {
    NSStatusBarButton *button = self.statusItem.button;
    if (button == nil) {
        return;
    }
    NSMenu *menu = [self buildContextMenu];
    menu.delegate = self;
    self.statusItem.menu = menu;
    [button performClick:nil];
    if (self.statusItem != nil && self.statusItem.menu == menu) {
        self.statusItem.menu = nil;
    }
}

- (void)menuDidClose:(NSMenu *)menu {
    if (self.statusItem != nil && self.statusItem.menu == menu) {
        self.statusItem.menu = nil;
    }
}

- (void)handleStatusItemClick:(id)sender {
    (void)sender;
    NSEvent *event = [NSApp currentEvent];
    [self recordClickRect:event];

    BOOL isRightClick = NO;
    if (event != nil) {
        if (event.type == NSEventTypeRightMouseUp || event.type == NSEventTypeRightMouseDown) {
            isRightClick = YES;
        } else if ((event.modifierFlags & NSEventModifierFlagControl) != 0) {
            isRightClick = YES;
        }
    }

    if (isRightClick) {
        [self showContextMenu];
    } else {
        tokbar_push_cmd(TOKBAR_CMD_TOGGLE_COMPACT, 0);
    }
}

- (void)handleMenuItem:(NSMenuItem *)item {
    if (item == nil) {
        return;
    }
    NSInteger tag = item.tag;
    int32_t cmd = TOKBAR_TAG_CMD(tag);
    int32_t arg = TOKBAR_TAG_ARG(tag);
    if (cmd != TOKBAR_CMD_NONE) {
        tokbar_push_cmd(cmd, arg);
    }
}

- (void)handleSystemThemeChanged:(NSNotification *)note {
    (void)note;
    dispatch_async(dispatch_get_main_queue(), ^{
        if (g_controller == nil) {
            return;
        }
        int32_t dark = tokbar_system_is_dark();
        tokbar_push_cmd(TOKBAR_CMD_SYSTEM_THEME_CHANGED, dark);
    });
}

@end

int32_t tokbar_tray_init(const uint8_t *icon_path_ptr, size_t icon_path_len) {
    @autoreleasepool {
        NSString *iconPath = tokbar_str_from_bytes(icon_path_ptr, icon_path_len);

        os_unfair_lock_lock(&g_lock);
        if (g_wake_read_fd >= 0 && g_controller != nil) {
            int existingFd = g_wake_read_fd;
            os_unfair_lock_unlock(&g_lock);
            tokbar_on_main_sync(^{
                NSImage *img = tokbar_load_tray_icon(iconPath);
                if (img != nil && g_controller.statusItem.button != nil) {
                    g_controller.statusItem.button.image = img;
                }
            });
            return (int32_t)existingFd;
        }
        os_unfair_lock_unlock(&g_lock);

        int rfd = -1;
        int wfd = -1;
        if (!tokbar_create_wake_pipe(&rfd, &wfd)) {
            return -1;
        }

        os_unfair_lock_lock(&g_lock);
        g_wake_read_fd = rfd;
        g_wake_write_fd = wfd;
        g_q_head = 0u;
        g_q_tail = 0u;
        g_q_count = 0u;
        g_pipe_notified = false;
        os_unfair_lock_unlock(&g_lock);

        __block BOOL initOk = NO;
        tokbar_on_main_sync(^{
            @autoreleasepool {
                [NSApplication sharedApplication];
                NSStatusItem *item = [[NSStatusBar systemStatusBar]
                    statusItemWithLength:NSVariableStatusItemLength];
                if (item == nil || item.button == nil) {
                    return;
                }

                TokBarTrayController *ctrl = [[TokBarTrayController alloc] init];
                ctrl.statusItem = item;

                NSStatusBarButton *button = item.button;
                NSImage *img = tokbar_load_tray_icon(iconPath);
                if (img != nil) {
                    button.image = img;
                }
                button.imagePosition = NSImageLeft;
                button.font = [NSFont monospacedDigitSystemFontOfSize:12.5 weight:NSFontWeightMedium];
                button.target = ctrl;
                button.action = @selector(handleStatusItemClick:);
                [button sendActionOn:(NSEventMaskLeftMouseUp | NSEventMaskRightMouseUp)];
                button.toolTip = @"TokBar — 点击查看 Token 统计与会话记录";

                ctrl.globalClickMonitor = [NSEvent
                    addGlobalMonitorForEventsMatchingMask:(NSEventMaskLeftMouseDown | NSEventMaskRightMouseDown)
                                                  handler:^(NSEvent *event) {
                                                      (void)event;
                                                      tokbar_push_cmd(TOKBAR_CMD_OUTSIDE_CLICK, 0);
                                                  }];

                [[NSDistributedNotificationCenter defaultCenter]
                    addObserver:ctrl
                       selector:@selector(handleSystemThemeChanged:)
                           name:@"AppleInterfaceThemeChangedNotification"
                         object:nil];

                g_controller = ctrl;
                initOk = YES;
            }
        });

        if (!initOk) {
            os_unfair_lock_lock(&g_lock);
            if (g_wake_write_fd >= 0) {
                close(g_wake_write_fd);
                g_wake_write_fd = -1;
            }
            if (g_wake_read_fd >= 0) {
                close(g_wake_read_fd);
                g_wake_read_fd = -1;
            }
            g_pipe_notified = false;
            os_unfair_lock_unlock(&g_lock);
            return -1;
        }

        return (int32_t)rfd;
    }
}

void tokbar_tray_set_title(const uint8_t *title_ptr, size_t title_len) {
    @autoreleasepool {
        NSString *title = tokbar_str_from_bytes(title_ptr, title_len);
        tokbar_on_main_async(^{
            @autoreleasepool {
                NSStatusBarButton *button = g_controller.statusItem.button;
                if (button == nil) {
                    return;
                }
                if (title.length == 0) {
                    button.attributedTitle = [[NSAttributedString alloc] initWithString:@""];
                    button.title = @"";
                    button.imagePosition = NSImageOnly;
                } else {
                    NSFont *font = [NSFont monospacedDigitSystemFontOfSize:12.5 weight:NSFontWeightMedium];
                    NSDictionary<NSAttributedStringKey, id> *attrs = @{ NSFontAttributeName: font };
                    button.imagePosition = NSImageLeft;
                    button.font = font;
                    button.attributedTitle = [[NSAttributedString alloc] initWithString:title attributes:attrs];
                }
            }
        });
    }
}

void tokbar_tray_set_tooltip(const uint8_t *tip_ptr, size_t tip_len) {
    @autoreleasepool {
        NSString *tip = tokbar_str_from_bytes(tip_ptr, tip_len);
        tokbar_on_main_async(^{
            @autoreleasepool {
                NSStatusBarButton *button = g_controller.statusItem.button;
                if (button != nil) {
                    button.toolTip = tip;
                }
            }
        });
    }
}

void tokbar_tray_sync_menu_state(int32_t tray_mode, int32_t theme_mode, int32_t accent_idx, int32_t dock_visible) {
    os_unfair_lock_lock(&g_lock);
    g_tray_mode = tokbar_clamp_i32(tray_mode, 0, 2);
    g_theme_mode = tokbar_clamp_i32(theme_mode, 0, 2);
    g_accent_idx = tokbar_clamp_i32(accent_idx, 0, 5);
    g_dock_visible = dock_visible != 0 ? 1 : 0;
    os_unfair_lock_unlock(&g_lock);
}

int32_t tokbar_tray_poll_cmd(int32_t *out_arg) {
    if (out_arg != NULL) {
        *out_arg = 0;
    }
    os_unfair_lock_lock(&g_lock);
    if (g_q_count == 0u) {
        tokbar_drain_pipe_locked();
        os_unfair_lock_unlock(&g_lock);
        return TOKBAR_CMD_NONE;
    }
    TokBarQueueItem item = g_queue[g_q_head];
    g_q_head = (g_q_head + 1u) % TOKBAR_QUEUE_CAP;
    g_q_count -= 1u;
    if (g_q_count == 0u) {
        tokbar_drain_pipe_locked();
    }
    os_unfair_lock_unlock(&g_lock);

    if (out_arg != NULL) {
        *out_arg = item.arg;
    }
    return item.cmd;
}

int32_t tokbar_tray_anchor(float panel_w, float panel_h, float *out_x, float *out_y) {
    if (out_x != NULL) *out_x = 0.0f;
    if (out_y != NULL) *out_y = 0.0f;
    if (!isfinite(panel_w) || !isfinite(panel_h) || panel_w <= 0.0f || panel_h <= 0.0f) {
        return 0;
    }

    __block int32_t ok = 0;
    __block float rx = 0.0f;
    __block float ry = 0.0f;

    tokbar_on_main_sync(^{
        @autoreleasepool {
            if (g_controller == nil || g_controller.statusItem == nil) {
                return;
            }
            NSRect btnRect = [g_controller resolvedAnchorRect];
            if (NSWidth(btnRect) <= 0.0 || NSHeight(btnRect) <= 0.0) {
                return;
            }

            NSScreen *scr = nil;
            NSPoint center = NSMakePoint(NSMidX(btnRect), NSMidY(btnRect));
            for (NSScreen *candidate in [NSScreen screens]) {
                if (NSPointInRect(center, candidate.frame)) {
                    scr = candidate;
                    break;
                }
            }
            if (scr == nil) {
                for (NSScreen *candidate in [NSScreen screens]) {
                    if (NSIntersectsRect(btnRect, candidate.frame)) {
                        scr = candidate;
                        break;
                    }
                }
            }
            if (scr == nil) {
                scr = [NSScreen mainScreen];
            }
            if (scr == nil) {
                scr = [[NSScreen screens] firstObject];
            }
            if (scr == nil) {
                return;
            }

            NSRect vf = scr.visibleFrame;
            CGFloat pw = (CGFloat)panel_w;
            CGFloat ph = (CGFloat)panel_h;

            CGFloat x = NSMidX(btnRect) - pw * 0.5;
            CGFloat y = NSMinY(btnRect) - 6.0 - ph;

            CGFloat minX = NSMinX(vf) + 8.0;
            CGFloat maxX = NSMaxX(vf) - pw - 8.0;
            if (maxX < minX) {
                x = NSMinX(vf);
            } else {
                if (x < minX) x = minX;
                if (x > maxX) x = maxX;
            }

            CGFloat minY = NSMinY(vf) + 6.0;
            CGFloat maxY = NSMaxY(vf) - ph;
            if (maxY < minY) {
                y = NSMinY(vf);
            } else {
                if (y < minY) y = minY;
                if (y > maxY) y = maxY;
            }

            rx = (float)round(x);
            ry = (float)round(y);
            ok = 1;
        }
    });

    if (ok != 0) {
        if (out_x != NULL) *out_x = rx;
        if (out_y != NULL) *out_y = ry;
    }
    return ok;
}

void tokbar_tray_shutdown(void) {
    tokbar_on_main_sync(^{
        @autoreleasepool {
            if (g_controller != nil) {
                if (g_controller.globalClickMonitor != nil) {
                    [NSEvent removeMonitor:g_controller.globalClickMonitor];
                    g_controller.globalClickMonitor = nil;
                }
                [[NSDistributedNotificationCenter defaultCenter] removeObserver:g_controller];
                if (g_controller.statusItem != nil) {
                    g_controller.statusItem.menu = nil;
                    [[NSStatusBar systemStatusBar] removeStatusItem:g_controller.statusItem];
                    g_controller.statusItem = nil;
                }
                g_controller = nil;
            }
        }
    });

    os_unfair_lock_lock(&g_lock);
    if (g_wake_write_fd >= 0) {
        close(g_wake_write_fd);
        g_wake_write_fd = -1;
    }
    if (g_wake_read_fd >= 0) {
        close(g_wake_read_fd);
        g_wake_read_fd = -1;
    }
    g_q_head = 0u;
    g_q_tail = 0u;
    g_q_count = 0u;
    g_pipe_notified = false;
    os_unfair_lock_unlock(&g_lock);
}

int32_t tokbar_system_is_dark(void) {
    @autoreleasepool {
        if (NSApp != nil && [NSThread isMainThread]) {
            NSAppearance *eff = [NSApp effectiveAppearance];
            if (eff != nil) {
                NSAppearanceName match = [eff bestMatchFromAppearancesWithNames:@[
                    NSAppearanceNameAqua,
                    NSAppearanceNameDarkAqua
                ]];
                if (match != nil) {
                    return [match isEqualToString:NSAppearanceNameDarkAqua] ? 1 : 0;
                }
            }
        }
        NSString *style = [[NSUserDefaults standardUserDefaults] stringForKey:@"AppleInterfaceStyle"];
        if (style != nil && [style caseInsensitiveCompare:@"Dark"] == NSOrderedSame) {
            return 1;
        }
        return 0;
    }
}

int32_t tokbar_open_path(const uint8_t *path_ptr, size_t path_len) {
    @autoreleasepool {
        NSString *raw = tokbar_str_from_bytes(path_ptr, path_len);
        NSString *trimmed = [raw stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
        if (trimmed.length == 0) {
            return 0;
        }
        NSString *expanded = [trimmed stringByExpandingTildeInPath];
        BOOL isDir = NO;
        if (![[NSFileManager defaultManager] fileExistsAtPath:expanded isDirectory:&isDir]) {
            return 0;
        }
        NSString *dir = isDir ? expanded : [expanded stringByDeletingLastPathComponent];
        if (dir.length == 0) {
            return 0;
        }
        NSURL *url = [NSURL fileURLWithPath:dir isDirectory:YES];
        if (url == nil) {
            return 0;
        }
        return [[NSWorkspace sharedWorkspace] openURL:url] ? 1 : 0;
    }
}

void tokbar_set_app_icon(int32_t dark,
                         const uint8_t *light_ptr, size_t light_len,
                         const uint8_t *dark_ptr, size_t dark_len) {
    @autoreleasepool {
        NSString *lightPath = tokbar_str_from_bytes(light_ptr, light_len);
        NSString *darkPath = tokbar_str_from_bytes(dark_ptr, dark_len);
        NSFileManager *fm = [NSFileManager defaultManager];

        NSString *primary = (dark != 0) ? darkPath : lightPath;
        NSString *secondary = (dark != 0) ? lightPath : darkPath;
        NSString *chosen = nil;

        if (primary.length > 0 && [fm fileExistsAtPath:primary]) {
            chosen = primary;
        } else if (secondary.length > 0 && [fm fileExistsAtPath:secondary]) {
            chosen = secondary;
        } else {
            NSString *fallbackName = (dark != 0) ? @"icon-dock-dark.png" : @"icon-dock-light.png";
            chosen = tokbar_resolve_resource_file(fallbackName);
        }

        if (chosen == nil) {
            return;
        }

        tokbar_on_main_async(^{
            @autoreleasepool {
                if (NSApp == nil) {
                    return;
                }
                NSImage *img = [[NSImage alloc] initWithContentsOfFile:chosen];
                if (img != nil) {
                    [NSApp setApplicationIconImage:img];
                }
            }
        });
    }
}

uint64_t tokbar_bundle_resource_path(const uint8_t *name_ptr, size_t name_len,
                                     uint8_t *out_ptr, size_t out_len) {
    @autoreleasepool {
        NSString *name = tokbar_str_from_bytes(name_ptr, name_len);
        NSString *found = tokbar_resolve_resource_file(name);
        if (found == nil) {
            return 0uLL;
        }
        const char *utf8 = [found UTF8String];
        if (utf8 == NULL) {
            return 0uLL;
        }
        size_t n = strlen(utf8);
        if (n == 0u) {
            return 0uLL;
        }
        if (out_ptr != NULL && out_len > 0u) {
            size_t copy_n = n < out_len ? n : out_len;
            memcpy(out_ptr, utf8, copy_n);
        }
        return (uint64_t)n;
    }
}

void tokbar_tray_polish_glass(float compact_radius, float comfy_radius, int32_t dark) {
    tokbar_on_main_sync(^{
        @autoreleasepool {
            if (NSApp == nil) {
                return;
            }
            Class glassCls = NSClassFromString(@"NSGlassEffectView");
            NSAppearance *winAp = [NSAppearance appearanceNamed:(dark != 0 ? NSAppearanceNameDarkAqua : NSAppearanceNameAqua)];
            SEL forceMainSel = NSSelectorFromString(@"_setForceMainAppearance:");
            SEL setCornerSel = NSSelectorFromString(@"setCornerRadius:");
            SEL setTintSel = NSSelectorFromString(@"setTintColor:");
            SEL setStyleSel = NSSelectorFromString(@"setStyle:");
            // System Settings-grade frosted glass tint (diffused & readable over busy terminal/code windows)
            NSColor *tint = (dark != 0)
                ? [NSColor colorWithSRGBRed:(22.0 / 255.0) green:(23.0 / 255.0) blue:(30.0 / 255.0) alpha:0.30]
                : [NSColor colorWithSRGBRed:(246.0 / 255.0) green:(247.0 / 255.0) blue:(251.0 / 255.0) alpha:0.22];

            for (NSWindow *win in [NSApp windows]) {
                NSString *clsName = NSStringFromClass([win class]);
                if ([clsName containsString:@"StatusBar"] || [clsName containsString:@"Menu"]) {
                    continue;
                }
                NSView *root = win.contentView;
                if (root == nil) {
                    continue;
                }

                BOOL isPanel = [win isKindOfClass:[NSPanel class]];

                // 1. Both Compact NSPanel and Comfy NSWindow stay non-opaque with clearColor
                //    so behind-window frost + NSGlassEffectView blend cleanly over the desktop.
                win.opaque = NO;
                win.backgroundColor = [NSColor clearColor];
                win.appearance = winAp;

                // 2. Keep Liquid Glass ACTIVE on floating NSPanel (without _setForceMainAppearance:YES,
                //    NSPanel never becomes mainWindow so macOS 26/27 draws dull inactive frosted glass).
                if (isPanel && forceMainSel != NULL && [win respondsToSelector:forceMainSel]) {
                    typedef void (*ForceMainFn)(id, SEL, BOOL);
                    ForceMainFn fn = (ForceMainFn)[win methodForSelector:forceMainSel];
                    if (fn != NULL) {
                        fn(win, forceMainSel, YES);
                    }
                }

                // 3. Configure System Settings-grade frost (NSVisualEffectView behind glass) + NSGlassEffectView:
                //    Replace heavy dark HUDWindow material with clean Popover / UnderWindowBackground material
                //    inheriting Aqua/DarkAqua so light & dark modes both look creamy, diffused, and legible.
                CGFloat r = isPanel ? (CGFloat)compact_radius : (CGFloat)comfy_radius;
                for (NSView *sub in root.subviews) {
                    if ([sub isKindOfClass:[NSVisualEffectView class]]) {
                        NSVisualEffectView *vev = (NSVisualEffectView *)sub;
                        if (!vev.hidden) {
                            vev.material = isPanel
                                ? NSVisualEffectMaterialPopover
                                : NSVisualEffectMaterialUnderWindowBackground;
                            vev.blendingMode = NSVisualEffectBlendingModeBehindWindow;
                            vev.state = NSVisualEffectStateActive;
                            vev.appearance = nil;
                        }
                    } else if (glassCls != Nil && [sub isKindOfClass:glassCls]) {
                        sub.appearance = nil;
                        if (setStyleSel != NULL && [sub respondsToSelector:setStyleSel]) {
                            @try {
                                [sub setValue:@(0) forKey:@"style"];
                            } @catch (NSException *ex) {
                                (void)ex;
                            }
                        }
                        if (r > 0.0 && setCornerSel != NULL && [sub respondsToSelector:setCornerSel]) {
                            @try {
                                [sub setValue:@(r) forKey:@"cornerRadius"];
                            } @catch (NSException *ex) {
                                (void)ex;
                            }
                        }
                        if (setTintSel != NULL && [sub respondsToSelector:setTintSel]) {
                            @try {
                                [sub setValue:tint forKey:@"tintColor"];
                            } @catch (NSException *ex) {
                                (void)ex;
                            }
                        }
                    }
                }

                if (isPanel && r > 0.0) {
                    root.wantsLayer = YES;
                    root.layer.cornerRadius = r;
                    root.layer.cornerCurve = kCACornerCurveContinuous;
                    root.layer.masksToBounds = YES;
                    root.layer.backgroundColor = NULL;
                } else if (!isPanel && root.layer != nil) {
                    root.layer.backgroundColor = NULL;
                }
                [win invalidateShadow];
            }
        }
    });
}
