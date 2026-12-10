package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type userPrefs struct {
	ThemeMode int `json:"theme_mode"` // 0=auto, 1=dark, 2=light
	AccentIdx int `json:"accent_idx"` // index into accentPresets
}

func prefsFilePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "TokBar", "prefs.json")
}

func loadUserPrefs() userPrefs {
	p := prefsFilePath()
	if p == "" {
		return userPrefs{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return userPrefs{}
	}
	var out userPrefs
	if err := json.Unmarshal(b, &out); err != nil {
		return userPrefs{}
	}
	if out.ThemeMode < 0 || out.ThemeMode > 2 {
		out.ThemeMode = 0
	}
	if out.AccentIdx < 0 || out.AccentIdx >= len(accentPresets) {
		out.AccentIdx = 0
	}
	return out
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
