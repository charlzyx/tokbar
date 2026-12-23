package main

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func mockSnapshot() *stats.Snapshot {
	now := time.Now()
	yesterday := now.Add(-24 * time.Hour)
	events := []stats.CachedEvent{
		{
			Source:     stats.SourceAgy,
			ConvKey:    "agy:conv-1",
			Timestamp:  yesterday.Unix(),
			Model:      "Gemini 4 Neon (High)",
			ReqID:      "r1",
			Input:      2_000_000,
			Output:     400_000,
			Thinking:   150_000,
			CacheRead:  18_000_000,
			DurationMs: 12000,
		},
		{
			Source:     stats.SourceAgy,
			ConvKey:    "agy:conv-2",
			Timestamp:  now.Unix(),
			Model:      "Claude Opus 5.5 (Medium)",
			ReqID:      "r2",
			Input:      500_000,
			Output:     100_000,
			CacheRead:  4_500_000,
			DurationMs: 7000,
		},
		{
			Source:    stats.SourceCodex,
			ConvKey:   "codex:t1",
			Timestamp: now.Unix(),
			Model:     "gpt-6.2-sol",
			Input:     1_000_000,
			Output:    500_000,
			CacheRead: 13_000_000,
		},
		{
			Source:    stats.SourceOMP,
			ConvKey:   "omp:o1",
			Timestamp: now.Unix(),
			Model:     "glm-5.2",
			Input:     800_000,
			Output:    200_000,
			CacheRead: 9_000_000,
		},
		{
			Source:    stats.SourcePi,
			ConvKey:   "pi:p1",
			Timestamp: now.Unix(),
			Model:     "coder",
			Input:     200_000,
			Output:    100_000,
			CacheRead: 1_700_000,
		},
		{
			Source:    stats.SourceClaude,
			ConvKey:   "claude:c1",
			Timestamp: now.Unix(),
			Model:     "codex/gpt-6-luna",
			Input:     300_000,
			Output:    100_000,
			CacheRead: 2_600_000,
		},
		{
			Source:    stats.SourceOpenCode,
			ConvKey:   "opencode:oc1",
			Timestamp: now.Unix(),
			Model:     "tokenhub/hy4-flash",
			Input:     100_000,
			Output:    50_000,
			CacheRead: 850_000,
		},
		{
			Source:    stats.SourceCursor,
			ConvKey:   "cursor:cur1",
			Timestamp: now.Unix(),
			Model:     "claude-sonnet-4",
			Input:     250_000,
			Output:    50_000,
			CacheRead: 700_000,
		},
	}
	meta := map[string]stats.SessionMeta{
		"agy:conv-1": {
			ConvKey:   "agy:conv-1",
			SessionID: "conv-1",
			Title:     "Menu bar token tracker",
			CWD:       "/Users/dev/tokbar",
		},
		"codex:t1": {
			ConvKey:   "codex:t1",
			SessionID: "t1",
			Title:     "Raycast Cmd+K palette",
			Preview:   "Search local coding sessions",
			CWD:       "/Users/dev/codex-app",
		},
		"claude:c1": {
			ConvKey:   "claude:c1",
			SessionID: "c1",
			Preview:   "Refactor Claude JSONL scanner",
			CWD:       "/Users/dev/claude-proj",
		},
	}
	return stats.BuildSnapshotFromEventsWithMeta(events, 2, 0, now, 12*time.Millisecond, meta)
}

func TestNativeView(t *testing.T) {
	a := newApp(mockSnapshot())
	hidden := false
	a.hide = func() { hidden = true }
	refreshed := false
	a.refresh = func() { refreshed = true }
	var layoutCalls []int
	a.setLayout = func(m int) { layoutCalls = append(layoutCalls, m) }
	var themeCalls []int
	a.setAppTheme = func(m int) { themeCalls = append(themeCalls, m) }

	tt := ui.NewTester(a.view, compactWidth, compactHeight)
	tt.SetVibrancy(true)
	tt.SetNativeGlass(true)

	// Default Bar-series accent is Sapphire Blue (index 1).
	if a.accentIdx.Peek() != defaultAccentIdx || getAccentPreset(a.accentIdx.Peek()).Key != "blue" {
		t.Fatalf("expected default Bar-series blue accent, got idx=%d (%s)", a.accentIdx.Peek(), getAccentPreset(a.accentIdx.Peek()).Key)
	}

	// 25.5M + 14.5M + 10.0M + 2.0M + 3.0M + 1.0M + 1.0M = 57.0M
	if !tt.HasText("TokBar") || !tt.HasText("57.0M") {
		t.Fatalf("expected combined total 57.0M in view, got texts: %q", tt.Texts())
	}

	// Relocated settings must NOT clutter the simplified 3-control header.
	for _, removed := range []string{"切换主题色", "切换主题", "切换 Dock 图标"} {
		if _, found := tt.Find(removed); found {
			t.Fatalf("expected relocated header control %q to be absent from slim header", removed)
		}
	}

	primaryChecks := []struct {
		pill string
		want string
	}{
		{"Agy", "25.5M"},
		{"Codex", "14.5M"},
		{"OMP", "10.0M"},
		{"Claude", "3.0M"},
		{"Pi", "2.0M"},
		{"Cursor", "1.0M"},
	}
	if tt.HasText("Amp") {
		t.Fatalf("expected 0-session source Amp to be auto-hidden from top pill strip")
	}
	if tt.HasText("OpenCode") || !tt.HasText("+1") {
		t.Fatalf("expected overflow source OpenCode to be folded behind +1, got texts: %q", tt.Texts())
	}
	for _, tc := range primaryChecks {
		if err := tt.Click(tc.pill); err != nil {
			t.Fatalf("click %s: %v", tc.pill, err)
		}
		if !tt.HasText(tc.want) {
			t.Fatalf("after clicking %s expected %s, got texts: %q", tc.pill, tc.want, tt.Texts())
		}
	}

	// Expand "+1", select folded OpenCode, then collapse while OpenCode stays active on Row 1.
	if err := tt.Click("+1"); err != nil {
		t.Fatalf("expand overflow sources: %v", err)
	}
	if !tt.HasText("OpenCode") || !tt.HasText("收起") {
		t.Fatalf("expected OpenCode and 收起 when expanded, got texts: %q", tt.Texts())
	}
	if err := tt.Click("OpenCode"); err != nil {
		t.Fatalf("click OpenCode: %v", err)
	}
	if !tt.HasText("1.0M") || !tt.HasText("tokenhub/hy4-flash") {
		t.Fatalf("after clicking OpenCode expected 1.0M & tokenhub/hy4-flash, got texts: %q", tt.Texts())
	}
	if err := tt.Click("收起"); err != nil {
		t.Fatalf("collapse overflow sources: %v", err)
	}
	if !tt.HasText("OpenCode") || !tt.HasText("+2") {
		t.Fatalf("expected active folded source OpenCode to remain visible on Row 1 with +2 when collapsed, got texts: %q", tt.Texts())
	}

	if err := tt.Click("全部"); err != nil {
		t.Fatal(err)
	}
	if tt.HasText("OpenCode") || !tt.HasText("Cursor") || !tt.HasText("+1") {
		t.Fatalf("expected OpenCode to fold back into +1 after switching back to 全部, got texts: %q", tt.Texts())
	}
	if err := tt.Click("今天"); err != nil {
		t.Fatal(err)
	}
	// Today excludes yesterday's 20.4M Agy -> 36.6M
	if !tt.HasText("36.6M") {
		t.Fatalf("expected today combined total 36.6M, got texts: %q", tt.Texts())
	}

	if err := tt.Click("时段"); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText("星期 × 时段") {
		t.Fatalf("expected hourly heatmap subtitle, got texts: %q", tt.Texts())
	}

	if err := tt.Click("刷新数据"); err != nil {
		t.Fatal(err)
	}
	if !refreshed {
		t.Fatal("expected refresh callback to be invoked")
	}

	// Switch to 趋势 tab -> 曲线 trend mode and back
	if err := tt.Click("趋势"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("曲线"); err != nil {
		t.Fatal(err)
	}
	if a.trendMode.Peek() != 1 {
		t.Fatalf("expected trendMode=1 after clicking 曲线")
	}
	if err := tt.Click("柱状"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("热力"); err != nil {
		t.Fatal(err)
	}

	// Toggle 紧凑 <-> 舒适 layout
	if err := tt.Click("切换布局"); err != nil {
		t.Fatal(err)
	}
	if len(layoutCalls) != 1 || layoutCalls[0] != 1 {
		t.Fatalf("expected layout switch to 1 (舒适), calls=%v", layoutCalls)
	}
	if err := tt.Click("切换布局"); err != nil {
		t.Fatal(err)
	}
	if len(layoutCalls) != 2 || layoutCalls[1] != 0 {
		t.Fatalf("expected layout switch back to 0 (紧凑), calls=%v", layoutCalls)
	}

	// Relocated tray-menu theme/accent switches propagate cleanly through signals & app theme hook.
	a.themeMode.Set(1)
	a.accentIdx.Set(0)
	tt.Frame()
	if len(themeCalls) == 0 || themeCalls[len(themeCalls)-1] != 1 {
		t.Fatalf("expected setAppTheme to sync themeMode=1, calls=%v", themeCalls)
	}
	if a.accentIdx.Peek() != 0 {
		t.Fatalf("expected accentIdx=0, got %d", a.accentIdx.Peek())
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("signals read outside bindings at %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects in TestNativeView: %v", se)
	}
	_ = hidden
}

func TestPrefsDefaultSapphireBlueAndPreserveSaved(t *testing.T) {
	// Fresh install defaults to Bar-series Sapphire Blue (index 1).
	def := defaultUserPrefs()
	if def.AccentIdx != defaultAccentIdx || getAccentPreset(def.AccentIdx).Key != "blue" {
		t.Fatalf("expected default accent blue (%d), got %+v", defaultAccentIdx, def)
	}
	// Existing saved prefs with accent_idx: 0 (Warm Orange) must be preserved.
	saved := parseUserPrefs([]byte(`{"theme_mode": 1, "accent_idx": 0}`))
	if saved.ThemeMode != 1 || saved.AccentIdx != 0 {
		t.Fatalf("expected preserved saved prefs {1, 0}, got %+v", saved)
	}
	// Legacy JSON omitting accent_idx defaults to Sapphire Blue.
	partial := parseUserPrefs([]byte(`{"theme_mode": 2}`))
	if partial.ThemeMode != 2 || partial.AccentIdx != defaultAccentIdx {
		t.Fatalf("expected partial prefs to default accent to %d, got %+v", defaultAccentIdx, partial)
	}
}

func TestLiquidGlassRootAndReduceTransparency(t *testing.T) {
	a := newApp(mockSnapshot())
	tt := ui.NewTester(a.view, compactWidth, compactHeight)

	// 1. Vibrancy enabled + ReduceTransparency off -> e.root corner must be transparent so NSGlassEffectView shows through.
	tt.SetVibrancy(true)
	tt.SetNativeGlass(true)
	tt.SetPreferences(ui.Preferences{ReduceTransparency: false})
	tt.Frame()
	if alpha := tt.Image().RGBAAt(2, 2).A; alpha != 0 {
		t.Fatalf("expected transparent root pixel (alpha=0) under VibrancyGlass, got alpha=%d", alpha)
	}

	// 2. ReduceTransparency enabled -> opaque colRootBg fallback.
	tt.SetPreferences(ui.Preferences{ReduceTransparency: true})
	tt.Frame()
	if alpha := tt.Image().RGBAAt(2, 2).A; alpha != 255 {
		t.Fatalf("expected opaque root pixel (alpha=255) under ReduceTransparency, got alpha=%d", alpha)
	}

	// 3. Vibrancy disabled + ReduceTransparency off -> opaque colRootBg fallback.
	tt.SetPreferences(ui.Preferences{ReduceTransparency: false})
	tt.SetVibrancy(false)
	tt.Frame()
	if alpha := tt.Image().RGBAAt(2, 2).A; alpha != 255 {
		t.Fatalf("expected opaque root pixel (alpha=255) when vibrancy is off, got alpha=%d", alpha)
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("signals read outside bindings: %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects: %v", se)
	}
}

func TestModelsCardLiveUpdateAndExpand(t *testing.T) {
	now := time.Now()
	buildSnap := func(firstModelTokens int64, count int) *stats.Snapshot {
		events := make([]stats.CachedEvent, 0, count)
		for i := 0; i < count; i++ {
			tok := int64(count-i) * 1_000_000
			if i == 0 {
				tok = firstModelTokens
			}
			events = append(events, stats.CachedEvent{
				Source:    stats.SourceCodex,
				ConvKey:   fmt.Sprintf("codex:m-%02d", i),
				Timestamp: now.Add(-time.Duration(i) * time.Minute).Unix(),
				Model:     fmt.Sprintf("model-%02d", i),
				Input:     tok / 10,
				CacheRead: tok - tok/10,
			})
		}
		return stats.BuildSnapshotFromEvents(events, count, 0, now, 3*time.Millisecond)
	}

	a := newApp(buildSnap(25_000_000, 18))
	tt := ui.NewTester(a.comfyView, comfyWidth, comfyHeight)
	tt.SetVibrancy(true)
	tt.SetNativeGlass(true)

	// Initial render caps to Top 15 models and shows expand button.
	if !tt.HasText("model-00") || !tt.HasText("25.0M") {
		t.Fatalf("expected top model-00 with 25.0M, got texts: %q", tt.Texts())
	}
	if tt.HasText("model-17") {
		t.Fatalf("expected model-17 to be collapsed behind Top 15 cap")
	}
	if !tt.HasText("展开全部 18 个模型") {
		t.Fatalf("expected expand toggle for 18 models, got texts: %q", tt.Texts())
	}

	// Updating snapSig with new token count for existing model-00 MUST update live (no stale closure).
	a.snapSig.Set(buildSnap(88_000_000, 18))
	tt.Frame()
	if !tt.HasText("88.0M") {
		t.Fatalf("expected model-00 token text to live-update to 88.0M, got texts: %q", tt.Texts())
	}

	// Scroll to the bottom of Top 15, expand to reveal model-17, then collapse again.
	scrollPt := ui.Point{X: comfyWidth / 2, Y: comfyHeight / 2}
	tt.Scroll(scrollPt, 0, 800)
	if err := tt.Click("展开或收起全部模型"); err != nil {
		t.Fatalf("expand models: %v", err)
	}
	tt.Scroll(scrollPt, 0, 800)
	if !tt.HasText("model-17") || !tt.HasText("收起模型列表") {
		t.Fatalf("expected model-17 and collapse label after expanding, got texts: %q", tt.Texts())
	}
	if err := tt.Click("展开或收起全部模型"); err != nil {
		t.Fatalf("collapse models: %v", err)
	}
	if tt.HasText("model-17") {
		t.Fatalf("expected model-17 to hide after collapsing")
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("signals read outside bindings: %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects: %v", se)
	}
}

func TestSearchView(t *testing.T) {
	snap := mockSnapshot()
	idx, err := stats.OpenSearchIndex(":memory:")
	if err != nil {
		t.Fatalf("OpenSearchIndex(:memory:): %v", err)
	}
	defer idx.Close()
	if _, _, err := idx.SyncSnapshot(snap, nil); err != nil {
		t.Fatalf("SyncSnapshot: %v", err)
	}

	a := newApp(snap)
	a.searchIdx = idx
	var copied []string
	var opened []string
	a.copyText = func(s string) { copied = append(copied, s) }
	a.openDir = func(s string) { opened = append(opened, s) }

	tt := ui.NewTester(a.view, compactWidth, compactHeight)
	tt.SetVibrancy(true)
	tt.SetNativeGlass(true)

	flushSearch := func() {
		t.Helper()
		tt.Advance(searchTypingDelay + 4*time.Millisecond)
		deadline := time.Now().Add(2 * time.Second)
		for a.searchPending.Load() > 0 {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for async search worker")
			}
			runtime.Gosched()
		}
		tt.Frame()
	}

	if !tt.HasText("⌘K") {
		t.Fatalf("expected header search pill with Cmd+K badge, got texts: %q", tt.Texts())
	}

	if err := tt.Click("搜索会话"); err != nil {
		t.Fatalf("open search: %v", err)
	}
	if !tt.HasText("Esc") {
		t.Fatalf("expected Esc toggle badge in search mode, got texts: %q", tt.Texts())
	}
	// Instant first-frame fallback displays all sessions before async FTS even completes.
	if !tt.HasText("8 / 8") {
		t.Fatalf("expected all 8 sessions matched on first frame, got texts: %q", tt.Texts())
	}
	if !tt.HasText("Raycast Cmd+K palette") {
		t.Fatalf("expected codex session title in list, got texts: %q", tt.Texts())
	}
	flushSearch()

	// Filter by FTS5 query matching codex user preview ("Search local coding sessions")
	tt.Type("coding")
	flushSearch()
	if !tt.HasText("1 / 8") || !tt.HasText("你") {
		t.Fatalf("expected FTS5 match snippet with 你 badge, got texts: %q", tt.Texts())
	}
	if err := tt.Click("清空搜索"); err != nil {
		t.Fatalf("clear query: %v", err)
	}
	flushSearch()

	// Filter by source pill (Codex)
	if err := tt.Click("Codex"); err != nil {
		t.Fatalf("click Codex pill: %v", err)
	}
	flushSearch()
	if !tt.HasText("Codex · 1 / 8") {
		t.Fatalf("expected filtered codex count, got texts: %q", tt.Texts())
	}

	// Trigger primary action: Copy Resume Command
	if err := tt.Click("复制命令"); err != nil {
		t.Fatalf("click 复制命令: %v", err)
	}
	if len(copied) != 1 || copied[0] != "cd /Users/dev/codex-app && codex resume t1" {
		t.Fatalf("unexpected copied resume command: %v", copied)
	}

	// Trigger open directory
	if err := tt.Click("打开目录"); err != nil {
		t.Fatalf("click 打开目录: %v", err)
	}
	if len(opened) != 1 || opened[0] != "/Users/dev/codex-app" {
		t.Fatalf("unexpected opened dirs: %v", opened)
	}

	// Toggle sort pills (最近 -> 用量 -> 相关) under 全部 and exit search mode
	if err := tt.Click("全部"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("最近"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("用量"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("相关"); err != nil {
		t.Fatal(err)
	}
	flushSearch()
	if err := tt.Click("搜索会话"); err != nil {
		t.Fatalf("close search: %v", err)
	}
	if !tt.HasText("总消耗") {
		t.Fatalf("expected return to stats overview, got texts: %q", tt.Texts())
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("signals read outside bindings in TestSearchView at %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects in TestSearchView: %v", se)
	}
}

func TestChartHover(t *testing.T) {
	a := newApp(mockSnapshot())
	tt := ui.NewTester(a.view, compactWidth, compactHeight)
	tt.SetVibrancy(true)
	tt.SetNativeGlass(true)

	// 1. Hover over center of heatmap calendar canvas
	if err := tt.Hover("活跃热力画布"); err != nil {
		t.Fatalf("hover heatmap: %v", err)
	}
	if a.heatHover.Peek() == "" {
		t.Fatalf("expected non-empty heatHover after moving over heatmap cell")
	}

	// 2. Switch to weekday x hour mode and hover again
	if err := tt.Click("时段"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Hover("活跃热力画布"); err != nil {
		t.Fatalf("hover weekday-hour heatmap: %v", err)
	}
	if a.heatHover.Peek() == "" {
		t.Fatalf("expected non-empty heatHover in weekday x hour mode")
	}

	// 3. Switch to 趋势 tab and hover daily trend bar directly without scrolling outer page
	if err := tt.Click("趋势"); err != nil {
		t.Fatal(err)
	}
	trendRect, ok := tt.Find("每日趋势画布")
	if !ok {
		t.Fatalf("could not find 每日趋势画布")
	}
	tt.MoveTo(ui.Point{X: trendRect.X + 80, Y: trendRect.Center().Y})
	if a.dailyHover.Peek() == "" {
		t.Fatalf("expected non-empty dailyHover in 柱状 mode (rect=%+v)", trendRect)
	}

	// 4. Switch to 曲线 mode and hover curve directly
	if err := tt.Click("曲线"); err != nil {
		t.Fatal(err)
	}
	trendRect, ok = tt.Find("每日趋势画布")
	if !ok {
		t.Fatalf("could not find 每日趋势画布 in curve mode")
	}
	tt.MoveTo(ui.Point{X: trendRect.X + 80, Y: trendRect.Center().Y})
	if a.dailyHover.Peek() == "" {
		t.Fatalf("expected non-empty dailyHover in 曲线 mode (rect=%+v)", trendRect)
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("signals read outside bindings in TestChartHover at %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects in TestChartHover: %v", se)
	}
}

func TestChartFloatingTipBounds(t *testing.T) {
	var ctx *ui.Context
	tt := ui.NewTester(func() {
		ctx = ui.Current()
		ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill))
	}, compactWidth, compactHeight)
	tt.Frame()
	if ctx == nil {
		t.Fatal("missing ui.Context")
	}

	tipStyle := s.Of(s.FontSize(11), s.FontWeight(s.Medium), s.FontFeatures("tnum"))
	// Repro from live QA: daily trend tooltip in both Comfy (368px canvas) and Compact (388px canvas).
	repro := formatDayInfo("2026-12-10", true, stats.DayStats{
		Day:       "2026-12-10",
		CacheRead: 644_700_000,
		Input:     39_800_000,
		Output:    4_100_000,
	})
	for _, canvasW := range []float32{368, 388} {
		maxTextW := canvasW - 4 - 16
		lay, truncated := shapeFloatingTipText(ctx, repro, tipStyle, maxTextW)
		if truncated {
			t.Fatalf("expected compact day tooltip %q to fit %.0fpx canvas without truncation (maxTextW=%.1f, width=%.1f)", repro, canvasW, maxTextW, lay.Width)
		}
		if lay.Width > maxTextW {
			t.Fatalf("tooltip width %.1f exceeds maxTextW %.1f on %.0fpx canvas", lay.Width, maxTextW, canvasW)
		}
	}

	// Extreme long string must cleanly clamp within maxTextW with ellipsis.
	huge := strings.Repeat("2026-12-10 · 999.9B · ", 8)
	maxTextW := float32(348)
	lay, truncated := shapeFloatingTipText(ctx, huge, tipStyle, maxTextW)
	if !truncated {
		t.Fatalf("expected extreme tooltip string to be truncated")
	}
	if lay.Width > maxTextW {
		t.Fatalf("clamped tooltip width %.1f still exceeds maxTextW %.1f", lay.Width, maxTextW)
	}
}

func TestWindowDragTitleBarAndWholeScroll(t *testing.T) {
	now := time.Now()
	var events []stats.CachedEvent
	for i := 0; i < 12; i++ {
		events = append(events, stats.CachedEvent{
			Source:    stats.SourceCodex,
			ConvKey:   fmt.Sprintf("codex:scroll-%02d", i),
			Timestamp: now.Add(-time.Duration(i) * time.Hour).Unix(),
			Model:     fmt.Sprintf("scroll-model-%02d", i),
			Input:     100_000,
			Output:    50_000,
			CacheRead: 500_000,
		})
	}
	snap := stats.BuildSnapshotFromEvents(events, 12, 0, now, 5*time.Millisecond)

	// 1. Compact popover: header drag region + whole-body scroll from middle of dashboard
	aPop := newApp(snap)
	ttPop := ui.NewTester(aPop.popoverView, compactWidth, compactHeight)
	ttPop.SetVibrancy(true)
	ttPop.SetNativeGlass(true)

	dragPt := ui.Point{X: 160, Y: 20}
	if !ttPop.DragRegionAt(dragPt) {
		t.Fatalf("expected header drag region at %+v in Compact popover", dragPt)
	}
	scrollPt := ui.Point{X: 200, Y: 220}
	if !ttPop.SurfaceScrollsAt(scrollPt, -60) {
		t.Fatalf("expected whole-body vertical scroll at %+v in Compact popover", scrollPt)
	}
	ttPop.Scroll(scrollPt, 0, 320)
	if !ttPop.HasText("scroll-model-11") {
		t.Fatalf("expected scrolling whole body to reveal bottom model scroll-model-11, got texts: %q", ttPop.Texts())
	}
	if u := ttPop.Untracked(); len(u) > 0 {
		t.Fatalf("untracked signal reads in Compact popover: %v", u)
	}

	// 2. Comfortable standalone window: traffic-light clearance + header drag + whole-body scroll
	aComfy := newApp(snap)
	ttComfy := ui.NewTester(aComfy.comfyView, comfyWidth, comfyHeight)
	ttComfy.SetVibrancy(true)
	ttComfy.SetNativeGlass(true)
	ttComfy.SetTitleBar(ui.TitleBar{Height: 38, Left: 76, Bottom: 28})
	ttComfy.Frame()

	iconRect, ok := ttComfy.Find("TokBar 图标")
	if !ok {
		t.Fatalf("expected TokBar 图标 in Comfortable view")
	}
	if iconRect.X < 76+14 {
		t.Fatalf("expected TokBar icon (X=%.1f) to leave >=14pt breathing room after traffic lights Left=76", iconRect.X)
	}
	brandRect, ok := ttComfy.Find("TokBar")
	if !ok {
		t.Fatalf("expected TokBar brand in Comfortable view")
	}
	if brandRect.X < iconRect.X+iconRect.W {
		t.Fatalf("expected TokBar text (X=%.1f) to follow icon right edge (%.1f)", brandRect.X, iconRect.X+iconRect.W)
	}
	for _, comfyDragPt := range []ui.Point{{X: 360, Y: 6}, {X: 360, Y: 20}} {
		if !ttComfy.DragRegionAt(comfyDragPt) {
			t.Fatalf("expected header drag region at %+v in Comfortable window", comfyDragPt)
		}
	}
	if !ttComfy.SurfaceScrollsAt(scrollPt, -60) {
		t.Fatalf("expected whole-body vertical scroll at %+v in Comfortable window", scrollPt)
	}
	if u := ttComfy.Untracked(); len(u) > 0 {
		t.Fatalf("untracked signal reads in Comfortable window: %v", u)
	}
}

func TestRenderVisualPreviews(t *testing.T) {
	outDir := os.Getenv("AGYCOUNT_PREVIEW_DIR")
	if outDir == "" {
		return
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var events []stats.CachedEvent
	meta := map[string]stats.SessionMeta{}
	sources := []struct {
		sk    stats.SourceKey
		model string
		base  int64
	}{
		{stats.SourceAgy, "Gemini 4 Neon (High)", 6_000_000},
		{stats.SourceCodex, "gpt-6.1-sol", 12_000_000},
		{stats.SourceOMP, "deepseek-v4-pro", 4_500_000},
		{stats.SourcePi, "coder", 2_200_000},
		{stats.SourceClaude, "claude-opus", 1_400_000},
		{stats.SourceCursor, "claude-sonnet-4", 1_900_000},
		{stats.SourceCopilot, "gpt-5.3-codex", 1_200_000},
		{stats.SourceGemini, "gemini-2.5-pro", 1_100_000},
		{stats.SourceOpenCode, "gpt-5", 800_000},
	}
	for d := 0; d < 160; d++ {
		ts := now.Add(-time.Duration(d*24) * time.Hour).Unix()
		for si, s := range sources {
			if (d+si)%3 == 0 && d > 12 {
				continue
			}
			mult := int64(1 + (d*7+si*3)%6)
			ck := string(s.sk) + ":" + time.Unix(ts, 0).Format("20060102")
			events = append(events, stats.CachedEvent{
				Source:     s.sk,
				ConvKey:    ck,
				Timestamp:  ts,
				Model:      s.model,
				Input:      s.base * mult / 10,
				Output:     s.base * mult / 20,
				CacheRead:  s.base * mult,
				DurationMs: 3200,
			})
			meta[ck] = stats.SessionMeta{
				ConvKey:   ck,
				SessionID: ck,
				Title:     "会话示例 · " + s.model,
				Preview:   "排查菜单栏液态玻璃与热力图布局比例",
				CWD:       "/Users/dev/tokbar",
			}
		}
	}
	snap := stats.BuildSnapshotFromEventsWithMeta(events, 120, 0, now, 28*time.Millisecond, meta)
	statsSnap := snap
	if os.Getenv("AGYCOUNT_PREVIEW_REAL") == "1" {
		realSnap, err := stats.Scan(stats.DefaultSources())
		if err != nil {
			t.Fatalf("real local scan failed: %v", err)
		}
		statsSnap = realSnap
	}

	savePNG := func(tt *ui.Tester, name string) {
		tt.SetScale(4)
		tt.Frame()
		tt.Frame()
		f, err := os.Create(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, tt.Image()); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Compact Heatmap mode (436x612, Light theme, collapsed +N)
	a1 := newApp(statsSnap)
	a1.themeMode.Set(2) // Light
	tt1 := ui.NewTester(a1.view, compactWidth, compactHeight)
	savePNG(tt1, "preview_compact_heat.png")
	a1.sourcesExpanded.Set(true)
	savePNG(tt1, "preview_compact_expanded.png")

	// 2. Compact Curve Trend mode (436x612, Dark theme)
	a1b := newApp(statsSnap)
	a1b.themeMode.Set(1) // Dark
	a1b.compactChartTab.Set(1)
	a1b.trendMode.Set(1)
	tt1b := ui.NewTester(a1b.view, compactWidth, compactHeight)
	savePNG(tt1b, "preview_compact_trend.png")

	// 3. Comfortable Standalone Window + Curve mode (824x736, with macOS traffic-light clearance)
	a2 := newApp(statsSnap)
	a2.themeMode.Set(2)
	a2.trendMode.Set(1)
	tt2 := ui.NewTester(a2.comfyView, comfyWidth, comfyHeight)
	tt2.SetTitleBar(ui.TitleBar{Height: 38, Left: 76, Bottom: 28})
	savePNG(tt2, "preview_comfy_curve.png")

	// 4. Compact Cmd+K Search mode (sanitized demo sessions to avoid leaking private paths)
	// Click a hit row so the ui.List itself holds keyboard focus (regression check for row contrast).
	a3 := newApp(snap)
	a3.themeMode.Set(1) // Dark
	a3.searchOpen.Set(true)
	a3.searchQuery.Set("热力图")
	tt3 := ui.NewTester(a3.view, compactWidth, compactHeight)
	tt3.Frame()
	if hitRect, ok := tt3.Find("会话示例 · gpt-6.1-sol"); ok {
		tt3.ClickAt(hitRect.Center())
	}
	savePNG(tt3, "preview_compact_search.png")

	a3l := newApp(snap)
	a3l.themeMode.Set(2) // Light
	a3l.searchOpen.Set(true)
	a3l.searchQuery.Set("热力图")
	tt3l := ui.NewTester(a3l.view, compactWidth, compactHeight)
	tt3l.Frame()
	if hitRect, ok := tt3l.Find("会话示例 · gpt-6.1-sol"); ok {
		tt3l.ClickAt(hitRect.Center())
	}
	savePNG(tt3l, "preview_compact_search_light.png")

	// 5. Comfortable Cmd+K Search mode
	a4 := newApp(snap)
	a4.themeMode.Set(1) // Dark
	a4.searchOpen.Set(true)
	a4.searchQuery.Set("热力图")
	tt4 := ui.NewTester(a4.comfyView, comfyWidth, comfyHeight)
	tt4.SetTitleBar(ui.TitleBar{Height: 38, Left: 76, Bottom: 28})
	savePNG(tt4, "preview_comfy_search.png")
}

func TestSearchListFocusedRowContrast(t *testing.T) {
	for _, tc := range []struct {
		name      string
		themeMode int
		checkRGB  func(r, g, b uint8) error
	}{
		{
			name:      "light",
			themeMode: 2,
			checkRGB: func(r, g, b uint8) error {
				// Over light opaque glass plate (#fff@88% on #f5f5f7), 18% Sapphire Blue (#2563eb)
				// must blend to a soft ice-blue tint — never solid #2563eb (37, 99, 235).
				if r < 180 || g < 195 || b < 220 {
					return fmt.Errorf("light focused row bg rgb(%d,%d,%d) is too dark/saturated for dark/muted text", r, g, b)
				}
				return nil
			},
		},
		{
			name:      "dark",
			themeMode: 1,
			checkRGB: func(r, g, b uint8) error {
				// Over dark opaque plate (#202026), 18% Sapphire Blue (#2563eb) must stay a subtle
				// translucent tint (~rgb(33,44,74)) — never solid #2563eb (37, 99, 235).
				if b >= 140 || g >= 90 {
					return fmt.Errorf("dark focused row bg rgb(%d,%d,%d) leaked solid accent fill", r, g, b)
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp(mockSnapshot())
			a.themeMode.Set(tc.themeMode)
			a.searchOpen.Set(true)

			tt := ui.NewTester(a.view, compactWidth, compactHeight)
			tt.SetVibrancy(false) // deterministic opaque backdrop for exact pixel assertions
			tt.Frame()

			rowTextRect, ok := tt.Find("Raycast Cmd+K palette")
			if !ok {
				t.Fatalf("expected Codex search hit row, got texts: %q", tt.Texts())
			}
			// Click the row so ui.List takes keyboard focus AND selects codex:t1.
			tt.ClickAt(rowTextRect.Center())
			tt.Frame()
			if got := a.selectedSessKey.Peek(); got != "codex:t1" {
				t.Fatalf("expected clicked row codex:t1 to be selected, got %q", got)
			}

			// Sample inside the selected row's top padding area (away from text glyphs).
			sampleX := int(rowTextRect.X + 4)
			sampleY := int(rowTextRect.Y - 4)
			px := tt.Image().RGBAAt(sampleX, sampleY)
			if err := tc.checkRGB(px.R, px.G, px.B); err != nil {
				t.Fatalf("sample (%d,%d): %v (rgba=%+v)", sampleX, sampleY, err, px)
			}

			// Verify arrow key navigation still works while the list holds keyboard focus.
			tt.Key(0, ui.KeyDown)
			tt.Frame()
			if a.selectedSessKey.Peek() == "codex:t1" {
				t.Fatalf("expected KeyDown on focused search list to advance selection past codex:t1")
			}

			if u := tt.Untracked(); len(u) > 0 {
				t.Fatalf("untracked signal reads: %v", u)
			}
			if se := tt.StaticEffects(); len(se) > 0 {
				t.Fatalf("static effects: %v", se)
			}
		})
	}
}

func TestSourceStripOverflowBounds(t *testing.T) {
	now := time.Now()
	ranked := []struct {
		sk     stats.SourceKey
		tokens int64
	}{
		{stats.SourceAgy, 240_000_000},
		{stats.SourceCodex, 170_000_000},
		{stats.SourceClaude, 90_000_000},
		{stats.SourceCursor, 60_000_000},
		{stats.SourceCopilot, 45_000_000},
		{stats.SourceZed, 30_000_000},
		{stats.SourceOMP, 20_000_000},
		{stats.SourcePi, 12_000_000},
		{stats.SourceOpenCode, 8_000_000},
	}
	events := make([]stats.CachedEvent, 0, len(ranked))
	for i, r := range ranked {
		events = append(events, stats.CachedEvent{
			Source:    r.sk,
			ConvKey:   fmt.Sprintf("%s:s%d", r.sk, i),
			Timestamp: now.Unix(),
			Model:     "test-model",
			Input:     r.tokens / 10,
			CacheRead: r.tokens * 9 / 10,
		})
	}
	snap := stats.BuildSnapshotFromEvents(events, len(events), 0, now, 4*time.Millisecond)

	a := newApp(snap)
	tt := ui.NewTester(a.view, compactWidth, compactHeight)

	// Top sources by usage appear on Row 1 without clipping; overflow folds behind +N.
	allRect, ok := tt.Find("全部")
	if !ok {
		t.Fatal("missing 全部 pill")
	}
	plusRect, ok := tt.Find("展开更多来源")
	if !ok {
		t.Fatalf("missing +N expand button, texts: %q", tt.Texts())
	}
	if plusRect.X+plusRect.W > float32(compactWidth-13)+0.5 {
		t.Fatalf("+N button right edge %.1f exceeds container right edge %d", plusRect.X+plusRect.W, compactWidth-13)
	}
	if diff := plusRect.Y - allRect.Y; diff < -1 || diff > 1 {
		t.Fatalf("expected +N button on same single row as 全部 (allY=%.1f, plusY=%.1f)", allRect.Y, plusRect.Y)
	}

	// Expand, pick long-named overflow source OpenCode, then collapse and verify single-row bounds still hold.
	if err := tt.Click("展开更多来源"); err != nil {
		t.Fatalf("expand: %v", err)
	}
	for _, r := range ranked {
		lbl := sourceLabel(r.sk)
		rect, found := tt.Find(lbl)
		if !found {
			t.Fatalf("expanded strip missing %s", lbl)
		}
		if rect.X+rect.W > float32(compactWidth-13)+0.5 {
			t.Fatalf("expanded pill %s right edge %.1f overflows container", lbl, rect.X+rect.W)
		}
	}
	if err := tt.Click("OpenCode"); err != nil {
		t.Fatalf("click OpenCode: %v", err)
	}
	if err := tt.Click("收起更多来源"); err != nil {
		t.Fatalf("collapse: %v", err)
	}
	ocRect, ok := tt.Find("OpenCode")
	if !ok {
		t.Fatalf("expected active OpenCode pill to stay visible when collapsed, texts: %q", tt.Texts())
	}
	plusRect, ok = tt.Find("展开更多来源")
	if !ok {
		t.Fatal("expected +N button after collapsing")
	}
	if diff := ocRect.Y - allRect.Y; diff < -1 || diff > 1 {
		t.Fatalf("expected active OpenCode on Row 1 (allY=%.1f, ocY=%.1f)", allRect.Y, ocRect.Y)
	}
	if plusRect.X+plusRect.W > float32(compactWidth-13)+0.5 || ocRect.X+ocRect.W > plusRect.X+0.5 {
		t.Fatalf("collapsed row with OpenCode overflows: oc=%+v plus=%+v", ocRect, plusRect)
	}

	if u := tt.Untracked(); len(u) > 0 {
		t.Fatalf("untracked signal reads: %v", u)
	}
	if se := tt.StaticEffects(); len(se) > 0 {
		t.Fatalf("static effects: %v", se)
	}
}

func TestPostUIAndAnyWindowVisibleNoDeadlockOrRace(t *testing.T) {
	a := newApp(mockSnapshot())
	ttPop := ui.NewTester(a.popoverView, compactWidth, compactHeight)
	ttComfy := ui.NewTester(a.comfyView, comfyWidth, comfyHeight)
	ttPop.Frame()
	ttComfy.Frame()
	a.hasWindows.Store(true)

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if i%2 == 0 {
					a.comfyVisible.Store(id%2 == 0)
					a.winVisible.Store(id%2 != 0)
				}
				_ = a.anyWindowVisible()
				_ = a.shouldPushUI()
				a.postUI(func() {})
				a.flushSnapToUI()
			}
		}(g)
	}
	wg.Wait()
}
