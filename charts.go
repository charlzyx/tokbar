package main

import (
	"fmt"
	"math"
	"time"

	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func compositionBar(sumFn func() stats.RangeSummary) {
	var bar ui.Element
	bar = ui.Box().
		Style(s.Width(s.Fill), s.Height(6)).
		Draw(func(p *ui.Painter, r ui.Rect) {
			th := p.Theme()
			sum := sumFn()
			track := s.RGBA(255, 255, 255, 0.06)
			if !th.Dark {
				track = s.RGBA(0, 0, 0, 0.06)
			}
			p.Fill(r, track, 3)

			total := sum.Total
			if total <= 0 {
				return
			}

			type part struct {
				val int64
				col s.Color
			}
			raw := []part{
				{sum.CacheRead, colorCacheRead},
				{sum.Input, colorInput},
				{sum.Output, colorOutput},
				{sum.TotalOnly, colorTotalOnly},
			}
			var parts []part
			for _, pt := range raw {
				if pt.val > 0 {
					parts = append(parts, pt)
				}
			}
			if len(parts) == 0 {
				return
			}

			const gap = float32(1.5)
			availW := max(float32(4), r.W-gap*float32(len(parts)-1))
			x := r.X
			for i, pt := range parts {
				w := availW * float32(float64(pt.val)/float64(total))
				if i == len(parts)-1 {
					w = (r.X + r.W) - x
				}
				if w < 2 {
					w = 2
				}
				if x+w > r.X+r.W {
					w = (r.X + r.W) - x
				}
				if w > 0 {
					p.Fill(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, pt.col, 3)
				}
				x += w + gap
			}
		})

	ui.Effect(func() {
		sumFn()
		bar.Repaint()
	})
}

func drawFloatingTip(p *ui.Painter, c *ui.Context, bounds, anchor ui.Rect, text string, th *ui.Theme) {
	if text == "" {
		return
	}
	tipStyle := s.Of(s.FontSize(11), s.FontWeight(s.Medium), s.FontFeatures("tnum"))
	lay := c.ShapeText(text, tipStyle, 0)
	const padX = float32(8)
	const padY = float32(4.5)
	w := lay.Width + padX*2
	h := lay.Height + padY*2

	tipX := anchor.X + anchor.W/2 - w/2
	if tipX+w > bounds.X+bounds.W-2 {
		tipX = bounds.X + bounds.W - w - 2
	}
	if tipX < bounds.X+2 {
		tipX = bounds.X + 2
	}

	tipY := anchor.Y - h - 6
	if tipY < bounds.Y {
		tipY = anchor.Y + anchor.H + 6
	}
	if tipY+h > bounds.Y+bounds.H-1 {
		tipY = max(bounds.Y+1, bounds.Y+bounds.H-h-1)
	}

	bg := s.RGBA(24, 24, 30, 0.94)
	border := s.RGBA(255, 255, 255, 0.16)
	if !th.Dark {
		bg = s.RGBA(255, 255, 255, 0.97)
		border = s.RGBA(0, 0, 0, 0.14)
	}
	rect := ui.Rect{X: tipX, Y: tipY, W: w, H: h}
	p.Fill(rect, bg, 6)
	p.Border(rect, border, 1, 6)
	p.Text(lay, tipX+padX, tipY+padY, th.Text)
}

func heatmapChart(
	c *ui.Context,
	srcSnapFn func() stats.SourceSnapshot,
	sumFn func() stats.RangeSummary,
	sourceIdx *ui.Signal[int],
	metricSig *ui.Signal[int],
	modeSig *ui.Signal[int],
	layoutMode *ui.Signal[int],
	accentIdx *ui.Signal[int],
	hoverSig *ui.Signal[string],
) {
	hoveredIdx := -1
	var canvas ui.Element

	type cellHit struct {
		localRect ui.Rect // relative to canvas box (for OnPointerMove)
		drawRect  ui.Rect // window coords (for Painter highlight & tooltip)
		cornerR   float32
		info      string
	}
	var hits []cellHit

	labelStyle := s.Of(s.FontSize(10.5), s.FontWeight(s.Regular))

	canvas = ui.Box().
		Label("活跃热力画布").
		Style(
			s.Width(s.Fill),
			s.Height(func() s.Length {
				if layoutMode.Get() == 1 {
					return s.Px(120)
				}
				return s.Px(100)
			}),
		).
		OnPointerMove(func(x, y float32) {
			found := -1
			for i, h := range hits {
				if x >= h.localRect.X && x <= h.localRect.X+h.localRect.W && y >= h.localRect.Y && y <= h.localRect.Y+h.localRect.H {
					found = i
					break
				}
			}
			if found != hoveredIdx {
				hoveredIdx = found
				if found >= 0 {
					hoverSig.Set(hits[found].info)
				} else {
					hoverSig.Set("")
				}
				canvas.Repaint()
			}
		}).
		OnHover(func(in bool) {
			if !in && hoveredIdx != -1 {
				hoveredIdx = -1
				hoverSig.Set("")
				canvas.Repaint()
			}
		}).
		Draw(func(p *ui.Painter, r ui.Rect) {
			hits = hits[:0]
			srcSnap := srcSnapFn()
			sum := sumFn()
			metric := metricSig.Peek()
			mode := modeSig.Peek()
			sk := stats.SourceAll
			if idx := sourceIdx.Peek(); idx >= 0 && idx < len(stats.AllSourceKeys) {
				sk = stats.AllSourceKeys[idx]
			}
			th := p.Theme()

			if mode == 0 {
				// Responsive multi-week calendar heatmap filling available card width with crisp rounded squares.
				const rows = 7
				const leftPad = float32(18)
				const topPad = float32(15)
				gap := float32(3)
				if r.W < 380 {
					gap = 2.5
				}

				gridW := max(float32(10), r.W-leftPad)
				gridH := max(float32(10), r.H-topPad)
				cellFromH := clampFloat32((gridH-float32(rows-1)*gap)/float32(rows), 8, 13.5)
				cols := int((gridW + gap) / (cellFromH + gap))
				if cols < 16 {
					cols = 16
				} else if cols > 52 {
					cols = 52
				}
				cell := min(cellFromH, (gridW-float32(cols-1)*gap)/float32(cols))
				if cell < 5 {
					cell = 5
				}
				step := cell + gap
				totalGridW := float32(cols)*cell + float32(cols-1)*gap
				originX := r.X + leftPad + max(float32(0), (gridW-totalGridW)/2)
				originY := r.Y + topPad
				cornerR := min(float32(2.6), cell*0.24)

				wdayLabels := [7]string{"一", "", "三", "", "五", "", ""}
				for row := 0; row < rows; row++ {
					if wdayLabels[row] == "" {
						continue
					}
					lay := c.ShapeText(wdayLabels[row], labelStyle, 0)
					cy := originY + float32(row)*step + (cell-lay.Height)/2
					p.Text(lay, r.X, cy, th.TextMuted)
				}

				endDate := time.Now()
				if srcSnap.LastDate != "" {
					if parsed, err := time.Parse("2006-01-02", srcSnap.LastDate); err == nil && parsed.After(endDate) {
						endDate = parsed
					}
				}

				endWday := (int(endDate.Weekday()) + 6) % 7 // Mon=0..Sun=6
				startDate := endDate.AddDate(0, 0, -(cols-1)*7-endWday)

				var maxVal float64 = 1
				for _, ds := range srcSnap.AllDays {
					v := float64(ds.Total())
					if metric == 1 {
						v = float64(ds.Responses)
					}
					if v > maxVal {
						maxVal = v
					}
				}

				lastMonth := time.Month(0)
				lastLabelX := float32(-1000)
				for col := 0; col < cols; col++ {
					colStart := startDate.AddDate(0, 0, col*7)
					colX := originX + float32(col)*step
					if colStart.Month() != lastMonth {
						lastMonth = colStart.Month()
						if colX-lastLabelX >= 28 && r.X+r.W-colX >= 22 {
							mLay := c.ShapeText(fmt.Sprintf("%d月", int(lastMonth)), labelStyle, 0)
							p.Text(mLay, colX, r.Y, th.TextMuted)
							lastLabelX = colX
						}
					}

					for row := 0; row < rows; row++ {
						dayDt := startDate.AddDate(0, 0, col*7+row)
						if dayDt.After(endDate) {
							continue
						}
						dayStr := dayDt.Format("2006-01-02")
						ds, hasDay := srcSnap.AllDays[dayStr]

						var val float64
						if hasDay {
							if metric == 0 {
								val = float64(ds.Total())
							} else {
								val = float64(ds.Responses)
							}
						}

						cellRect := ui.Rect{
							X: colX,
							Y: originY + float32(row)*step,
							W: cell,
							H: cell,
						}
						fill := heatmapColor(val, maxVal, th.Dark, sk, accentIdx.Peek())
						p.Fill(cellRect, fill, cornerR)

						info := fmt.Sprintf("%s · 无记录", dayStr)
						if hasDay {
							if ds.Input+ds.CacheRead > 0 {
								info = fmt.Sprintf(
									"%s · %s · 命中率 %.1f%% · %s 次",
									dayStr,
									stats.CompactTokens(ds.Total()),
									ds.CacheHitRate(),
									stats.FormatNumber(int64(ds.Responses)),
								)
							} else {
								info = fmt.Sprintf(
									"%s · %s · %s 次",
									dayStr,
									stats.CompactTokens(ds.Total()),
									stats.FormatNumber(int64(ds.Responses)),
								)
							}
						}
						pad := gap / 2
						hits = append(hits, cellHit{
							localRect: ui.Rect{
								X: cellRect.X - r.X - pad,
								Y: cellRect.Y - r.Y - pad,
								W: cellRect.W + gap,
								H: cellRect.H + gap,
							},
							drawRect: cellRect,
							cornerR:  cornerR,
							info:     info,
						})
					}
				}
			} else {
				// 7 x 24 Weekday x Hour heatmap
				const cols = 24
				const rows = 7
				const leftPad = float32(22)
				const topPad = float32(17)
				const gap = float32(2.5)

				gridW := max(float32(24), r.W-leftPad)
				gridH := max(float32(14), r.H-topPad)
				cellW := (gridW - float32(cols-1)*gap) / float32(cols)
				cellH := (gridH - float32(rows-1)*gap) / float32(rows)
				originX := r.X + leftPad
				originY := r.Y + topPad

				for h := 0; h < cols; h += 3 {
					hLay := c.ShapeText(fmt.Sprintf("%02d", h), labelStyle, 0)
					hx := originX + float32(h)*(cellW+gap) + (cellW-hLay.Width)/2
					p.Text(hLay, hx, r.Y, th.TextMuted)
				}

				wdays := [7]string{"一", "二", "三", "四", "五", "六", "日"}
				var maxVal float64 = 1
				for w := 0; w < rows; w++ {
					for h := 0; h < cols; h++ {
						cell := sum.WeekdayHour[w][h]
						v := float64(cell.Tokens)
						if metric == 1 {
							v = float64(cell.Responses)
						}
						if v > maxVal {
							maxVal = v
						}
					}
				}

				for w := 0; w < rows; w++ {
					wLay := c.ShapeText("周"+wdays[w], labelStyle, 0)
					wy := originY + float32(w)*(cellH+gap) + (cellH-wLay.Height)/2
					p.Text(wLay, r.X, wy, th.TextMuted)

					for h := 0; h < cols; h++ {
						cellData := sum.WeekdayHour[w][h]
						v := float64(cellData.Tokens)
						if metric == 1 {
							v = float64(cellData.Responses)
						}
						cellRect := ui.Rect{
							X: originX + float32(h)*(cellW+gap),
							Y: originY + float32(w)*(cellH+gap),
							W: cellW,
							H: cellH,
						}
						fill := heatmapColor(v, maxVal, th.Dark, sk, accentIdx.Peek())
						p.Fill(cellRect, fill, 2.5)

						info := fmt.Sprintf(
							"周%s %02d:00–%02d:59 · %s · %s 次",
							wdays[w],
							h,
							h,
							stats.CompactTokens(cellData.Tokens),
							stats.FormatNumber(int64(cellData.Responses)),
						)
						pad := gap / 2
						hits = append(hits, cellHit{
							localRect: ui.Rect{
								X: cellRect.X - r.X - pad,
								Y: cellRect.Y - r.Y - pad,
								W: cellRect.W + gap,
								H: cellRect.H + gap,
							},
							drawRect: cellRect,
							cornerR:  2.5,
							info:     info,
						})
					}
				}
			}

			if hoveredIdx >= 0 && hoveredIdx < len(hits) {
				hh := hits[hoveredIdx]
				p.Border(hh.drawRect, th.Text.Alpha(0.92), 1.5, hh.cornerR)
				drawFloatingTip(p, c, r, hh.drawRect, hh.info, th)
			}
		})

	ui.Effect(func() {
		srcSnapFn()
		sumFn()
		sourceIdx.Get()
		metricSig.Get()
		modeSig.Get()
		layoutMode.Get()
		accentIdx.Get()
		hoveredIdx = -1
		canvas.Repaint()
	})
}

func dailyStackedChart(
	c *ui.Context,
	sumFn func() stats.RangeSummary,
	sourceIdx *ui.Signal[int],
	modeSig *ui.Signal[int],
	layoutMode *ui.Signal[int],
	accentIdx *ui.Signal[int],
	hoverSig *ui.Signal[string],
) {
	hoveredCol := -1
	lastH := float32(134)
	var canvas ui.Element

	type colHit struct {
		x0, x1     float32 // relative to canvas X (for OnPointerMove)
		cx, cy     float32 // curve crosshair point in window coords
		anchorRect ui.Rect // window coords (for floating tooltip)
		info       string
	}
	var colsHit []colHit

	labelStyle := s.Of(s.FontSize(10.5), s.FontWeight(s.Regular), s.FontFeatures("tnum"))

	canvas = ui.Box().
		Label("每日趋势画布").
		Style(
			s.Width(s.Fill),
			s.Height(func() s.Length {
				if layoutMode.Get() == 1 {
					return s.Px(120)
				}
				return s.Px(100)
			}),
		).
		OnPointerMove(func(x, y float32) {
			if y < 0 || y > lastH {
				return
			}
			found := -1
			for i, h := range colsHit {
				if x >= h.x0 && x <= h.x1 {
					found = i
					break
				}
			}
			if found != hoveredCol {
				hoveredCol = found
				if found >= 0 {
					hoverSig.Set(colsHit[found].info)
				} else {
					hoverSig.Set("")
				}
				canvas.Repaint()
			}
		}).
		OnHover(func(in bool) {
			if !in && hoveredCol != -1 {
				hoveredCol = -1
				hoverSig.Set("")
				canvas.Repaint()
			}
		}).
		Draw(func(p *ui.Painter, r ui.Rect) {
			lastH = r.H
			colsHit = colsHit[:0]
			sum := sumFn()
			mode := modeSig.Peek()
			sk := stats.SourceAll
			if idx := sourceIdx.Peek(); idx >= 0 && idx < len(stats.AllSourceKeys) {
				sk = stats.AllSourceKeys[idx]
			}
			th := p.Theme()

			const leftPad = float32(42)
			const rightPad = float32(6)
			const topPad = float32(8)
			const bottomPad = float32(18)

			plotX := r.X + leftPad
			plotY := r.Y + topPad
			plotW := max(float32(10), r.W-leftPad-rightPad)
			plotH := max(float32(10), r.H-topPad-bottomPad)
			plotBottom := plotY + plotH

			var maxTok int64 = 1
			dayMap := make(map[string]stats.DayStats, len(sum.Days))
			for _, d := range sum.Days {
				dayMap[d.Day] = d
				if t := d.Total(); t > maxTok {
					maxTok = t
				}
			}

			gridCol := s.RGBA(255, 255, 255, 0.07)
			if !th.Dark {
				gridCol = s.RGBA(0, 0, 0, 0.07)
			}

			for i := 0; i < 4; i++ {
				y := plotY + float32(i)*plotH/3
				p.Line(plotX, y, plotX+plotW, y, 0.7, gridCol)
				val := int64(float64(maxTok) * float64(3-i) / 3.0)
				txt := "—"
				if len(sum.Days) > 0 {
					txt = stats.CompactTokens(val)
				}
				lay := c.ShapeText(txt, labelStyle, 0)
				p.Text(lay, max(r.X, plotX-lay.Width-6), y-lay.Height/2, th.TextMuted)
			}

			if len(sum.Days) == 0 {
				emptyLay := c.ShapeText("暂无数据", labelStyle, 0)
				p.Text(emptyLay, plotX+(plotW-emptyLay.Width)/2, plotY+(plotH-emptyLay.Height)/2, th.TextMuted)
				return
			}

			fromT, err1 := time.Parse("2006-01-02", sum.From)
			toT, err2 := time.Parse("2006-01-02", sum.To)
			if err1 != nil || err2 != nil || toT.Before(fromT) {
				return
			}
			span := int(toT.Sub(fromT).Hours()/24) + 1
			if span < 1 {
				span = 1
			}

			stepW := plotW / float32(span)
			barW := min(float32(24), max(float32(1.5), stepW*0.72))

			hoverBand := s.RGBA(255, 255, 255, 0.06)
			if !th.Dark {
				hoverBand = s.RGBA(0, 0, 0, 0.05)
			}

			formatDayInfo := func(curDay string, ds stats.DayStats) string {
				if ds.Input+ds.CacheRead > 0 {
					return fmt.Sprintf(
						"%s · 总 %s · 缓存 %s (%.1f%%) · 输入 %s · 输出 %s",
						curDay,
						stats.CompactTokens(ds.Total()),
						stats.CompactTokens(ds.CacheRead),
						ds.CacheHitRate(),
						stats.CompactTokens(ds.Input),
						stats.CompactTokens(ds.Output),
					)
				}
				return fmt.Sprintf(
					"%s · 总 %s (Codex 归档 %s)",
					curDay,
					stats.CompactTokens(ds.Total()),
					stats.CompactTokens(ds.TotalOnly),
				)
			}

			if mode == 1 {
				// Smooth monotone cubic curve + area gradient + cache overlay
				type curvePt struct {
					x      float32
					totalY float32
					cacheY float32
					day    string
					ds     stats.DayStats
					hasDay bool
				}
				pts := make([]curvePt, 0, span)
				for i := 0; i < span; i++ {
					curDay := fromT.AddDate(0, 0, i).Format("2006-01-02")
					x0 := plotX + float32(i)*stepW
					cx := x0 + stepW/2
					ds, ok := dayMap[curDay]
					totY := plotBottom
					cacheY := plotBottom
					if ok {
						totY = plotBottom - float32(float64(ds.Total())/float64(maxTok)*float64(plotH))
						cacheY = plotBottom - float32(float64(ds.CacheRead)/float64(maxTok)*float64(plotH))
					}
					pts = append(pts, curvePt{
						x:      cx,
						totalY: totY,
						cacheY: cacheY,
						day:    curDay,
						ds:     ds,
						hasDay: ok,
					})
				}

				accent := sourceColor(sk)
				if sk == stats.SourceAll {
					accent = getAccentPreset(accentIdx.Peek()).Accent
				}

				if len(pts) == 1 {
					p.Line(plotX, pts[0].totalY, plotX+plotW, pts[0].totalY, 1.5, accent.Alpha(0.5))
					p.Fill(ui.Rect{X: pts[0].x - 4, Y: pts[0].totalY - 4, W: 8, H: 8}, accent, 4)
				} else if len(pts) > 1 {
					buildSmooth := func(ys []float32, closedArea bool) *ui.Path {
						path := &ui.Path{}
						n := len(ys)
						slopes := monotoneTangents(ys, stepW)
						path.MoveTo(pts[0].x, ys[0])
						third := stepW / 3
						for i := 0; i < n-1; i++ {
							c1x := pts[i].x + third
							c1y := clampFloat32(ys[i]+slopes[i]*third, plotY, plotBottom)
							c2x := pts[i+1].x - third
							c2y := clampFloat32(ys[i+1]-slopes[i+1]*third, plotY, plotBottom)
							path.CubeTo(c1x, c1y, c2x, c2y, pts[i+1].x, ys[i+1])
						}
						if closedArea {
							path.LineTo(pts[n-1].x, plotBottom)
							path.LineTo(pts[0].x, plotBottom)
							path.Close()
						}
						return path
					}

					totYs := make([]float32, len(pts))
					cacheYs := make([]float32, len(pts))
					for i, pt := range pts {
						totYs[i] = pt.totalY
						cacheYs[i] = pt.cacheY
					}

					areaPath := buildSmooth(totYs, true)
					p.FillPathGradient(areaPath, ui.LinearGradient{
						Angle: 180,
						Oklab: true,
						Stops: []ui.GradientStop{
							{Color: accent.Alpha(0.28), At: 0},
							{Color: accent.Alpha(0.02), At: 1},
						},
					})

					if sum.CacheRead > 0 {
						cacheLine := buildSmooth(cacheYs, false)
						p.StrokePath(cacheLine, 1.25, colorCacheRead.Alpha(0.72))
					}

					totLine := buildSmooth(totYs, false)
					p.StrokePath(totLine, 2.0, accent)
				}

				for i, pt := range pts {
					x0 := plotX + float32(i)*stepW
					info := pt.day + " · 无记录"
					if pt.hasDay {
						info = formatDayInfo(pt.day, pt.ds)
					}
					colsHit = append(colsHit, colHit{
						x0:         x0 - r.X,
						x1:         x0 + stepW - r.X,
						cx:         pt.x,
						cy:         pt.totalY,
						anchorRect: ui.Rect{X: pt.x - 4, Y: pt.totalY - 4, W: 8, H: 8},
						info:       info,
					})
				}

				if hoveredCol >= 0 && hoveredCol < len(colsHit) {
					ch := colsHit[hoveredCol]
					p.Line(ch.cx, plotY, ch.cx, plotBottom, 1, th.Text.Alpha(0.26))
					p.Fill(ui.Rect{X: ch.cx - 4.5, Y: ch.cy - 4.5, W: 9, H: 9}, accent, 4.5)
					p.Fill(ui.Rect{X: ch.cx - 2, Y: ch.cy - 2, W: 4, H: 4}, th.Text, 2)
					drawFloatingTip(p, c, r, ch.anchorRect, ch.info, th)
				}
			} else {
				for i := 0; i < span; i++ {
					curDay := fromT.AddDate(0, 0, i).Format("2006-01-02")
					x0 := plotX + float32(i)*stepW
					bx := x0 + (stepW-barW)/2

					ds, ok := dayMap[curDay]
					if !ok {
						continue
					}

					colIdx := len(colsHit)
					info := formatDayInfo(curDay, ds)

					if colIdx == hoveredCol {
						p.Fill(ui.Rect{X: x0, Y: plotY, W: stepW, H: plotH}, hoverBand, 3)
					}

					type seg struct {
						val int64
						col s.Color
					}
					segs := []seg{
						{ds.Input, colorInput},
						{ds.Output, colorOutput},
						{ds.CacheRead, colorCacheRead},
						{ds.CacheWrite, colorCacheWrite},
						{ds.TotalOnly, colorTotalOnly},
					}

					var accH float32
					for _, sg := range segs {
						if sg.val <= 0 {
							continue
						}
						h := float32(float64(sg.val) / float64(maxTok) * float64(plotH))
						if h < 1.2 {
							h = 1.2
						}
						accH += h
						p.Fill(ui.Rect{
							X: bx,
							Y: plotBottom - accH,
							W: barW,
							H: h,
						}, sg.col, 1.5)
					}

					barTop := plotBottom - accH
					if barTop < plotY {
						barTop = plotY
					}
					colsHit = append(colsHit, colHit{
						x0:         x0 - r.X,
						x1:         x0 + stepW - r.X,
						anchorRect: ui.Rect{X: bx, Y: barTop, W: barW, H: max(float32(4), accH)},
						info:       info,
					})
				}

				if hoveredCol >= 0 && hoveredCol < len(colsHit) {
					ch := colsHit[hoveredCol]
					drawFloatingTip(p, c, r, ch.anchorRect, ch.info, th)
				}
			}

			fromLay := c.ShapeText(sum.From, labelStyle, 0)
			p.Text(fromLay, plotX, plotBottom+4, th.TextMuted)
			if span > 10 {
				midDay := fromT.AddDate(0, 0, span/2).Format("2006-01-02")
				midLay := c.ShapeText(midDay, labelStyle, 0)
				p.Text(midLay, plotX+(plotW-midLay.Width)/2, plotBottom+4, th.TextMuted)
			}
			if sum.To != sum.From {
				toLay := c.ShapeText(sum.To, labelStyle, 0)
				p.Text(toLay, plotX+plotW-toLay.Width, plotBottom+4, th.TextMuted)
			}
		})

	ui.Effect(func() {
		sumFn()
		sourceIdx.Get()
		modeSig.Get()
		layoutMode.Get()
		accentIdx.Get()
		hoveredCol = -1
		canvas.Repaint()
	})
}

func monotoneTangents(ys []float32, dx float32) []float32 {
	n := len(ys)
	m := make([]float32, n)
	if n < 2 || dx <= 0 {
		return m
	}
	d := make([]float32, n-1)
	for i := 0; i < n-1; i++ {
		d[i] = (ys[i+1] - ys[i]) / dx
	}
	m[0] = d[0]
	m[n-1] = d[n-2]
	for i := 1; i < n-1; i++ {
		if d[i-1]*d[i] <= 0 {
			m[i] = 0
			continue
		}
		avg := (d[i-1] + d[i]) / 2
		limit := float32(3) * float32(math.Min(math.Abs(float64(d[i-1])), math.Abs(float64(d[i]))))
		if float32(math.Abs(float64(avg))) > limit {
			if avg < 0 {
				m[i] = -limit
			} else {
				m[i] = limit
			}
		} else {
			m[i] = avg
		}
	}
	return m
}

func clampFloat32(v, lo, hi float32) float32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
