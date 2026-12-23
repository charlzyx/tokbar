package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agycount/internal/stats"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const defaultVisibleModels = 15

type app struct {
	win             *mygo.Window
	comfyWin        *mygo.Window
	comfyPositioned bool
	tray            *mygo.Tray
	quitting        bool
	lastBlurHide    time.Time
	trayModeVal     atomic.Int32 // 0=today, 1=all, 2=icon-only
	hasWindows      atomic.Bool
	winVisible      atomic.Bool
	comfyVisible    atomic.Bool

	mu            sync.Mutex
	ctx           *ui.Context
	popoverCtx    *ui.Context
	comfyCtx      *ui.Context
	latestSnap    *stats.Snapshot
	searchIdx     *stats.SearchIndex
	scanningFlag  bool
	backfilling   bool
	bodyIndexing  bool
	lastScanAt    time.Time
	searchPending atomic.Int32

	snapSig         *ui.Signal[*stats.Snapshot]
	scanningSig     *ui.Signal[bool]
	backfillSig     *ui.Signal[string]
	indexRevSig     *ui.Signal[int]
	indexStatusSig  *ui.Signal[string]
	sourceIdx       *ui.Signal[int] // index into stats.AllSourceKeys
	sourcesExpanded *ui.Signal[bool]
	rangeIdx        *ui.Signal[int] // 0=今天, 1=7天, 2=30天, 3=90天, 4=全部
	heatMetric      *ui.Signal[int] // 0=Token, 1=次数
	heatMode        *ui.Signal[int] // 0=日历, 1=时段
	heatHover       *ui.Signal[string]
	dailyHover      *ui.Signal[string]
	trendMode       *ui.Signal[int] // 0=柱状, 1=曲线
	compactChartTab *ui.Signal[int] // 0=热力, 1=趋势 (紧凑模式切换)
	layoutMode      *ui.Signal[int] // 0=紧凑, 1=舒适
	themeMode       *ui.Signal[int] // 0=auto, 1=dark, 2=light
	accentIdx       *ui.Signal[int] // index into accentPresets
	showDock        *ui.Signal[bool]

	searchOpen      *ui.Signal[bool]
	searchQuery     *ui.Signal[string]
	searchSortMode  *ui.Signal[int] // 0=相关(BM25), 1=最近, 2=用量
	selectedSessKey *ui.Signal[string]
	previewOpen     *ui.Signal[bool]
	previewLoading  *ui.Signal[bool]
	previewConvKey  *ui.Signal[string]
	previewTurns    *ui.Signal[[]indexedTurn]

	hide        func()
	refresh     func()
	quit        func()
	setDock     func(bool)
	setLayout   func(int)
	setAppTheme func(int)
	savePrefs   func()
	copyText    func(string)
	openDir     func(string)
}

func newApp(initial *stats.Snapshot) *app {
	a := &app{
		latestSnap:      initial,
		snapSig:         ui.NewSignalFunc(initial, func(x, y *stats.Snapshot) bool { return x == y }),
		scanningSig:     ui.NewSignal(false),
		backfillSig:     ui.NewSignal(""),
		indexRevSig:     ui.NewSignal(0),
		indexStatusSig:  ui.NewSignal(""),
		sourceIdx:       ui.NewSignal(0), // 全部
		sourcesExpanded: ui.NewSignal(false),
		rangeIdx:        ui.NewSignal(4), // 全部
		heatMetric:      ui.NewSignal(0), // Token
		heatMode:        ui.NewSignal(0), // 日历
		heatHover:       ui.NewSignal(""),
		dailyHover:      ui.NewSignal(""),
		trendMode:       ui.NewSignal(0),                // 柱状
		compactChartTab: ui.NewSignal(0),                // 紧凑卡片默认热力
		layoutMode:      ui.NewSignal(0),                // 默认紧凑
		themeMode:       ui.NewSignal(0),                // 默认跟随系统深浅色
		accentIdx:       ui.NewSignal(defaultAccentIdx), // 默认 Bar 系列蔚蓝主题色
		showDock:        ui.NewSignal(false),

		searchOpen:      ui.NewSignal(false),
		searchQuery:     ui.NewSignal(""),
		searchSortMode:  ui.NewSignal(0),
		selectedSessKey: ui.NewSignal(""),
		previewOpen:     ui.NewSignal(false),
		previewLoading:  ui.NewSignal(false),
		previewConvKey:  ui.NewSignal(""),
		previewTurns:    ui.NewSignalFunc([]indexedTurn(nil), func(a, b []indexedTurn) bool { return len(a) == 0 && len(b) == 0 }),
	}
	a.hide = func() {
		if a.win != nil {
			a.win.Hide()
		}
	}
	a.quit = mygo.App.Quit
	a.refresh = func() { a.triggerScan(true) }
	a.setDock = a.applyDockVisible
	return a
}

func (a *app) attachContext(c *ui.Context, standalone bool) {
	a.mu.Lock()
	a.ctx = c
	if standalone {
		a.comfyCtx = c
	} else {
		a.popoverCtx = c
	}
	snap := a.latestSnap
	scanning := a.scanningFlag
	a.mu.Unlock()

	if (snap != nil && snap != a.snapSig.Peek()) || scanning != a.scanningSig.Peek() {
		c.Post(func() {
			if snap != nil {
				a.snapSig.Set(snap)
			}
			a.scanningSig.Set(scanning)
		})
	}
}

func (a *app) postUI(fn func()) {
	// Never call any mygo.Window method while holding a.mu: Window.IsVisible
	// dispatches synchronously to the AppKit main thread, which would AB-BA
	// deadlock with main-thread handlers acquiring a.mu.
	comfyVis := a.comfyVisible.Load()
	a.mu.Lock()
	c := a.popoverCtx
	if a.comfyCtx != nil && (c == nil || comfyVis) {
		c = a.comfyCtx
	}
	if c == nil {
		c = a.ctx
	}
	a.mu.Unlock()
	if c != nil {
		c.Post(fn)
	}
}

func (a *app) currentSourceKey() stats.SourceKey {
	idx := a.sourceIdx.Get()
	if idx < 0 || idx >= len(stats.AllSourceKeys) {
		return stats.SourceAll
	}
	return stats.AllSourceKeys[idx]
}

func (a *app) currentSourceKeyPeek() stats.SourceKey {
	idx := a.sourceIdx.Peek()
	if idx < 0 || idx >= len(stats.AllSourceKeys) {
		return stats.SourceAll
	}
	return stats.AllSourceKeys[idx]
}

func (a *app) currentRangeKey() stats.RangeKey {
	idx := a.rangeIdx.Get()
	if idx < 0 || idx >= len(stats.AllRangeKeys) {
		return stats.RangeAll
	}
	return stats.AllRangeKeys[idx]
}

func (a *app) currentRangeKeyPeek() stats.RangeKey {
	idx := a.rangeIdx.Peek()
	if idx < 0 || idx >= len(stats.AllRangeKeys) {
		return stats.RangeAll
	}
	return stats.AllRangeKeys[idx]
}

func sourceSnapshotFrom(snap *stats.Snapshot, sk stats.SourceKey) stats.SourceSnapshot {
	if snap == nil {
		return stats.SourceSnapshot{}
	}
	if ss, ok := snap.BySource[sk]; ok {
		return ss
	}
	return stats.SourceSnapshot{
		FirstDate: snap.FirstDate,
		LastDate:  snap.LastDate,
		AllDays:   snap.AllDays,
		Ranges:    snap.Ranges,
	}
}

func summaryFrom(snap *stats.Snapshot, sk stats.SourceKey, rk stats.RangeKey) stats.RangeSummary {
	ss := sourceSnapshotFrom(snap, sk)
	if sum, ok := ss.Ranges[rk]; ok {
		return sum
	}
	return stats.RangeSummary{}
}

func (a *app) summaryForSource(sk stats.SourceKey) stats.RangeSummary {
	snap := a.snapSig.Get()
	if snap == nil {
		return stats.RangeSummary{}
	}
	rk := a.currentRangeKey()
	if ss, ok := snap.BySource[sk]; ok {
		if sum, ok := ss.Ranges[rk]; ok {
			return sum
		}
	}
	return stats.RangeSummary{}
}

func (a *app) view() {
	a.renderView(false)
}

func (a *app) popoverView() {
	a.renderView(false)
}

func (a *app) comfyView() {
	a.renderView(true)
}

func (a *app) renderView(standalone bool) {
	c := ui.Current()
	c.SetThemes(tokLightTheme(a.accentIdx.Peek(), ui.Preferences{}), tokDarkTheme(a.accentIdx.Peek(), ui.Preferences{}))
	a.attachContext(c, standalone)

	var searchInputEl ui.Element
	statsScroll := ui.NewScrollState()
	titleBar := c.TitleBar()
	vibrant := c.Vibrancy()

	glassActive := func() bool {
		return vibrant.Get() && !c.Preferences().ReduceTransparency
	}

	// True Liquid Glass: clear e.root so NSGlassEffectView shows through
	// whenever vibrancy is active and Reduce Transparency is off.
	c.Root().Style(s.Dynamic(func() s.Attr {
		if glassActive() {
			return s.Background(s.Transparent)
		}
		return s.Background(colRootBg)
	}))

	isComfy := func() bool {
		if standalone {
			return true
		}
		return a.layoutMode.Get() == 1
	}
	isActiveWindow := func() bool {
		if a.comfyWin == nil {
			return true
		}
		if standalone {
			return a.layoutMode.Get() == 1
		}
		return a.layoutMode.Get() == 0
	}
	chartLayoutMode := a.layoutMode
	if standalone {
		chartLayoutMode = ui.NewSignal(1)
	}

	// Memoized per-view snapshot & summary (avoids repeated map lookups across ~25 bindings).
	srcSnapMemo := ui.NewMemoFunc(func() stats.SourceSnapshot {
		return sourceSnapshotFrom(a.snapSig.Get(), a.currentSourceKey())
	}, nil)
	summaryMemo := ui.NewMemoFunc(func() stats.RangeSummary {
		return summaryFrom(a.snapSig.Get(), a.currentSourceKey(), a.currentRangeKey())
	}, nil)
	srcSnapPeek := func() stats.SourceSnapshot {
		return sourceSnapshotFrom(a.snapSig.Peek(), a.currentSourceKeyPeek())
	}
	summaryPeek := func() stats.RangeSummary {
		return summaryFrom(a.snapSig.Peek(), a.currentSourceKeyPeek(), a.currentRangeKeyPeek())
	}

	ui.Effect(func() {
		ai := a.accentIdx.Get()
		tm := a.themeMode.Get()
		prefs := c.Preferences()
		light := tokLightTheme(ai, prefs)
		dark := tokDarkTheme(ai, prefs)
		c.SetThemes(light, dark)
		if a.setAppTheme != nil {
			a.setAppTheme(tm)
			c.SetTheme(nil)
			return
		}
		switch tm {
		case 1:
			c.SetTheme(dark)
		case 2:
			c.SetTheme(light)
		default:
			c.SetTheme(nil)
		}
	})

	ui.Effect(func() {
		if a.searchOpen.Get() && isActiveWindow() {
			c.Post(func() {
				if searchInputEl.Valid() {
					searchInputEl.Focus()
				}
			})
		}
	})

	hideWindow := func() {
		if standalone && a.comfyWin != nil {
			a.comfyWin.Hide()
			a.layoutMode.Set(0)
			return
		}
		a.hide()
	}

	ui.Shortcut(ui.Cmd, ui.KeyK, a.toggleSearch)
	ui.Shortcut(0, ui.KeyEscape, func() {
		if a.previewOpen.Peek() {
			a.previewOpen.Set(false)
			return
		}
		if a.searchOpen.Peek() {
			a.closeSearch()
			return
		}
		if !standalone {
			hideWindow()
		}
	})
	ui.Shortcut(ui.Cmd, ui.KeyW, hideWindow)
	ui.Shortcut(ui.Cmd, ui.KeyR, a.refresh)
	ui.Shortcut(ui.Cmd, ui.KeyQ, a.quit)

	rootStyle := s.Of(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Dynamic(func() s.Attr {
			pad := s.Padding(0, 13, 11, 13)
			gap := s.Gap(8)
			if isComfy() {
				pad = s.Padding(0, 15, 12, 15)
				gap = s.Gap(9)
			}
			radius := s.Radius(22)
			if standalone && vibrant.Get() {
				radius = s.Radius(0)
			}
			if glassActive() {
				return s.Of(pad, gap, radius, s.Background(s.Transparent), s.BorderWidth(0))
			}
			return s.Of(pad, gap, radius, s.Background(colRootBg), s.BorderWidth(1), s.BorderColor(colRootBorder))
		}),
	)

	plateStyle := s.Of(
		s.Width(s.Fill),
		s.Radius(14),
		s.BorderWidth(1),
		s.Padding(10, 12),
		s.Gap(6),
		s.Dynamic(func() s.Attr {
			if glassActive() {
				return s.Of(s.Background(colGlassPlateBg), s.BorderColor(colGlassPlateBorder))
			}
			return s.Of(s.Background(colOpaquePlateBg), s.BorderColor(colOpaquePlateBorder))
		}),
	)

	mutedText := s.Of(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
	cardTitle := s.Of(s.FontSize(12.5), s.FontWeight(s.Semibold))
	numAttr := s.FontFeatures("tnum")

	renderSearchPill := func() {
		ui.Button("").
			Label("搜索会话").
			Tooltip(func() string {
				if a.searchOpen.Get() {
					return "统计 (Esc)"
				}
				return "搜索 (⌘K)"
			}).
			Style(
				s.Shrink(0),
				s.Radius(999),
				s.BorderWidth(1),
				s.Padding(3.5, 9),
				s.Cursor(s.CursorPointer),
				s.Dynamic(func() s.Attr {
					if a.searchOpen.Get() {
						acc := getAccentPreset(a.accentIdx.Get()).Accent
						return s.Of(
							s.Background(acc.Alpha(0.16)),
							s.BorderColor(acc.Alpha(0.42)),
							s.TextColor(acc),
						)
					}
					border := colOpaquePlateBorder
					if glassActive() {
						border = colGlassPlateBorder
					}
					return s.Of(
						s.Background(colPillTrack),
						s.BorderColor(border),
						s.TextColor(s.Palette.TextMuted),
						s.Hover(s.Background(colGhostHover), s.BorderColor(border), s.TextColor(s.Palette.Text)),
					)
				}),
			).
			OnClick(a.toggleSearch).
			Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
					ui.Icon(func() *ui.SVG {
						if a.searchOpen.Get() {
							return svgChart
						}
						return svgSearch
					}).Style(s.FontSize(12))

					ui.Text(func() string {
						if a.searchOpen.Get() {
							return "统计"
						}
						return "搜索"
					}).Style(s.FontSize(11.5), s.FontWeight(s.Medium), s.SingleLine(true))

					ui.Box().Style(
						s.Radius(999),
						s.Padding(1, 5),
						s.Background(colPillActive),
					).Children(func() {
						ui.Text(func() string {
							if a.searchOpen.Get() {
								return "Esc"
							}
							return "⌘K"
						}).Style(s.FontSize(10), s.FontWeight(s.Semibold), numAttr)
					})
				})
			})
	}

	ui.Column().Style(rootStyle).Children(func() {
		// Slim Sticky Header (3 controls: Search, Refresh, Layout — settings live in tray right-click menu).
		ui.Column().Style(s.Width(s.Fill), s.Gap(7)).Children(func() {
			ui.Row().DragWindow().Style(
				s.Width(s.Fill),
				s.Align(s.Center),
				s.Gap(6),
				s.Dynamic(func() s.Attr {
					topPad := float32(11)
					padH := float32(13)
					if isComfy() {
						topPad = 12
						padH = 15
					}
					bar := titleBar.Get()
					if bar.Left <= 0 {
						return s.Padding(topPad, 0, 0, 1)
					}
					// Leave a symmetric 16pt optical gap after the green zoom button
					// (matching TrafficLightPosition.X = 16pt before the close button).
					leftInset := max(float32(0), bar.Left-padH+16)
					return s.Padding(topPad, 0, 0, leftInset)
				}),
			).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
					ui.Image(func() ui.ImageSource {
						return appIconBitmap(c.Theme().Dark)
					}).Label("TokBar 图标").Style(
						s.Width(22),
						s.Height(22),
						s.Shrink(0),
					)
					ui.Text("TokBar").Style(s.FontSize(13.5), s.FontWeight(s.Semibold), s.LetterSpacing(-0.15))
				})

				ui.Spacer()

				renderSearchPill()

				ui.Row().Style(s.Align(s.Center), s.Gap(2)).Children(func() {
					accentColorFn := func() s.Color { return getAccentPreset(a.accentIdx.Get()).Accent }
					ghostIconButton("刷新数据", "刷新 (⌘R)", svgRefresh, a.scanningSig.Get, nil, accentColorFn, a.refresh)
					ghostIconButton("切换布局", func() string {
						if isComfy() {
							return "切回菜单栏紧凑卡片"
						}
						return "展开为独立窗口（舒适布局）"
					}, func() *ui.SVG {
						if isComfy() {
							return svgLayoutCompact
						}
						return svgLayoutComfy
					}, nil, isComfy, accentColorFn, func() {
						next := 1
						if standalone || a.layoutMode.Peek() == 1 {
							next = 0
						}
						a.layoutMode.Set(next)
						if a.setLayout != nil {
							a.setLayout(next)
						}
					})
				})
			})

			// Row 2: Capsule Client Switcher
			a.sourcePillStrip(chartLayoutMode)
		})

		// Main body switches between Cmd+K Search & Whole-Body Scrollable Stats Dashboard
		ui.Show(
			a.searchOpen.Get,
			func() {
				ui.Show(isActiveWindow, func() {
					a.searchPanelView(c, isComfy, glassActive, plateStyle, mutedText, numAttr, &searchInputEl)
				})
			},
			func() {
				ui.Box().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
					ui.ScrollView().
						Scrollbars(false).
						TrackScroll(statsScroll).
						Style(s.Width(s.Fill), s.Height(s.Fill)).
						Children(func() {
							ui.Show(
								isComfy,
								// ======================== COMFORTABLE (824 x 736, 2-Column) ========================
								func() {
									ui.Column().Style(s.Width(s.Fill), s.Gap(9)).Children(func() {
										// 1. Clean Hero Glass Plate (no orange wash on glass)
										ui.Column().Style(plateStyle, s.Padding(12, 14), s.Gap(7)).Children(func() {
											ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
												ui.Text(func() string {
													return sourceHeaderCaption(a.currentSourceKey())
												}).Style(s.FontSize(11.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
												ui.Spacer()
												pillGroup(a.rangeIdx, []pillOption{
													{Label: "今天"}, {Label: "7天"}, {Label: "30天"}, {Label: "90天"}, {Label: "全部"},
												}, true)
											})

											ui.Row().Style(s.Width(s.Fill), s.Align(s.End), s.Gap(10)).Children(func() {
												ui.Text(func() string {
													return stats.CompactTokens(summaryMemo.Get().Total)
												}).Style(s.FontSize(27), s.FontWeight(s.Bold), s.LineHeight(1.05), s.LetterSpacing(-0.5), numAttr)
												ui.Spacer()
												ui.Text(func() string {
													sum := summaryMemo.Get()
													if sum.From == "" {
														return ""
													}
													return fmt.Sprintf("%s — %s", sum.From, sum.To)
												}).Style(mutedText, numAttr, s.Padding(0, 0, 2, 0))
											})

											ui.Show(func() bool { return a.currentSourceKey() == stats.SourceAll }, func() {
												ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.GapX(11), s.GapY(4)).Children(func() {
													for _, sk := range stats.AllSourceKeys[1:] {
														srcKey := sk
														ui.Show(func() bool { return a.summaryForSource(srcKey).Total > 0 }, func() {
															sourceBadge(sourceLabel(srcKey), sourceColor(srcKey), func() string {
																return stats.CompactTokens(a.summaryForSource(srcKey).Total)
															})
														})
													}
												})
											})

											compositionBar(summaryMemo.Get, summaryPeek)

											ui.Text(func() string {
												sum := summaryMemo.Get()
												if sum.Total == 0 {
													return "暂无数据"
												}
												if sum.TotalOnly > 0 && sum.Input+sum.CacheRead == 0 {
													return fmt.Sprintf("归档 %s · 解包中…", stats.CompactTokens(sum.TotalOnly))
												}
												base := fmt.Sprintf("缓存 %s · 输入 %s · 输出 %s",
													stats.CompactTokens(sum.CacheRead),
													stats.CompactTokens(sum.Input),
													stats.CompactTokens(sum.Output),
												)
												if sum.TotalOnly > 0 {
													base += fmt.Sprintf(" · 归档 %s", stats.CompactTokens(sum.TotalOnly))
												}
												return base
											}).Style(mutedText, numAttr, s.SingleLine(true))

											ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Background(colHairline))

											ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
												heroMetric("缓存命中", func() string {
													sum := summaryMemo.Get()
													if sum.Input+sum.CacheRead == 0 {
														return "—"
													}
													return fmt.Sprintf("%.1f%%", sum.CacheHitRate)
												}, func() string {
													sum := summaryMemo.Get()
													if sum.BusiestDay == "" {
														return "—"
													}
													return fmt.Sprintf("峰值 %s", sum.BusiestDay[5:])
												})

												heroMetric("活跃会话", func() string {
													return stats.FormatNumber(int64(summaryMemo.Get().Sessions))
												}, func() string {
													return fmt.Sprintf("%s 次", stats.FormatNumber(int64(summaryMemo.Get().Responses)))
												})

												heroMetric("活跃天数", func() string {
													return fmt.Sprintf("%d 天", summaryMemo.Get().ActiveDays)
												}, func() string {
													sum := summaryMemo.Get()
													if sum.BusiestTokens == 0 {
														return "—"
													}
													return "峰 " + stats.CompactTokens(sum.BusiestTokens)
												})

												heroMetric("连续活跃", func() string {
													return fmt.Sprintf("%d 天", summaryMemo.Get().LongestStreak)
												}, func() string {
													return fmt.Sprintf("当前 %d 天", summaryMemo.Get().CurrentStreak)
												})
											})
										})

										// 2 & 3. Side-by-Side Heatmap + Daily Trend
										chartCardStyle := s.Of(plateStyle, s.Grow(1), s.MinWidth(0), s.Padding(10, 12), s.Gap(6))
										ui.Row().Style(s.Width(s.Fill), s.Align(s.Stretch), s.Gap(9)).Children(func() {
											ui.Column().Style(chartCardStyle).Children(func() {
												ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													ui.Text("活跃热力").Style(cardTitle)
													ui.Spacer()
													pillGroup(a.heatMetric, []pillOption{{Label: "Token"}, {Label: "次数"}}, true)
													pillGroup(a.heatMode, []pillOption{{Label: "日历"}, {Label: "时段"}}, true)
												})

												heatmapChart(
													c, a.snapSig,
													srcSnapMemo.Get, srcSnapPeek,
													summaryMemo.Get, summaryPeek,
													a.sourceIdx, a.rangeIdx, a.heatMetric, a.heatMode, chartLayoutMode, a.accentIdx, a.heatHover,
												)

												ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													ui.Text(func() string {
														if h := a.heatHover.Get(); h != "" {
															return h
														}
														if a.heatMode.Get() == 0 {
															return "近 22 周"
														}
														return "星期 × 时段"
													}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.Grow(1), s.MinWidth(0), s.SingleLine(true))
													heatmapLegend(c, a.currentSourceKey, a.accentIdx)
												})
											})

											ui.Column().Style(chartCardStyle).Children(func() {
												ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													ui.Text("每日趋势").Style(cardTitle)
													ui.Spacer()
													pillGroup(a.trendMode, []pillOption{{Label: "柱状"}, {Label: "曲线"}}, true)
												})

												dailyStackedChart(
													c, a.snapSig,
													summaryMemo.Get, summaryPeek,
													a.sourceIdx, a.rangeIdx, a.trendMode, chartLayoutMode, a.accentIdx, a.dailyHover,
												)

												ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													ui.Text(func() string {
														if h := a.dailyHover.Get(); h != "" {
															return h
														}
														return fmt.Sprintf("%d 天有记录", len(summaryMemo.Get().Days))
													}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.Grow(1), s.MinWidth(0), s.SingleLine(true))
													trendLegend(a.trendMode, a.accentIdx)
												})
											})
										})

										// 4. Models List (Top 15 + expand toggle, live reactive rows)
										modelsCard(a, summaryMemo.Get, plateStyle, mutedText, numAttr, false)
									})
								},
								// ======================== COMPACT (436 x 612, Slim Vertical Card) ========================
								func() {
									ui.Column().Style(s.Width(s.Fill), s.Gap(7)).Children(func() {
										// 1. Sleek Compact Hero Plate
										ui.Column().Style(plateStyle, s.Padding(9, 11), s.Gap(5)).Children(func() {
											ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
												ui.Text(func() string {
													return sourceHeaderCaption(a.currentSourceKey())
												}).Style(s.FontSize(11.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted))
												ui.Spacer()
												pillGroup(a.rangeIdx, []pillOption{
													{Label: "今天"}, {Label: "7天"}, {Label: "30天"}, {Label: "90天"}, {Label: "全部"},
												}, true)
											})

											ui.Row().Style(s.Width(s.Fill), s.Align(s.End), s.Gap(8)).Children(func() {
												ui.Text(func() string {
													return stats.CompactTokens(summaryMemo.Get().Total)
												}).Style(s.FontSize(25), s.FontWeight(s.Bold), s.LineHeight(1.05), s.LetterSpacing(-0.5), numAttr)

												ui.Spacer()

												ui.Text(func() string {
													sum := summaryMemo.Get()
													if sum.Input+sum.CacheRead > 0 {
														return fmt.Sprintf("命中 %.1f%% · %s 次", sum.CacheHitRate, stats.FormatNumber(int64(sum.Responses)))
													}
													return fmt.Sprintf("%s 次", stats.FormatNumber(int64(sum.Responses)))
												}).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), numAttr, s.Padding(0, 0, 2, 0))
											})

											compositionBar(summaryMemo.Get, summaryPeek)

											ui.Text(func() string {
												sum := summaryMemo.Get()
												if sum.Total == 0 {
													return "暂无数据"
												}
												return fmt.Sprintf("%s 会话 · %d 天 · 连续 %d 天",
													stats.FormatNumber(int64(sum.Sessions)),
													sum.ActiveDays,
													sum.LongestStreak,
												)
											}).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), numAttr, s.SingleLine(true))
										})

										// 2. Single Switchable Chart Plate (热力 / 趋势)
										ui.Column().Style(plateStyle, s.Padding(9, 11), s.Gap(5.5)).Children(func() {
											ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
												pillGroup(a.compactChartTab, []pillOption{{Label: "热力"}, {Label: "趋势"}}, true)
												ui.Spacer()
												ui.Show(
													func() bool { return a.compactChartTab.Get() == 0 },
													func() {
														ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
															pillGroup(a.heatMetric, []pillOption{{Label: "Token"}, {Label: "次数"}}, true)
															pillGroup(a.heatMode, []pillOption{{Label: "日历"}, {Label: "时段"}}, true)
														})
													},
													func() {
														pillGroup(a.trendMode, []pillOption{{Label: "柱状"}, {Label: "曲线"}}, true)
													},
												)
											})

											ui.Show(
												func() bool { return a.compactChartTab.Get() == 0 },
												func() {
													heatmapChart(
														c, a.snapSig,
														srcSnapMemo.Get, srcSnapPeek,
														summaryMemo.Get, summaryPeek,
														a.sourceIdx, a.rangeIdx, a.heatMetric, a.heatMode, chartLayoutMode, a.accentIdx, a.heatHover,
													)
													ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
														ui.Text(func() string {
															if h := a.heatHover.Get(); h != "" {
																return h
															}
															if a.heatMode.Get() == 0 {
																return "近 22 周"
															}
															return "星期 × 时段"
														}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.Grow(1), s.MinWidth(0), s.SingleLine(true))
														heatmapLegend(c, a.currentSourceKey, a.accentIdx)
													})
												},
												func() {
													dailyStackedChart(
														c, a.snapSig,
														summaryMemo.Get, summaryPeek,
														a.sourceIdx, a.rangeIdx, a.trendMode, chartLayoutMode, a.accentIdx, a.dailyHover,
													)
													ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
														ui.Text(func() string {
															if h := a.dailyHover.Get(); h != "" {
																return h
															}
															return fmt.Sprintf("%d 天有记录", len(summaryMemo.Get().Days))
														}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.Grow(1), s.MinWidth(0), s.SingleLine(true))
														trendLegend(a.trendMode, a.accentIdx)
													})
												},
											)
										})

										// 3. Models Breakdown Plate
										modelsCard(a, summaryMemo.Get, plateStyle, mutedText, numAttr, true)
									})
								},
							)
						})

					// Soft macOS 26 scroll edges (gradient-only: zero backdrop readback, keeps framebufferOnly=1).
					ui.Show(func() bool { return statsScroll.Y() > 4 }, func() {
						ui.Box().Style(
							s.Position(s.Absolute),
							s.Top(0),
							s.Left(0),
							s.Right(0),
							s.Height(14),
						).Material(glass.ScrollEdge{Hard: false})
					})
					ui.Show(func() bool { return statsScroll.MaxY() > 4 && statsScroll.Y() < statsScroll.MaxY()-4 }, func() {
						ui.Box().Style(
							s.Position(s.Absolute),
							s.Bottom(0),
							s.Left(0),
							s.Right(0),
							s.Height(14),
						).Material(glass.ScrollEdge{Hard: false, Bottom: true})
					})
				})
			},
		)

		// Quiet Footer
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(func() string {
				if a.scanningSig.Get() {
					return "扫描中…"
				}
				if bf := a.backfillSig.Get(); bf != "" {
					return bf
				}
				snap := a.snapSig.Get()
				if snap == nil {
					return "加载中…"
				}
				if !isComfy() {
					return fmt.Sprintf("%s · %s 会话", snap.GeneratedAt.Format("15:04"), stats.FormatNumber(int64(snap.ActiveDBCount)))
				}
				return fmt.Sprintf(
					"%s 更新 · %s 会话 · %dms",
					snap.GeneratedAt.Format("15:04"),
					stats.FormatNumber(int64(snap.ActiveDBCount)),
					snap.ScanDuration.Milliseconds(),
				)
			}).Style(mutedText, s.Grow(1), s.MinWidth(0), s.SingleLine(true), numAttr, s.Padding(0, 0, 0, 4))

			ui.Button("退出").Label("退出应用").Style(
				s.Background(s.Transparent),
				s.BorderWidth(0),
				s.TextColor(s.Palette.TextMuted),
				s.FontSize(11.5),
				s.Padding(2.5, 7),
				s.Radius(999),
				s.Cursor(s.CursorPointer),
				s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
			).OnClick(a.quit)
		})
	})
}

func sourceHeaderCaption(sk stats.SourceKey) string {
	switch sk {
	case stats.SourceAgy:
		return "Antigravity"
	case stats.SourceCodex:
		return "Codex"
	case stats.SourceOMP:
		return "OMP"
	case stats.SourcePi:
		return "Pi"
	case stats.SourceClaude:
		return "Claude Code"
	case stats.SourceOpenCode:
		return "OpenCode"
	case stats.SourceCursor:
		return "Cursor"
	case stats.SourceCopilot:
		return "GitHub Copilot"
	case stats.SourceZed:
		return "Zed"
	case stats.SourceGemini:
		return "Gemini CLI"
	case stats.SourceCline:
		return "Cline"
	case stats.SourceRoo:
		return "Roo Code"
	case stats.SourceQwen:
		return "Qwen Code"
	case stats.SourceDroid:
		return "Factory Droid"
	case stats.SourceAmp:
		return "Amp"
	default:
		return "总消耗"
	}
}

func heatmapLegend(c *ui.Context, sourceFn func() stats.SourceKey, accentIdx *ui.Signal[int]) {
	ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
		ui.Text("少").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
		for step := 0; step < 5; step++ {
			st := step
			ui.Box().Style(
				s.Width(8.5),
				s.Height(8.5),
				s.Radius(2),
				s.Dynamic(func() s.Attr {
					sk := sourceFn()
					dark := c.Theme().Dark
					ai := accentIdx.Get()
					var col s.Color
					switch st {
					case 0:
						col = heatmapColor(0, 1, dark, sk, ai)
					case 1:
						col = heatmapColor(0.05, 1, dark, sk, ai)
					case 2:
						col = heatmapColor(0.20, 1, dark, sk, ai)
					case 3:
						col = heatmapColor(0.50, 1, dark, sk, ai)
					default:
						col = heatmapColor(0.90, 1, dark, sk, ai)
					}
					return s.Background(col)
				}),
			)
		}
		ui.Text("多").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
	})
}

func trendLegend(trendMode *ui.Signal[int], accentIdx *ui.Signal[int]) {
	ui.Show(
		func() bool { return trendMode.Get() == 0 },
		func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
				legendDot("入", colorInput)
				legendDot("出", colorOutput)
				legendDot("缓", colorCacheRead)
			})
		},
		func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(3)).Children(func() {
					ui.Box().Style(
						s.Width(6),
						s.Height(6),
						s.Radius(2),
						s.Dynamic(func() s.Attr {
							return s.Background(getAccentPreset(accentIdx.Get()).Accent)
						}),
					)
					ui.Text("总").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
				})
				legendDot("缓", colorCacheRead)
			})
		},
	)
}

type modelRowIdentity struct {
	Key    string
	Source stats.SourceKey
	Model  string
}

func modelRowIdentitiesEqual(x, y []modelRowIdentity) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func modelsCard(
	a *app,
	summaryGet func() stats.RangeSummary,
	plateStyle, mutedText, numAttr s.Attr,
	compact bool,
) {
	pad := s.Padding(11, 13)
	gap := s.Gap(7)
	listGap := float32(7)
	if compact {
		pad = s.Padding(8.5, 10.5, 9.5, 10.5)
		gap = s.Gap(5.5)
		listGap = 6
	}

	expanded := ui.NewSignal(false)

	modelsMapMemo := ui.NewMemoFunc(func() map[string]stats.ModelUsage {
		ms := summaryGet().Models
		out := make(map[string]stats.ModelUsage, len(ms))
		for _, m := range ms {
			out[string(m.Source)+":"+m.Model] = m
		}
		return out
	}, nil)

	visibleRowsMemo := ui.NewMemoFunc(func() []modelRowIdentity {
		ms := summaryGet().Models
		limit := len(ms)
		if !expanded.Get() && limit > defaultVisibleModels {
			limit = defaultVisibleModels
		}
		out := make([]modelRowIdentity, limit)
		for i := 0; i < limit; i++ {
			m := ms[i]
			out[i] = modelRowIdentity{
				Key:    string(m.Source) + ":" + m.Model,
				Source: m.Source,
				Model:  m.Model,
			}
		}
		return out
	}, modelRowIdentitiesEqual)

	ui.Column().Style(plateStyle, pad, gap).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text("模型用量").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Spacer()
			ui.Text(func() string {
				sum := summaryGet()
				return fmt.Sprintf("%d 模型 · %s 次", len(sum.Models), stats.FormatNumber(int64(sum.Responses)))
			}).Style(mutedText, numAttr)
		})

		ui.Show(
			func() bool { return len(summaryGet().Models) == 0 },
			func() {
				ui.Text("暂无数据").Style(mutedText)
			},
			func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(listGap)).Children(func() {
					ui.For(visibleRowsMemo, func(it modelRowIdentity) string { return it.Key }, func(it modelRowIdentity) {
						barColor := sourceColor(it.Source)
						rowKey := it.Key
						ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
								ui.Show(func() bool { return a.currentSourceKey() == stats.SourceAll }, func() {
									ui.Box().Style(s.Width(5), s.Height(5), s.Radius(2.5), s.Background(barColor))
								})
								ui.Text(it.Model).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12), s.SingleLine(true))
								ui.Text(func() string {
									m := modelsMapMemo.Get()[rowKey]
									tot := summaryGet().Total
									share := 0.0
									if tot > 0 {
										share = float64(m.Total()) / float64(tot) * 100
									}
									if compact {
										return fmt.Sprintf("%.1f%%", share)
									}
									if m.Input+m.CacheRead > 0 {
										return fmt.Sprintf("%.1f%% · 命中 %.0f%%", share, m.CacheHitRate())
									}
									return fmt.Sprintf("%.1f%% · %s 次", share, stats.FormatNumber(int64(m.Responses)))
								}).Style(mutedText, numAttr)
								ui.Text(func() string {
									m := modelsMapMemo.Get()[rowKey]
									return stats.CompactTokens(m.Total())
								}).Style(s.FontSize(12), s.FontWeight(s.Semibold), numAttr)
							})
							ui.Box().Style(
								s.Width(s.Fill),
								s.Height(2.5),
								s.Radius(1.5),
								s.Background(colBarTrack),
							).Children(func() {
								ui.Box().Style(
									s.Height(s.Fill),
									s.Radius(1.5),
									s.Background(barColor),
									s.Width(func() s.Length {
										m := modelsMapMemo.Get()[rowKey]
										tot := summaryGet().Total
										if tot <= 0 {
											return s.Percent(0)
										}
										pct := float32(m.Total()) / float32(tot) * 100
										if pct < 1 && m.Total() > 0 {
											pct = 1
										}
										return s.Percent(pct)
									}),
								)
							})
						})
					})

					ui.Show(func() bool { return len(summaryGet().Models) > defaultVisibleModels }, func() {
						ui.Row().Style(s.Width(s.Fill), s.Justify(s.Center), s.Padding(2, 0, 0, 0)).Children(func() {
							ui.Button("").
								Label("展开或收起全部模型").
								Style(
									s.Background(colPillTrack),
									s.BorderWidth(0),
									s.Radius(999),
									s.Padding(3.5, 11),
									s.TextColor(s.Palette.TextMuted),
									s.Cursor(s.CursorPointer),
									s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
								).
								OnClick(func() {
									expanded.Set(!expanded.Peek())
								}).
								Children(func() {
									ui.Text(func() string {
										if expanded.Get() {
											return "收起模型列表"
										}
										return fmt.Sprintf("展开全部 %d 个模型", len(summaryGet().Models))
									}).Style(s.FontSize(11), s.FontWeight(s.Medium), numAttr)
								})
						})
					})
				})
			},
		)
	})
}

type pillOption struct {
	Label string
	Dot   s.Color
}

type sourcePillItem struct {
	Idx   int
	Key   stats.SourceKey
	Label string
	Dot   s.Color
}

type sourceStripState struct {
	items         []sourcePillItem
	hiddenCount   int
	hiddenTooltip string
	expanded      bool
}

func sourcePillItemsEqual(x, y []sourcePillItem) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i].Idx != y[i].Idx {
			return false
		}
	}
	return true
}

func sourceStripStateEqual(x, y sourceStripState) bool {
	return x.hiddenCount == y.hiddenCount &&
		x.hiddenTooltip == y.hiddenTooltip &&
		x.expanded == y.expanded &&
		sourcePillItemsEqual(x.items, y.items)
}

func estimateSourcePillWidth(label string, hasDot bool, comfy bool) float32 {
	var textW float32
	for _, r := range label {
		switch {
		case r > 127:
			textW += 12.0
		case r >= 'A' && r <= 'Z':
			textW += 8.2
		case r == 'i' || r == 'l' || r == 't' || r == 'r' || r == 'f' || r == 'j':
			textW += 5.0
		case r == 'm' || r == 'w':
			textW += 9.6
		default:
			textW += 6.9
		}
	}
	padW := float32(12.0)
	if comfy {
		padW = 15.0
	}
	dotW := float32(0)
	if hasDot {
		dotW = 8.5
	}
	return textW + padW + dotW
}

func activeSortedSourcePills(snap *stats.Snapshot, selectedIdx int) []sourcePillItem {
	type rankedSource struct {
		item       sourcePillItem
		total      int64
		activeSess int
	}
	ranked := make([]rankedSource, 0, len(stats.AllSourceKeys)-1)
	for i := 1; i < len(stats.AllSourceKeys); i++ {
		sk := stats.AllSourceKeys[i]
		var total int64
		var activeSess int
		if snap != nil {
			ss := snap.BySource[sk]
			total = ss.Ranges[stats.RangeAll].Total
			activeSess = ss.ActiveSessions
		}
		if selectedIdx != i && total <= 0 && activeSess <= 0 {
			continue
		}
		ranked = append(ranked, rankedSource{
			item: sourcePillItem{
				Idx:   i,
				Key:   sk,
				Label: sourceLabel(sk),
				Dot:   sourceColor(sk),
			},
			total:      total,
			activeSess: activeSess,
		})
	}
	slices.SortFunc(ranked, func(a, b rankedSource) int {
		if c := cmp.Compare(b.total, a.total); c != 0 {
			return c
		}
		if c := cmp.Compare(b.activeSess, a.activeSess); c != 0 {
			return c
		}
		return cmp.Compare(a.item.Idx, b.item.Idx)
	})

	out := make([]sourcePillItem, 0, 1+len(ranked))
	out = append(out, sourcePillItem{
		Idx:   0,
		Key:   stats.SourceAll,
		Label: sourceLabel(stats.SourceAll),
	})
	for _, r := range ranked {
		out = append(out, r.item)
	}
	return out
}

func packCollapsedSourcePills(all []sourcePillItem, selectedIdx int, comfy bool) ([]sourcePillItem, []sourcePillItem) {
	const gap = float32(1.5)
	fullBudget := float32(394)
	toggleReserve := float32(36)
	if comfy {
		fullBudget = 768
		toggleReserve = 42
	}

	var totalW float32
	for i, it := range all {
		if i > 0 {
			totalW += gap
		}
		totalW += estimateSourcePillWidth(it.Label, it.Idx != 0, comfy)
	}
	if totalW <= fullBudget || len(all) <= 2 {
		return all, nil
	}

	pillBudget := fullBudget - toggleReserve
	used := estimateSourcePillWidth(all[0].Label, false, comfy)
	cut := 1
	for cut < len(all) {
		w := estimateSourcePillWidth(all[cut].Label, true, comfy)
		if cut > 1 && used+gap+w > pillBudget {
			break
		}
		used += gap + w
		cut++
	}

	selPos := -1
	if selectedIdx != 0 {
		for i := cut; i < len(all); i++ {
			if all[i].Idx == selectedIdx {
				selPos = i
				break
			}
		}
	}
	if selPos < 0 {
		return all[:cut], all[cut:]
	}

	// Keep the active folded source visible on Row 1 while staying within the width budget.
	selItem := all[selPos]
	selW := estimateSourcePillWidth(selItem.Label, true, comfy)
	prefixBudget := pillBudget - gap - selW

	vis := make([]sourcePillItem, 0, cut+1)
	vis = append(vis, all[0])
	used = estimateSourcePillWidth(all[0].Label, false, comfy)
	for i := 1; i < len(all); i++ {
		if i == selPos {
			continue
		}
		w := estimateSourcePillWidth(all[i].Label, true, comfy)
		if used+gap+w > prefixBudget {
			break
		}
		used += gap + w
		vis = append(vis, all[i])
	}
	vis = append(vis, selItem)

	hid := make([]sourcePillItem, 0, len(all)-len(vis))
	for _, it := range all {
		inVis := false
		for _, v := range vis {
			if v.Idx == it.Idx {
				inVis = true
				break
			}
		}
		if !inVis {
			hid = append(hid, it)
		}
	}
	return vis, hid
}

func (a *app) sourcePillStrip(layoutMode *ui.Signal[int]) {
	stateMemo := ui.NewMemoFunc(func() sourceStripState {
		comfy := layoutMode.Get() == 1
		all := activeSortedSourcePills(a.snapSig.Get(), a.sourceIdx.Get())
		vis, hid := packCollapsedSourcePills(all, a.sourceIdx.Get(), comfy)
		if len(hid) == 0 {
			return sourceStripState{items: all}
		}
		tipParts := make([]string, len(hid))
		for i, h := range hid {
			tipParts[i] = h.Label
		}
		tip := "展开更多来源：" + strings.Join(tipParts, " · ")
		if a.sourcesExpanded.Get() {
			return sourceStripState{
				items:         all,
				hiddenCount:   len(hid),
				hiddenTooltip: tip,
				expanded:      true,
			}
		}
		return sourceStripState{
			items:         vis,
			hiddenCount:   len(hid),
			hiddenTooltip: tip,
			expanded:      false,
		}
	}, sourceStripStateEqual)

	itemsMemo := ui.NewMemoFunc(func() []sourcePillItem {
		return stateMemo.Get().items
	}, sourcePillItemsEqual)

	ui.Row().Style(
		s.Background(colPillTrack),
		s.Padding(2.5),
		s.Align(s.Center),
		s.MinWidth(0),
		s.Shrink(1),
		s.Dynamic(func() s.Attr {
			st := stateMemo.Get()
			fillAttr := s.Attr{}
			if layoutMode.Get() == 0 {
				fillAttr = s.Width(s.Fill)
			}
			if st.expanded {
				return s.Of(fillAttr, s.Radius(12), s.Wrap(true), s.GapX(2), s.GapY(3))
			}
			return s.Of(fillAttr, s.Radius(999), s.Wrap(false), s.Gap(1.5))
		}),
	).Children(func() {
		ui.For(itemsMemo, func(it sourcePillItem) string { return string(it.Key) }, func(it sourcePillItem) {
			ui.Button("").
				Label(it.Label).
				Style(
					s.BorderWidth(0),
					s.Radius(999),
					s.Cursor(s.CursorPointer),
					s.Dynamic(func() s.Attr {
						pad := s.Padding(3, 7.5)
						if layoutMode.Get() == 0 {
							pad = s.Padding(3, 6)
						}
						if a.sourceIdx.Get() == it.Idx {
							return s.Of(pad, s.Background(colPillActive), s.TextColor(s.Palette.Text))
						}
						return s.Of(
							pad,
							s.Background(s.Transparent),
							s.TextColor(s.Palette.TextMuted),
							s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
						)
					}),
				).
				OnClick(func() { a.sourceIdx.Set(it.Idx) }).
				Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(3.5)).Children(func() {
						if it.Dot.IsSet() {
							ui.Box().Style(s.Width(5), s.Height(5), s.Radius(2.5), s.Background(it.Dot))
						}
						ui.Text(it.Label).Style(s.FontSize(11.5), s.FontWeight(s.Medium), s.SingleLine(true))
					})
				})
		})

		ui.Show(func() bool {
			st := stateMemo.Get()
			return !st.expanded && st.hiddenCount > 0 && layoutMode.Get() == 0
		}, func() {
			ui.Spacer()
		})

		ui.Show(func() bool {
			st := stateMemo.Get()
			return st.hiddenCount > 0 || st.expanded
		}, func() {
			ui.Button("").
				Label(func() string {
					if stateMemo.Get().expanded {
						return "收起更多来源"
					}
					return "展开更多来源"
				}).
				Tooltip(func() string {
					st := stateMemo.Get()
					if st.expanded {
						return "收起客户端列表"
					}
					return st.hiddenTooltip
				}).
				Style(
					s.BorderWidth(0),
					s.Radius(999),
					s.Cursor(s.CursorPointer),
					s.Dynamic(func() s.Attr {
						pad := s.Padding(3, 6.5)
						if layoutMode.Get() == 1 {
							pad = s.Padding(3, 7.5)
						}
						if stateMemo.Get().expanded {
							acc := getAccentPreset(a.accentIdx.Get()).Accent
							return s.Of(
								pad,
								s.Background(acc.Alpha(0.15)),
								s.TextColor(acc),
								s.Hover(s.Background(acc.Alpha(0.22))),
							)
						}
						return s.Of(
							pad,
							s.Background(colGhostHover),
							s.TextColor(s.Palette.TextMuted),
							s.Hover(s.Background(colPillActive), s.TextColor(s.Palette.Text)),
						)
					}),
				).
				OnClick(func() {
					a.sourcesExpanded.Set(!a.sourcesExpanded.Peek())
				}).
				Children(func() {
					ui.Text(func() string {
						st := stateMemo.Get()
						if st.expanded {
							return "收起"
						}
						return fmt.Sprintf("+%d", st.hiddenCount)
					}).Style(s.FontSize(11), s.FontWeight(s.Semibold), s.FontFeatures("tnum"), s.SingleLine(true))
				})
		})
	})
}

func pillGroup(selected *ui.Signal[int], opts []pillOption, compact bool) {
	padV, padH := float32(3.5), float32(9)
	fontSize := float32(12)
	if compact {
		padV, padH = 2.5, 6.5
		fontSize = 11.5
	}

	ui.Row().Style(
		s.Background(colPillTrack),
		s.Radius(999),
		s.Padding(2.5),
		s.Gap(1.5),
		s.Align(s.Center),
	).Children(func() {
		for i, opt := range opts {
			idx := i
			option := opt
			ui.Button("").
				Label(option.Label).
				Style(
					s.BorderWidth(0),
					s.Radius(999),
					s.Padding(padV, padH),
					s.Cursor(s.CursorPointer),
					s.Dynamic(func() s.Attr {
						if selected.Get() == idx {
							return s.Of(s.Background(colPillActive), s.TextColor(s.Palette.Text))
						}
						return s.Of(
							s.Background(s.Transparent),
							s.TextColor(s.Palette.TextMuted),
							s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
						)
					}),
				).
				OnClick(func() { selected.Set(idx) }).
				Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
						if option.Dot.IsSet() {
							ui.Box().Style(s.Width(5), s.Height(5), s.Radius(2.5), s.Background(option.Dot))
						}
						ui.Text(option.Label).Style(s.FontSize(fontSize), s.FontWeight(s.Medium), s.SingleLine(true))
					})
				})
		}
	})
}

func ghostIconButton[T ui.StringValue, S ui.SVGValue](
	label string,
	tip T,
	icon S,
	disabledFn func() bool,
	activeFn func() bool,
	accentFn func() s.Color,
	onClick func(),
) {
	btn := ui.Button("").
		Label(label).
		Tooltip(tip).
		Style(
			s.Width(28),
			s.Height(28),
			s.Padding(0),
			s.Radius(999),
			s.BorderWidth(0),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Cursor(s.CursorPointer),
			s.Dynamic(func() s.Attr {
				if activeFn != nil && activeFn() {
					acc := getAccentPreset(defaultAccentIdx).Accent
					if accentFn != nil {
						acc = accentFn()
					}
					return s.Of(s.Background(acc.Alpha(0.16)), s.TextColor(acc))
				}
				return s.Of(
					s.Background(s.Transparent),
					s.TextColor(s.Palette.TextMuted),
					s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
				)
			}),
		).
		OnClick(onClick).
		Children(func() {
			ui.Icon(icon).Style(s.FontSize(14))
		})
	if disabledFn != nil {
		btn.Disabled(disabledFn)
	}
}

func sourceBadge(name string, dot s.Color, valFn func() string) {
	ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
		ui.Box().Style(s.Width(5), s.Height(5), s.Radius(2.5), s.Background(dot))
		ui.Text(name).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
		ui.Text(valFn).Style(s.FontSize(11.5), s.FontWeight(s.Semibold), s.FontFeatures("tnum"))
	})
}

func heroMetric(label string, valFn, noteFn func() string) {
	ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
		ui.Text(label).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
		ui.Text(valFn).Style(s.FontSize(14.5), s.FontWeight(s.Semibold), s.FontFeatures("tnum"), s.SingleLine(true))
		ui.Text(noteFn).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), s.FontFeatures("tnum"), s.SingleLine(true))
	})
}

func legendDot(label string, col s.Color) {
	ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
		ui.Box().Style(s.Width(7.5), s.Height(7.5), s.Radius(2), s.Background(col))
		ui.Text(label).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
	})
}
