#import <Cocoa/Cocoa.h>
#include <stdint.h>
#include <stddef.h>

// Stub tray implementation — owned and completed by mac-tray worker.

int32_t tokbar_tray_init(const uint8_t *icon_path_ptr, size_t icon_path_len) {
    (void)icon_path_ptr;
    (void)icon_path_len;
    return -1;
}

void tokbar_tray_set_title(const uint8_t *title_ptr, size_t title_len) {
    (void)title_ptr;
    (void)title_len;
}

void tokbar_tray_set_tooltip(const uint8_t *tip_ptr, size_t tip_len) {
    (void)tip_ptr;
    (void)tip_len;
}

void tokbar_tray_sync_menu_state(int32_t tray_mode, int32_t theme_mode, int32_t accent_idx, int32_t dock_visible) {
    (void)tray_mode;
    (void)theme_mode;
    (void)accent_idx;
    (void)dock_visible;
}

int32_t tokbar_tray_poll_cmd(int32_t *out_arg) {
    if (out_arg) *out_arg = 0;
    return 0;
}

int32_t tokbar_tray_anchor(float panel_w, float panel_h, float *out_x, float *out_y) {
    (void)panel_w;
    (void)panel_h;
    if (out_x) *out_x = 0.0f;
    if (out_y) *out_y = 0.0f;
    return 0;
}

void tokbar_tray_shutdown(void) {
}

int32_t tokbar_system_is_dark(void) {
    return 0;
}

int32_t tokbar_open_path(const uint8_t *path_ptr, size_t path_len) {
    (void)path_ptr;
    (void)path_len;
    return 0;
}

void tokbar_set_app_icon(int32_t dark, const uint8_t *light_ptr, size_t light_len, const uint8_t *dark_ptr, size_t dark_len) {
    (void)dark;
    (void)light_ptr;
    (void)light_len;
    (void)dark_ptr;
    (void)dark_len;
}

uint64_t tokbar_bundle_resource_path(const uint8_t *name_ptr, size_t name_len, uint8_t *out_ptr, size_t out_len) {
    (void)name_ptr;
    (void)name_len;
    (void)out_ptr;
    (void)out_len;
    return 0;
}
