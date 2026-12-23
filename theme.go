package main

import (
	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	// defaultAccentIdx selects Bar-series Sapphire Blue ("蔚蓝") for fresh installs
	// while keeping index 0 ("暖橙") intact so previously saved prefs.json files
	// retain their chosen preset.
	defaultAccentIdx = 1

	// Neutral whisper tint for macOS 26+ NSGlassEffectView (light-dark responsive).
	glassVibrancyTint = "light-dark(rgba(255, 255, 255, 0.08), rgba(14, 15, 21, 0.16))"
)

var (
	// Source accents
	colorAgy      = s.Hex("#e06324")
	colorCodex    = s.Hex("#10b981")
	colorOMP      = s.Hex("#8b5cf6")
	colorPi       = s.Hex("#ec4899")
	colorClaude   = s.Hex("#f59e0b")
	colorOpenCode = s.Hex("#06b6d4")
	colorCursor   = s.Hex("#6366f1")
	colorCopilot  = s.Hex("#14b8a6")
	colorZed      = s.Hex("#0ea5e9")
	colorGemini   = s.Hex("#3b82f6")
	colorCline    = s.Hex("#d946ef")
	colorRoo      = s.Hex("#f43f5e")
	colorQwen     = s.Hex("#7c3aed")
	colorDroid    = s.Hex("#eab308")
	colorAmp      = s.Hex("#fb7185")

	// Chart stack colors
	colorInput      = s.Hex("#e06324")
	colorOutput     = s.Hex("#f2a679")
	colorCacheRead  = s.Hex("#38bdf8")
	colorCacheWrite = s.Hex("#64748b")
	colorTotalOnly  = s.Hex("#10b981")

	// Opaque root fallbacks (non-vibrant environments or Reduce Transparency)
	colRootBg     = s.LightDark(s.Hex("#f5f5f7"), s.Hex("#16161a"))
	colRootBorder = s.LightDark(s.RGBA(15, 23, 42, 0.09), s.RGBA(255, 255, 255, 0.14))

	// Liquid Glass inner plates: breathable translucent luminance over NSGlassEffectView
	colGlassPlateBg     = s.LightDark(s.RGBA(255, 255, 255, 0.42), s.RGBA(255, 255, 255, 0.055))
	colGlassPlateBorder = s.LightDark(s.RGBA(15, 23, 42, 0.075), s.RGBA(255, 255, 255, 0.11))

	// High-legibility opaque plates for Reduce Transparency / non-vibrant fallback
	colOpaquePlateBg     = s.LightDark(s.RGBA(255, 255, 255, 0.88), s.Hex("#202026"))
	colOpaquePlateBorder = s.LightDark(s.RGBA(15, 23, 42, 0.09), s.RGBA(255, 255, 255, 0.14))

	// Search input surfaces
	colSearchBarBg       = s.LightDark(s.RGBA(255, 255, 255, 0.56), s.RGBA(255, 255, 255, 0.075))
	colSearchBarOpaqueBg = s.LightDark(s.Hex("#ffffff"), s.Hex("#24242b"))

	// Achromatic capsule controls & separators
	colPillTrack  = s.LightDark(s.RGBA(15, 23, 42, 0.055), s.RGBA(255, 255, 255, 0.075))
	colPillActive = s.LightDark(s.RGBA(255, 255, 255, 0.84), s.RGBA(255, 255, 255, 0.16))
	colGhostHover = s.LightDark(s.RGBA(15, 23, 42, 0.06), s.RGBA(255, 255, 255, 0.10))
	colHairline   = s.LightDark(s.RGBA(15, 23, 42, 0.075), s.RGBA(255, 255, 255, 0.09))
	colBarTrack   = s.LightDark(s.RGBA(15, 23, 42, 0.065), s.RGBA(255, 255, 255, 0.085))
)

type accentThemePreset struct {
	Key       string
	Name      string
	Accent    s.Color
	Hover     s.Color
	Pressed   s.Color
	DarkRamp  [4]s.Color
	LightRamp [4]s.Color
}

var accentPresets = []accentThemePreset{
	{
		Key:       "orange",
		Name:      "暖橙",
		Accent:    s.Hex("#e06324"),
		Hover:     s.Hex("#ee7030"),
		Pressed:   s.Hex("#c45118"),
		DarkRamp:  [4]s.Color{s.Hex("#6e2c0f"), s.Hex("#a84114"), s.Hex("#e06324"), s.Hex("#ff8b47")},
		LightRamp: [4]s.Color{s.Hex("#fbd3bd"), s.Hex("#f49d70"), s.Hex("#e06324"), s.Hex("#b5400c")},
	},
	{
		Key:       "blue",
		Name:      "蔚蓝",
		Accent:    s.Hex("#2563eb"),
		Hover:     s.Hex("#3b82f6"),
		Pressed:   s.Hex("#1d4ed8"),
		DarkRamp:  [4]s.Color{s.Hex("#1e3a8a"), s.Hex("#1d4ed8"), s.Hex("#3b82f6"), s.Hex("#60a5fa")},
		LightRamp: [4]s.Color{s.Hex("#dbeafe"), s.Hex("#93c5fd"), s.Hex("#2563eb"), s.Hex("#1d4ed8")},
	},
	{
		Key:       "emerald",
		Name:      "翠绿",
		Accent:    s.Hex("#10b981"),
		Hover:     s.Hex("#34d399"),
		Pressed:   s.Hex("#059669"),
		DarkRamp:  [4]s.Color{s.Hex("#065f46"), s.Hex("#059669"), s.Hex("#10b981"), s.Hex("#34d399")},
		LightRamp: [4]s.Color{s.Hex("#bbf7d0"), s.Hex("#6ee7b7"), s.Hex("#10b981"), s.Hex("#047857")},
	},
	{
		Key:       "violet",
		Name:      "紫罗兰",
		Accent:    s.Hex("#8b5cf6"),
		Hover:     s.Hex("#a78bfa"),
		Pressed:   s.Hex("#7c3aed"),
		DarkRamp:  [4]s.Color{s.Hex("#4c1d95"), s.Hex("#6d28d9"), s.Hex("#8b5cf6"), s.Hex("#a78bfa")},
		LightRamp: [4]s.Color{s.Hex("#ddd6fe"), s.Hex("#c4b5fd"), s.Hex("#8b5cf6"), s.Hex("#6d28d9")},
	},
	{
		Key:       "rose",
		Name:      "玫红",
		Accent:    s.Hex("#ec4899"),
		Hover:     s.Hex("#f472b6"),
		Pressed:   s.Hex("#db2777"),
		DarkRamp:  [4]s.Color{s.Hex("#831843"), s.Hex("#be185d"), s.Hex("#ec4899"), s.Hex("#f472b6")},
		LightRamp: [4]s.Color{s.Hex("#fbcfe8"), s.Hex("#f9a8d4"), s.Hex("#ec4899"), s.Hex("#be185d")},
	},
	{
		Key:       "slate",
		Name:      "石墨",
		Accent:    s.Hex("#64748b"),
		Hover:     s.Hex("#94a3b8"),
		Pressed:   s.Hex("#475569"),
		DarkRamp:  [4]s.Color{s.Hex("#334155"), s.Hex("#475569"), s.Hex("#64748b"), s.Hex("#94a3b8")},
		LightRamp: [4]s.Color{s.Hex("#e2e8f0"), s.Hex("#cbd5e1"), s.Hex("#64748b"), s.Hex("#334155")},
	},
}

func getAccentPreset(idx int) accentThemePreset {
	if idx < 0 || idx >= len(accentPresets) {
		return accentPresets[defaultAccentIdx]
	}
	return accentPresets[idx]
}

var (
	sourceDarkRamps = map[stats.SourceKey][4]s.Color{
		stats.SourceAll:      {s.Hex("#1e3a8a"), s.Hex("#1d4ed8"), s.Hex("#3b82f6"), s.Hex("#60a5fa")},
		stats.SourceAgy:      {s.Hex("#6e2c0f"), s.Hex("#a84114"), s.Hex("#e06324"), s.Hex("#ff8b47")},
		stats.SourceCodex:    {s.Hex("#065f46"), s.Hex("#059669"), s.Hex("#10b981"), s.Hex("#34d399")},
		stats.SourceOMP:      {s.Hex("#4c1d95"), s.Hex("#6d28d9"), s.Hex("#8b5cf6"), s.Hex("#a78bfa")},
		stats.SourcePi:       {s.Hex("#831843"), s.Hex("#be185d"), s.Hex("#ec4899"), s.Hex("#f472b6")},
		stats.SourceClaude:   {s.Hex("#78350f"), s.Hex("#b45309"), s.Hex("#f59e0b"), s.Hex("#fbbf24")},
		stats.SourceOpenCode: {s.Hex("#164e63"), s.Hex("#0e7490"), s.Hex("#06b6d4"), s.Hex("#22d3ee")},
		stats.SourceCursor:   {s.Hex("#312e81"), s.Hex("#4338ca"), s.Hex("#6366f1"), s.Hex("#818cf8")},
		stats.SourceCopilot:  {s.Hex("#134e4a"), s.Hex("#0f766e"), s.Hex("#14b8a6"), s.Hex("#2dd4bf")},
		stats.SourceZed:      {s.Hex("#0c4a6e"), s.Hex("#0369a1"), s.Hex("#0ea5e9"), s.Hex("#38bdf8")},
		stats.SourceGemini:   {s.Hex("#1e3a8a"), s.Hex("#1d4ed8"), s.Hex("#3b82f6"), s.Hex("#60a5fa")},
		stats.SourceCline:    {s.Hex("#701a75"), s.Hex("#a21caf"), s.Hex("#d946ef"), s.Hex("#e879f9")},
		stats.SourceRoo:      {s.Hex("#881337"), s.Hex("#be123c"), s.Hex("#f43f5e"), s.Hex("#fb7185")},
		stats.SourceQwen:     {s.Hex("#4c1d95"), s.Hex("#6d28d9"), s.Hex("#7c3aed"), s.Hex("#a78bfa")},
		stats.SourceDroid:    {s.Hex("#713f12"), s.Hex("#a16207"), s.Hex("#eab308"), s.Hex("#facc15")},
		stats.SourceAmp:      {s.Hex("#881337"), s.Hex("#e11d48"), s.Hex("#fb7185"), s.Hex("#fda4af")},
	}
	sourceLightRamps = map[stats.SourceKey][4]s.Color{
		stats.SourceAll:      {s.Hex("#dbeafe"), s.Hex("#93c5fd"), s.Hex("#2563eb"), s.Hex("#1d4ed8")},
		stats.SourceAgy:      {s.Hex("#fbd3bd"), s.Hex("#f49d70"), s.Hex("#e06324"), s.Hex("#b5400c")},
		stats.SourceCodex:    {s.Hex("#bbf7d0"), s.Hex("#6ee7b7"), s.Hex("#10b981"), s.Hex("#047857")},
		stats.SourceOMP:      {s.Hex("#ddd6fe"), s.Hex("#c4b5fd"), s.Hex("#8b5cf6"), s.Hex("#6d28d9")},
		stats.SourcePi:       {s.Hex("#fbcfe8"), s.Hex("#f9a8d4"), s.Hex("#ec4899"), s.Hex("#be185d")},
		stats.SourceClaude:   {s.Hex("#fde68a"), s.Hex("#fcd34d"), s.Hex("#f59e0b"), s.Hex("#b45309")},
		stats.SourceOpenCode: {s.Hex("#cffafe"), s.Hex("#67e8f9"), s.Hex("#06b6d4"), s.Hex("#0e7490")},
		stats.SourceCursor:   {s.Hex("#e0e7ff"), s.Hex("#a5b4fc"), s.Hex("#6366f1"), s.Hex("#4338ca")},
		stats.SourceCopilot:  {s.Hex("#ccfbf1"), s.Hex("#5eead4"), s.Hex("#14b8a6"), s.Hex("#0f766e")},
		stats.SourceZed:      {s.Hex("#e0f2fe"), s.Hex("#7dd3fc"), s.Hex("#0ea5e9"), s.Hex("#0369a1")},
		stats.SourceGemini:   {s.Hex("#dbeafe"), s.Hex("#93c5fd"), s.Hex("#3b82f6"), s.Hex("#1d4ed8")},
		stats.SourceCline:    {s.Hex("#fae8ff"), s.Hex("#f0abfc"), s.Hex("#d946ef"), s.Hex("#a21caf")},
		stats.SourceRoo:      {s.Hex("#ffe4e6"), s.Hex("#fda4af"), s.Hex("#f43f5e"), s.Hex("#be123c")},
		stats.SourceQwen:     {s.Hex("#ede9fe"), s.Hex("#c4b5fd"), s.Hex("#7c3aed"), s.Hex("#5b21b6")},
		stats.SourceDroid:    {s.Hex("#fef9c3"), s.Hex("#fde047"), s.Hex("#eab308"), s.Hex("#a16207")},
		stats.SourceAmp:      {s.Hex("#ffe4e6"), s.Hex("#fecdd3"), s.Hex("#fb7185"), s.Hex("#e11d48")},
	}
)

func sourceColor(sk stats.SourceKey) s.Color {
	switch sk {
	case stats.SourceCodex:
		return colorCodex
	case stats.SourceOMP:
		return colorOMP
	case stats.SourcePi:
		return colorPi
	case stats.SourceClaude:
		return colorClaude
	case stats.SourceOpenCode:
		return colorOpenCode
	case stats.SourceCursor:
		return colorCursor
	case stats.SourceCopilot:
		return colorCopilot
	case stats.SourceZed:
		return colorZed
	case stats.SourceGemini:
		return colorGemini
	case stats.SourceCline:
		return colorCline
	case stats.SourceRoo:
		return colorRoo
	case stats.SourceQwen:
		return colorQwen
	case stats.SourceDroid:
		return colorDroid
	case stats.SourceAmp:
		return colorAmp
	default:
		return colorAgy
	}
}

func sourceLabel(sk stats.SourceKey) string {
	switch sk {
	case stats.SourceAgy:
		return "Agy"
	case stats.SourceCodex:
		return "Codex"
	case stats.SourceOMP:
		return "OMP"
	case stats.SourcePi:
		return "Pi"
	case stats.SourceClaude:
		return "Claude"
	case stats.SourceOpenCode:
		return "OpenCode"
	case stats.SourceCursor:
		return "Cursor"
	case stats.SourceCopilot:
		return "Copilot"
	case stats.SourceZed:
		return "Zed"
	case stats.SourceGemini:
		return "Gemini"
	case stats.SourceCline:
		return "Cline"
	case stats.SourceRoo:
		return "Roo"
	case stats.SourceQwen:
		return "Qwen"
	case stats.SourceDroid:
		return "Droid"
	case stats.SourceAmp:
		return "Amp"
	default:
		return "全部"
	}
}

func heatmapColor(val, maxVal float64, dark bool, sk stats.SourceKey, accentIdx int) s.Color {
	if val <= 0 || maxVal <= 0 {
		if dark {
			return s.RGBA(255, 255, 255, 0.055)
		}
		return s.RGBA(15, 23, 42, 0.055)
	}
	ratio := val / maxVal
	idx := 0
	switch {
	case ratio >= 0.68:
		idx = 3
	case ratio >= 0.36:
		idx = 2
	case ratio >= 0.12:
		idx = 1
	default:
		idx = 0
	}
	if sk == stats.SourceAll {
		p := getAccentPreset(accentIdx)
		if dark {
			return p.DarkRamp[idx]
		}
		return p.LightRamp[idx]
	}
	if dark {
		if ramp, ok := sourceDarkRamps[sk]; ok {
			return ramp[idx]
		}
		return getAccentPreset(accentIdx).DarkRamp[idx]
	}
	if ramp, ok := sourceLightRamps[sk]; ok {
		return ramp[idx]
	}
	return getAccentPreset(accentIdx).LightRamp[idx]
}

// applyAccessibilityPrefs applies system HighContrast & TextScale without
// overwriting TokBar's explicit accent preset.
func applyAccessibilityPrefs(t *ui.Theme, prefs ui.Preferences) *ui.Theme {
	prefs.Accent = s.Color{}
	return t.WithPreferences(prefs)
}

func tokDarkTheme(accentIdx int, prefs ui.Preferences) *ui.Theme {
	p := getAccentPreset(accentIdx)
	t := *ui.DarkTheme()
	t.Dark = true
	t.Background = s.Hex("#16161a")
	t.Surface = s.RGBA(255, 255, 255, 0.06)
	t.SurfaceHover = s.RGBA(255, 255, 255, 0.10)
	t.SurfacePressed = s.RGBA(255, 255, 255, 0.15)
	t.Border = s.RGBA(255, 255, 255, 0.11)
	t.BorderStrong = s.RGBA(255, 255, 255, 0.24)
	t.Text = s.RGBA(255, 255, 255, 0.94)
	t.TextMuted = s.RGBA(255, 255, 255, 0.58)
	t.Accent = p.Accent
	t.AccentHover = p.Hover
	t.AccentPressed = p.Pressed
	t.AccentText = s.Hex("#ffffff")
	t.Focus = p.Accent.Alpha(0.65)
	t.Radius = 8
	t.Spacing = 4
	return applyAccessibilityPrefs(&t, prefs)
}

func tokLightTheme(accentIdx int, prefs ui.Preferences) *ui.Theme {
	p := getAccentPreset(accentIdx)
	t := *ui.LightTheme()
	t.Dark = false
	t.Background = s.Hex("#f5f5f7")
	t.Surface = s.RGBA(255, 255, 255, 0.78)
	t.SurfaceHover = s.RGBA(15, 23, 42, 0.055)
	t.SurfacePressed = s.RGBA(15, 23, 42, 0.09)
	t.Border = s.RGBA(15, 23, 42, 0.08)
	t.BorderStrong = s.RGBA(15, 23, 42, 0.18)
	t.Text = s.Hex("#111318")
	t.TextMuted = s.RGBA(17, 19, 24, 0.56)
	t.Accent = p.Accent
	t.AccentHover = p.Hover
	t.AccentPressed = p.Pressed
	t.AccentText = s.Hex("#ffffff")
	t.Focus = p.Accent.Alpha(0.60)
	t.Radius = 8
	t.Spacing = 4
	return applyAccessibilityPrefs(&t, prefs)
}
