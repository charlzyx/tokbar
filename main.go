package main

import (
	_ "embed"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"agycount/internal/stats"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed resources/tray-icon.png
var trayIconPNG []byte

//go:embed resources/icon-dock-light.png
var dockIconLightPNG []byte

//go:embed resources/icon-dock-dark.png
var dockIconDarkPNG []byte

const (
	compactWidth  = 436
	compactHeight = 612
	comfyWidth    = 824
	comfyHeight   = 736

	visiblePollInterval = 2 * time.Minute
	hiddenPollInterval  = 6 * time.Minute
)

var (
	dockVisibleFlag atomic.Bool
	quitStopCh      = make(chan struct{})
)

func (a *app) getSearchIdx() *stats.SearchIndex {
	a.mu.Lock()
	idx := a.searchIdx
	a.mu.Unlock()
	return idx
}

func (a *app) setSearchIdx(idx *stats.SearchIndex) {
	a.mu.Lock()
	a.searchIdx = idx
	a.mu.Unlock()
}

func (a *app) anyWindowVisible() bool {
	return a.winVisible.Load() || a.comfyVisible.Load()
}

func (a *app) shouldPushUI() bool {
	return !a.hasWindows.Load() || a.anyWindowVisible()
}

func (a *app) flushSnapToUI() {
	a.mu.Lock()
	snap := a.latestSnap
	a.mu.Unlock()
	if snap == nil {
		return
	}
	a.postUI(func() {
		if a.snapSig.Peek() != snap {
			a.snapSig.Set(snap)
		}
	})
}

func (a *app) triggerScan(force bool) {
	a.mu.Lock()
	if a.scanningFlag {
		a.mu.Unlock()
		return
	}
	if !force && a.latestSnap != nil && time.Since(a.latestSnap.GeneratedAt) < 30*time.Second {
		a.mu.Unlock()
		return
	}
	a.scanningFlag = true
	a.mu.Unlock()

	if a.shouldPushUI() {
		a.postUI(func() { a.scanningSig.Set(true) })
	}

	go func() {
		opts := stats.DefaultScanOptions()
		opts.AsyncCacheSave = true
		snap, err := stats.ScanWithOptions(opts)
		now := time.Now()
		a.mu.Lock()
		a.scanningFlag = false
		a.lastScanAt = now
		if err == nil && snap != nil {
			a.latestSnap = snap
		}
		a.mu.Unlock()

		visible := a.shouldPushUI()
		a.postUI(func() {
			if visible && err == nil && snap != nil {
				a.snapSig.Set(snap)
			}
			a.scanningSig.Set(false)
		})
		if err == nil && snap != nil {
			a.updateTrayText(snap)
			a.syncSearchIndex(snap)
			if len(snap.PendingZst) > 0 {
				a.startBackfill(snap.PendingZst, snap.CodexCachedZst, snap.CodexTotalZst)
			} else {
				a.postUI(func() { a.backfillSig.Set("") })
				if !a.anyWindowVisible() {
					debug.FreeOSMemory()
				}
			}
		}
	}()
}

func (a *app) syncSearchIndex(snap *stats.Snapshot) {
	idx := a.getSearchIdx()
	if idx == nil || snap == nil {
		return
	}
	indexed, total, err := idx.SyncSnapshot(snap, stats.DefaultSources())
	if err != nil {
		return
	}
	a.postUI(func() {
		a.indexRevSig.Update(func(v int) int { return v + 1 })
		a.indexStatusSig.Set(formatIndexStatus(indexed, total, indexed < total))
	})
	if indexed < total {
		a.startSearchBodyIndexer()
	}
}

func formatIndexStatus(indexed, total int, building bool) string {
	if building && total > 0 && indexed < total {
		return fmt.Sprintf("索引 %s/%s…", stats.FormatNumber(int64(indexed)), stats.FormatNumber(int64(total)))
	}
	return ""
}

func (a *app) startSearchBodyIndexer() {
	idx := a.getSearchIdx()
	if idx == nil {
		return
	}
	a.mu.Lock()
	if a.bodyIndexing {
		a.mu.Unlock()
		return
	}
	a.bodyIndexing = true
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			a.bodyIndexing = false
			a.mu.Unlock()
		}()

		const batchSize = 60
		var lastRevBump time.Time
		for {
			select {
			case <-quitStopCh:
				return
			default:
			}
			processed, remaining, err := idx.IndexBodyBatch(batchSize)
			if err != nil {
				return
			}
			indexed, total, _ := idx.Stats()
			done := processed == 0 || remaining == 0
			bumpRev := done || time.Since(lastRevBump) >= 450*time.Millisecond
			if bumpRev {
				lastRevBump = time.Now()
			}
			a.postUI(func() {
				if bumpRev {
					a.indexRevSig.Update(func(v int) int { return v + 1 })
				}
				a.indexStatusSig.Set(formatIndexStatus(indexed, total, !done && remaining > 0))
			})
			if done {
				if !a.anyWindowVisible() {
					debug.FreeOSMemory()
				}
				return
			}
			select {
			case <-quitStopCh:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
}

func (a *app) startBackfill(jobs []stats.CodexZstJob, alreadyCached, totalZst int) {
	a.mu.Lock()
	if a.backfilling {
		a.mu.Unlock()
		return
	}
	a.backfilling = true
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			a.backfilling = false
			a.mu.Unlock()
			if !a.anyWindowVisible() {
				debug.FreeOSMemory()
			}
		}()

		const batchSize = 120
		done := alreadyCached
		idx := 0
		batches := 0
		for idx < len(jobs) {
			select {
			case <-quitStopCh:
				return
			default:
			}
			end := min(idx+batchSize, len(jobs))
			n := stats.EnrichCodexZstBatch(jobs[idx:end], batchSize)
			idx = end
			done += n
			batches++

			a.postUI(func() {
				a.backfillSig.Set(fmt.Sprintf("解包 Codex %d/%d…", done, totalZst))
			})

			if idx < len(jobs) && batches%3 != 0 {
				continue
			}

			opts := stats.DefaultScanOptions()
			opts.AsyncCacheSave = true
			if snap, err := stats.ScanWithOptions(opts); err == nil && snap != nil {
				a.mu.Lock()
				a.latestSnap = snap
				a.lastScanAt = time.Now()
				a.mu.Unlock()
				if a.shouldPushUI() {
					a.postUI(func() { a.snapSig.Set(snap) })
				}
				a.updateTrayText(snap)
				a.syncSearchIndex(snap)
			}
		}
		a.postUI(func() { a.backfillSig.Set("") })
	}()
}

func (a *app) updateTrayText(snap *stats.Snapshot) {
	if a.tray == nil || snap == nil {
		return
	}
	mode := int(a.trayModeVal.Load())

	today := snap.Ranges[stats.RangeToday]
	all := snap.Ranges[stats.RangeAll]

	switch mode {
	case 1:
		a.tray.SetTitle(" " + stats.CompactTokens(all.Total))
	case 2:
		a.tray.SetTitle("")
	default:
		a.tray.SetTitle(" " + stats.CompactTokens(today.Total))
	}
	a.tray.SetToolTip(fmt.Sprintf(
		"TokBar — 今日 %s · 总计 %s (命中率 %.1f%%)",
		stats.CompactTokens(today.Total),
		stats.CompactTokens(all.Total),
		all.CacheHitRate,
	))
}

func (a *app) positionToTray() {
	if a.win == nil || a.tray == nil {
		return
	}
	anchor := a.tray.Bounds()
	if anchor.Width == 0 || anchor.Height == 0 {
		a.win.Center()
		return
	}
	area := mygo.Screen.DisplayNearestPoint(mygo.Point{
		X: anchor.X + anchor.Width/2,
		Y: anchor.Y + anchor.Height/2,
	}).WorkArea
	b := a.win.Bounds()
	x := anchor.X + (anchor.Width-b.Width)/2
	y := anchor.Y + anchor.Height + 6
	if y+b.Height > area.Y+area.Height {
		y = anchor.Y - b.Height - 6
	}
	x = max(area.X, min(x, area.X+max(0, area.Width-b.Width)))
	y = max(area.Y, min(y, area.Y+max(0, area.Height-b.Height)))
	a.win.SetPosition(x, y)
}

func (a *app) ensureComfyWin() *mygo.Window {
	if a.comfyWin != nil {
		return a.comfyWin
	}
	a.comfyWin = mygo.NewWindow(mygo.WindowOptions{
		Title:                "TokBar",
		Width:                comfyWidth,
		Height:               comfyHeight,
		MinWidth:             684,
		MinHeight:            560,
		Hidden:               true,
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 16, Y: 18},
		Transparent:          true,
		Vibrancy:             mygo.VibrancyGlass,
		VibrancyTint:         glassVibrancyTint,
		Content:              ui.View(a.comfyView),
	})
	a.comfyWin.OnShow(func() { a.comfyVisible.Store(true) })
	a.comfyWin.OnHide(func() { a.comfyVisible.Store(false) })
	a.comfyWin.OnClosed(func() { a.comfyVisible.Store(false) })
	a.comfyWin.OnClose(func(e *mygo.CloseEvent) {
		if !a.quitting {
			e.PreventDefault()
			a.comfyVisible.Store(false)
			a.comfyWin.Hide()
			a.postUI(func() { a.layoutMode.Set(0) })
		}
	})
	return a.comfyWin
}

func (a *app) show() {
	if a.win == nil || a.tray == nil {
		return
	}
	a.winVisible.Store(true)
	a.postUI(func() { a.layoutMode.Set(0) })
	a.flushSnapToUI()
	a.positionToTray()
	a.win.Show()
	a.triggerScan(false)
}

func (a *app) showComfy() {
	win := a.ensureComfyWin()
	if win == nil {
		a.show()
		return
	}
	if a.win != nil {
		a.winVisible.Store(false)
		a.win.Hide()
	}
	a.comfyVisible.Store(true)
	a.postUI(func() { a.layoutMode.Set(1) })
	a.flushSnapToUI()
	if !a.comfyPositioned {
		win.Center()
		a.comfyPositioned = true
	}
	win.Show()
	win.Focus()
	a.triggerScan(false)
}

func (a *app) applyLayoutMode(mode int) {
	if mode == 1 {
		a.showComfy()
		return
	}
	if a.comfyWin != nil {
		a.comfyWin.Hide()
	}
	a.show()
}

func (a *app) applyAppTheme(mode int) {
	want := mygo.ThemeSystem
	switch mode {
	case 1:
		want = mygo.ThemeDark
	case 2:
		want = mygo.ThemeLight
	}
	if mygo.Theme.Source() != want {
		mygo.Theme.SetSource(want)
	}
}

func (a *app) setThemeMode(mode int) {
	if mode < 0 || mode > 2 {
		mode = 0
	}
	a.applyAppTheme(mode)
	a.postUI(func() { a.themeMode.Set(mode) })
	if a.savePrefs != nil {
		a.savePrefs()
	}
}

func (a *app) setAccentIdx(idx int) {
	if idx < 0 || idx >= len(accentPresets) {
		idx = defaultAccentIdx
	}
	a.postUI(func() { a.accentIdx.Set(idx) })
	if a.savePrefs != nil {
		a.savePrefs()
	}
}

func (a *app) showSearch() {
	if a.comfyWin != nil && a.comfyWin.IsVisible() {
		a.comfyWin.Focus()
	} else {
		a.show()
	}
	a.openSearch()
}

func openDirectory(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	if st, err := os.Stat(dir); err == nil && !st.IsDir() {
		dir = filepath.Dir(dir)
	}
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", dir).Start()
	case "linux":
		_ = exec.Command("xdg-open", dir).Start()
	}
}

func (a *app) toggle() {
	if a.win == nil {
		return
	}
	if a.win.IsVisible() {
		a.win.Hide()
		return
	}
	// Debounce against OnBlur triggered immediately before tray click on macOS.
	if time.Since(a.lastBlurHide) < 250*time.Millisecond {
		return
	}
	a.show()
}

func (a *app) syncDockIcon() {
	if !dockVisibleFlag.Load() {
		return
	}
	icon := dockIconLightPNG
	if mygo.Theme.IsDark() {
		icon = dockIconDarkPNG
	}
	_ = mygo.App.Dock.SetIcon(icon)
}

func (a *app) applyDockVisible(show bool) {
	dockVisibleFlag.Store(show)
	a.postUI(func() { a.showDock.Set(show) })
	if show {
		mygo.App.Dock.Show()
		a.syncDockIcon()
	} else {
		mygo.App.Dock.Hide()
	}
}

func (a *app) setTrayMode(mode int) {
	if mode < 0 || mode > 2 {
		mode = 0
	}
	a.trayModeVal.Store(int32(mode))
	if a.savePrefs != nil {
		a.savePrefs()
	}
	a.mu.Lock()
	snap := a.latestSnap
	a.mu.Unlock()
	if snap != nil {
		a.updateTrayText(snap)
	}
}

func (a *app) ready() {
	var err error
	a.tray, err = mygo.NewTray(mygo.TrayOptions{
		ID:             "tokbar.menubar",
		Icon:           trayIconPNG,
		IconIsTemplate: true,
		Title:          " …",
		ToolTip:        "TokBar — 点击查看 Token 统计与会话记录",
	})
	if err != nil {
		log.Fatal("tray: ", err)
	}

	mygo.Theme.OnUpdated(a.syncDockIcon)

	a.win = mygo.NewWindow(mygo.WindowOptions{
		Title:             "TokBar",
		Width:             compactWidth,
		Height:            compactHeight,
		Hidden:            true,
		Frameless:         true,
		Transparent:       true,
		Vibrancy:          mygo.VibrancyGlass,
		VibrancyTint:      glassVibrancyTint,
		CornerRadius:      22,
		Panel:             true,
		DisableResize:     true,
		DisableMinimize:   true,
		DisableMaximize:   true,
		DisableFullScreen: true,
		AlwaysOnTop:       true,
		SkipTaskbar:       true,
		Content:           ui.View(a.popoverView),
	})
	a.win.SetActiveAppearance(true)
	a.hasWindows.Store(true)
	a.win.OnShow(func() { a.winVisible.Store(true) })
	a.win.OnHide(func() { a.winVisible.Store(false) })

	a.win.OnBlur(func() {
		a.lastBlurHide = time.Now()
		a.winVisible.Store(false)
		a.win.Hide()
		a.postUI(func() {
			if a.previewOpen.Peek() {
				a.previewOpen.Set(false)
				a.previewTurns.Set(nil)
				a.previewLoading.Set(false)
			}
		})
	})
	a.win.OnClose(func(e *mygo.CloseEvent) {
		if !a.quitting {
			e.PreventDefault()
			a.winVisible.Store(false)
			a.win.Hide()
		}
	})

	buildMenu := func() *mygo.Menu {
		curMode := int(a.trayModeVal.Load())
		curTheme := a.themeMode.Peek()
		curAccent := a.accentIdx.Peek()
		curDock := dockVisibleFlag.Load()

		accentItems := make([]*mygo.MenuItem, 0, len(accentPresets))
		for i, preset := range accentPresets {
			idx := i
			accentItems = append(accentItems, &mygo.MenuItem{
				Label:   preset.Name,
				Type:    mygo.MenuItemRadio,
				Checked: curAccent == idx,
				Click:   func(*mygo.MenuItem, *mygo.Window) { a.setAccentIdx(idx) },
			})
		}

		return mygo.NewMenu([]*mygo.MenuItem{
			{Label: "打开紧凑卡片", Click: func(*mygo.MenuItem, *mygo.Window) { a.show() }},
			{Label: "打开独立窗口", Click: func(*mygo.MenuItem, *mygo.Window) { a.showComfy() }},
			{Label: "搜索会话 (⌘K)", Click: func(*mygo.MenuItem, *mygo.Window) { a.showSearch() }},
			{Label: "立即刷新", Click: func(*mygo.MenuItem, *mygo.Window) { a.triggerScan(true) }},
			mygo.Separator(),
			{
				Label: "状态栏显示",
				Submenu: []*mygo.MenuItem{
					{
						Label:   "今日 Token",
						Type:    mygo.MenuItemRadio,
						Checked: curMode == 0,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(0) },
					},
					{
						Label:   "总 Token",
						Type:    mygo.MenuItemRadio,
						Checked: curMode == 1,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(1) },
					},
					{
						Label:   "仅显示图标",
						Type:    mygo.MenuItemRadio,
						Checked: curMode == 2,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(2) },
					},
				},
			},
			{
				Label: "外观主题",
				Submenu: []*mygo.MenuItem{
					{
						Label:   "跟随系统",
						Type:    mygo.MenuItemRadio,
						Checked: curTheme == 0,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setThemeMode(0) },
					},
					{
						Label:   "深色",
						Type:    mygo.MenuItemRadio,
						Checked: curTheme == 1,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setThemeMode(1) },
					},
					{
						Label:   "浅色",
						Type:    mygo.MenuItemRadio,
						Checked: curTheme == 2,
						Click:   func(*mygo.MenuItem, *mygo.Window) { a.setThemeMode(2) },
					},
				},
			},
			{
				Label:   "主题色",
				Submenu: accentItems,
			},
			{
				Label:   "在 Dock 显示图标",
				Type:    mygo.MenuItemCheckbox,
				Checked: curDock,
				Click:   func(*mygo.MenuItem, *mygo.Window) { a.applyDockVisible(!curDock) },
			},
			mygo.Separator(),
			{Label: "退出 TokBar", Role: mygo.RoleQuit},
		})
	}

	if runtime.GOOS == "linux" {
		a.tray.SetMenu(buildMenu())
		a.tray.OnClick(a.toggle)
	} else {
		a.tray.OnClick(a.toggle)
		a.tray.OnRightClick(func() {
			a.win.Hide()
			a.tray.SetMenu(buildMenu())
			defer a.tray.SetMenu(nil)
			a.tray.PopUpMenu()
		})
	}

	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		close(quitStopCh)
		stats.FlushCache()
		if idx := a.getSearchIdx(); idx != nil {
			_ = idx.Close()
		}
		a.tray.Destroy()
	})

	go func() {
		idx, err := stats.OpenDefaultSearchIndex()
		if err != nil {
			log.Printf("search index disabled: %v", err)
			return
		}
		a.setSearchIdx(idx)
		a.mu.Lock()
		snap := a.latestSnap
		a.mu.Unlock()
		if snap != nil {
			a.syncSearchIndex(snap)
		} else {
			a.postUI(func() {
				a.indexRevSig.Update(func(v int) int { return v + 1 })
			})
		}
	}()

	a.triggerScan(true)
	// Adaptive polling: 2m while a window is open, 6m while hidden with tray text,
	// paused when hidden & icon-only (immediate refresh runs on show).
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				visible := a.anyWindowVisible()
				if !visible && a.trayModeVal.Load() == 2 {
					continue
				}
				interval := hiddenPollInterval
				if visible {
					interval = visiblePollInterval
				}
				a.mu.Lock()
				elapsed := time.Since(a.lastScanAt)
				a.mu.Unlock()
				if elapsed >= interval {
					a.triggerScan(false)
				}
			case <-quitStopCh:
				return
			}
		}
	}()
}

func runPrintStats() int {
	snap, err := stats.Scan(stats.DefaultSources())
	if err != nil {
		log.Printf("scan error: %v", err)
		return 1
	}
	all := snap.BySource[stats.SourceAll].Ranges[stats.RangeAll]
	today := snap.BySource[stats.SourceAll].Ranges[stats.RangeToday]

	fmt.Printf("Scan Duration : %s\n", snap.ScanDuration.Round(time.Millisecond))
	fmt.Printf("Date Range    : %s -> %s (%d active days)\n", snap.FirstDate, snap.LastDate, all.ActiveDays)
	fmt.Printf("All Sources   : %s (%s) | Today: %s | Sessions: %d (Indexed: %d) | Cache Hit: %.1f%%\n",
		stats.FormatNumber(all.Total), stats.CompactTokens(all.Total), stats.CompactTokens(today.Total), all.Sessions, len(snap.Sessions), all.CacheHitRate)
	if idx, iErr := stats.OpenDefaultSearchIndex(); iErr == nil {
		tSync := time.Now()
		if ib, td, sErr := idx.SyncSnapshot(snap, stats.DefaultSources()); sErr == nil {
			fmt.Printf("FTS5 Index    : %d/%d full bodies synced in %s\n", ib, td, time.Since(tSync).Round(time.Millisecond))
		} else {
			fmt.Printf("FTS5 Index    : sync error: %v\n", sErr)
		}
		_ = idx.Close()
	} else {
		fmt.Printf("FTS5 Index    : open error: %v\n", iErr)
	}
	for _, sk := range stats.AllSourceKeys[1:] {
		rs := snap.BySource[sk].Ranges[stats.RangeAll]
		fmt.Printf("  %-11s : %14s (%6s) | %4d sessions | %7s gens | Hit: %.1f%%\n",
			sk, stats.FormatNumber(rs.Total), stats.CompactTokens(rs.Total), rs.Sessions, stats.FormatNumber(int64(rs.Responses)), rs.CacheHitRate)
	}
	fmt.Println("Top Models    :")
	for i, m := range all.Models {
		if i >= 10 {
			break
		}
		share := 0.0
		if all.Total > 0 {
			share = float64(m.Total()) / float64(all.Total) * 100
		}
		fmt.Printf("  - [%s] %s: %s (%.1f%%)\n", m.Source, m.Model, stats.CompactTokens(m.Total()), share)
	}
	return 0
}

func main() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(128 << 20)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}

	printStats := flag.Bool("print-stats", false, "Scan local Antigravity & Codex logs, print summary, and exit")
	flag.Parse()

	if *printStats {
		if code := runPrintStats(); code != 0 {
			log.Fatalf("print-stats failed with code %d", code)
		}
		return
	}

	a := newApp(nil)
	prefs := loadUserPrefs()
	a.themeMode.Set(prefs.ThemeMode)
	a.accentIdx.Set(prefs.AccentIdx)
	a.trayModeVal.Store(int32(prefs.TrayMode))
	a.savePrefs = func() {
		saveUserPrefs(userPrefs{
			ThemeMode: a.themeMode.Peek(),
			AccentIdx: a.accentIdx.Peek(),
			TrayMode:  int(a.trayModeVal.Load()),
		})
	}
	a.copyText = mygo.Clipboard.WriteText
	a.openDir = openDirectory
	a.setLayout = a.applyLayoutMode
	a.setAppTheme = a.applyAppTheme
	a.applyAppTheme(prefs.ThemeMode)

	mygo.App.SetName("TokBar")
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			a.showComfy()
		}
	})
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { a.quitting = true })
	mygo.App.WhenReady(a.ready)
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
