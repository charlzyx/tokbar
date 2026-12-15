package main

import (
	"bytes"
	_ "embed"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"agycount/internal/stats"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed resources/icon.png
var appIconPNG []byte

const (
	compactWidth  = 436
	compactHeight = 612
	comfyWidth    = 824
	comfyHeight   = 736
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

	a.postUI(func() { a.scanningSig.Set(true) })

	go func() {
		opts := stats.DefaultScanOptions()
		opts.AsyncCacheSave = true
		snap, err := stats.ScanWithOptions(opts)
		a.mu.Lock()
		a.scanningFlag = false
		if err == nil && snap != nil {
			a.latestSnap = snap
		}
		a.mu.Unlock()

		a.postUI(func() {
			if err == nil && snap != nil {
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
		}()

		const batchSize = 120
		done := alreadyCached
		idx := 0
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

			a.postUI(func() {
				a.backfillSig.Set(fmt.Sprintf("解包 Codex %d/%d…", done, totalZst))
			})

			if snap, err := stats.Scan(stats.DefaultSources()); err == nil && snap != nil {
				a.mu.Lock()
				a.latestSnap = snap
				a.mu.Unlock()
				a.postUI(func() { a.snapSig.Set(snap) })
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
	mode := 0
	a.mu.Lock()
	if a.ctx != nil {
		mode = a.trayMode.Peek()
	}
	a.mu.Unlock()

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

func (a *app) show() {
	if a.win == nil || a.tray == nil {
		return
	}
	a.postUI(func() { a.layoutMode.Set(0) })
	a.positionToTray()
	a.win.Show()
	a.triggerScan(false)
}

func (a *app) showComfy() {
	if a.comfyWin == nil {
		a.show()
		return
	}
	if a.win != nil {
		a.win.Hide()
	}
	a.postUI(func() { a.layoutMode.Set(1) })
	if !a.comfyPositioned {
		a.comfyWin.Center()
		a.comfyPositioned = true
	}
	a.comfyWin.Show()
	a.comfyWin.Focus()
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

func (a *app) toggleLayout() {
	next := 1
	if a.layoutMode.Peek() == 1 {
		next = 0
	}
	a.applyLayoutMode(next)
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

func (a *app) applyDockVisible(show bool) {
	dockVisibleFlag.Store(show)
	a.postUI(func() { a.showDock.Set(show) })
	if show {
		mygo.App.Dock.Show()
		_ = mygo.App.Dock.SetIcon(appIconPNG)
	} else {
		mygo.App.Dock.Hide()
	}
}

func (a *app) setTrayMode(mode int) {
	a.postUI(func() { a.trayMode.Set(mode) })
	a.mu.Lock()
	snap := a.latestSnap
	a.mu.Unlock()
	if snap != nil {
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
	}
}

func (a *app) ready() {
	var err error
	a.tray, err = mygo.NewTray(mygo.TrayOptions{
		Icon:           trayIcon(),
		IconIsTemplate: true,
		Title:          " …",
		ToolTip:        "TokBar — 点击查看 Token 统计与会话记录",
	})
	if err != nil {
		log.Fatal("tray: ", err)
	}

	a.win = mygo.NewWindow(mygo.WindowOptions{
		Title:             "TokBar",
		Width:             compactWidth,
		Height:            compactHeight,
		Hidden:            true,
		Frameless:         true,
		Transparent:       true,
		Vibrancy:          mygo.VibrancyGlass,
		VibrancyTint:      "light-dark(rgba(255, 255, 255, 0.14), rgba(14, 14, 20, 0.24))",
		CornerRadius:      20,
		Panel:             true,
		DisableResize:     true,
		DisableMinimize:   true,
		DisableMaximize:   true,
		DisableFullScreen: true,
		AlwaysOnTop:       true,
		SkipTaskbar:       true,
		Content:           ui.View(a.popoverView),
	})

	a.win.OnBlur(func() {
		a.lastBlurHide = time.Now()
		a.win.Hide()
	})
	a.win.OnClose(func(e *mygo.CloseEvent) {
		if !a.quitting {
			e.PreventDefault()
			a.win.Hide()
		}
	})

	a.comfyWin = mygo.NewWindow(mygo.WindowOptions{
		Title:                "TokBar",
		Width:                comfyWidth,
		Height:               comfyHeight,
		MinWidth:             684,
		MinHeight:            560,
		Hidden:               true,
		TitleBarStyle:        mygo.TitleBarHidden,
		TrafficLightPosition: &mygo.Point{X: 14, Y: 17},
		Transparent:          true,
		Vibrancy:             mygo.VibrancyGlass,
		VibrancyTint:         "light-dark(rgba(255, 255, 255, 0.14), rgba(14, 14, 20, 0.24))",
		Content:              ui.View(a.comfyView),
	})

	a.comfyWin.OnClose(func(e *mygo.CloseEvent) {
		if !a.quitting {
			e.PreventDefault()
			a.comfyWin.Hide()
			a.postUI(func() { a.layoutMode.Set(0) })
		}
	})

	buildMenu := func() *mygo.Menu {
		curMode := 0
		a.mu.Lock()
		if a.ctx != nil {
			curMode = a.trayMode.Peek()
		}
		a.mu.Unlock()
		curDock := dockVisibleFlag.Load()
		return mygo.NewMenu([]*mygo.MenuItem{
			{Label: "打开紧凑卡片", Click: func(*mygo.MenuItem, *mygo.Window) { a.show() }},
			{Label: "打开独立窗口", Click: func(*mygo.MenuItem, *mygo.Window) { a.showComfy() }},
			{Label: "搜索会话 (⌘K)", Click: func(*mygo.MenuItem, *mygo.Window) { a.showSearch() }},
			{Label: "立即刷新", Click: func(*mygo.MenuItem, *mygo.Window) { a.triggerScan(true) }},
			mygo.Separator(),
			{
				Label:   "状态栏显示今日 Token",
				Type:    mygo.MenuItemRadio,
				Checked: curMode == 0,
				Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(0) },
			},
			{
				Label:   "状态栏显示总 Token",
				Type:    mygo.MenuItemRadio,
				Checked: curMode == 1,
				Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(1) },
			},
			{
				Label:   "状态栏仅显示图标",
				Type:    mygo.MenuItemRadio,
				Checked: curMode == 2,
				Click:   func(*mygo.MenuItem, *mygo.Window) { a.setTrayMode(2) },
			},
			mygo.Separator(),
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
	go func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				a.triggerScan(false)
			case <-quitStopCh:
				return
			}
		}
	}()
}

// trayIcon draws a crisp 3-bar chart glyph, black on transparent for macOS template tinting.
func trayIcon() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	ink := color.NRGBA{R: 224, G: 99, B: 36, A: 255}
	if runtime.GOOS == "darwin" {
		ink = color.NRGBA{A: 255}
	}
	bars := []image.Rectangle{
		image.Rect(4, 16, 10, 27),
		image.Rect(13, 6, 19, 27),
		image.Rect(22, 11, 28, 27),
	}
	for _, r := range bars {
		draw.Draw(img, r, image.NewUniform(ink), image.Point{}, draw.Src)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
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
	a.savePrefs = func() {
		saveUserPrefs(userPrefs{
			ThemeMode: a.themeMode.Peek(),
			AccentIdx: a.accentIdx.Peek(),
		})
	}
	a.copyText = mygo.Clipboard.WriteText
	a.openDir = openDirectory
	a.setLayout = a.applyLayoutMode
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
