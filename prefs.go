package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type userPrefs struct {
	ThemeMode int `json:"theme_mode"`          // 0=auto, 1=dark, 2=light
	AccentIdx int `json:"accent_idx"`          // index into accentPresets (default: Sapphire Blue = 1)
	TrayMode  int `json:"tray_mode,omitempty"` // 0=today, 1=all, 2=icon-only
}

type rawUserPrefs struct {
	ThemeMode int  `json:"theme_mode"`
	AccentIdx *int `json:"accent_idx"`
	TrayMode  int  `json:"tray_mode"`
}

func defaultUserPrefs() userPrefs {
	return userPrefs{
		ThemeMode: 0,
		AccentIdx: defaultAccentIdx,
		TrayMode:  0,
	}
}

func prefsFilePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "TokBar", "prefs.json")
}

func parseUserPrefs(b []byte) userPrefs {
	var raw rawUserPrefs
	if err := json.Unmarshal(b, &raw); err != nil {
		return defaultUserPrefs()
	}
	out := defaultUserPrefs()
	if raw.ThemeMode >= 0 && raw.ThemeMode <= 2 {
		out.ThemeMode = raw.ThemeMode
	}
	if raw.AccentIdx != nil && *raw.AccentIdx >= 0 && *raw.AccentIdx < len(accentPresets) {
		out.AccentIdx = *raw.AccentIdx
	}
	if raw.TrayMode >= 0 && raw.TrayMode <= 2 {
		out.TrayMode = raw.TrayMode
	}
	return out
}

func loadUserPrefs() userPrefs {
	p := prefsFilePath()
	if p == "" {
		return defaultUserPrefs()
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return defaultUserPrefs()
	}
	return parseUserPrefs(b)
}

func saveUserPrefs(p userPrefs) {
	path := prefsFilePath()
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}
