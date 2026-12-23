package main

import (
	"fmt"
	"math"
	"time"

	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func compositionBar(sumGet, sumPeek func() stats.RangeSummary) {
	var bar ui.Element
	bar = ui.Box().
		Style(s.Width(s.Fill), s.Height(5)).
		Draw(func(p *ui.Painter, r ui.Rect) {
			th := p.Theme()
			sum := sumPeek()
			track := s.RGBA(255, 255, 255, 0.08)
			if !th.Dark {
				track = s.RGBA(15, 23, 42, 0.065)
			}
			p.Fill(r, track, 2.5)

			total := sum.Total
			if total <= 0 {
				return
			}

			type part struct {
				val int64
				col s.Color
			}
			raw := [4]part{
				{sum.CacheRead, colorCacheRead},
				{sum.Input, colorInput},
				{sum.Output, colorOutput},
				{sum.TotalOnly, colorTotalOnly},
			}
			var parts [4]part
			n := 0
			for _, pt := range raw {
				if pt.val > 0 {
					parts[n] = pt
					n++
				}
			}
			if n == 0 {
				return
			}

			const gap = float32(1.5)
			availW := max(float32(4), r.W-gap*float32(n-1))
			x := r.X
			for i := 0; i < n; i++ {
				pt := parts[i]
				w := availW * float32(float64(pt.val)/float64(total))
				if i == n-1 {
					w = (r.X + r.W) - x
				}
				if w < 2 {
					w = 2
				}
				if x+w > r.X+r.W {
					w = (r.X + r.W) - x
				}
				if w > 0 {
					p.Fill(ui.Rect{X: x, Y: r.Y, W: w, H: r.H}, pt.col, 2.5)
				}
				x += w + gap
			}
		})

	ui.Effect(func() {
		sumGet()
		bar.Repaint()
	})
}

func shapeFloatingTipText(c *ui.Context, text string, tipStyle s.Attr, maxTextW float32) (*ui.TextLayout, bool) {
	lay := c.ShapeText(text, tipStyle, 0)
	if lay.Width <= maxTextW || maxTextW <= 0 {
		return lay, false
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	best := c.ShapeText("…", tipStyle, 0)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		cand := c.ShapeText(string(runes[:mid])+"…", tipStyle, 0)
		if cand.Width <= maxTextW {
			best = cand
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return best, true
}

func drawFloatingTip(p *ui.Painter, c *ui.Context, bounds, anchor ui.Rect, text string, th *ui.Theme) {
	if text == "" {
		return
	}
	tipStyle := s.Of(s.FontSize(11), s.FontWeight(s.Medium), s.FontFeatures("tnum"))
	const padX = float32(8)
	const padY = float32(4.5)
	const marginX = float32(2)
	maxBoxW := max(float32(24), bounds.W-marginX*2)
	maxTextW := max(float32(8), maxBoxW-padX*2)
	lay, _ := shapeFloatingTipText(c, text, tipStyle, maxTextW)
	w := min(maxBoxW, lay.Width+padX*2)
	h := lay.Height + padY*2

	tipX := anchor.X + anchor.W/2 - w/2
	if tipX+w > bounds.X+bounds.W-marginX {
		tipX = bounds.X + bounds.W - w - marginX
	}
	if tipX < bounds.X+marginX {
		tipX = bounds.X + marginX
	}

	tipY := anchor.Y - h - 6
	if tipY < bounds.Y {
		tipY = anchor.Y + anchor.H + 6
	}
	if tipY+h > bounds.Y+bounds.H-1 {
		tipY = max(bounds.Y+1, bounds.Y+bounds.H-h-1)
	}

	bg := s.RGBA(24, 25, 31, 0.94)
	border := s.RGBA(255, 255, 255, 0.16)
	if !th.Dark {
		bg = s.RGBA(255, 255, 255, 0.96)
		border = s.RGBA(15, 23, 42, 0.12)
	}
	rect := ui.Rect{X: tipX, Y: tipY, W: w, H: h}
	p.Fill(rect, bg, 7)
	p.Border(rect, border, 1, 7)
	p.Text(lay, tipX+padX, tipY+padY, th.Text)
}

type chartTextLabel struct {
	dx, dy float32
	lay    *ui.TextLayout
}

type heatCell struct {
	hitRect  ui.Rect // relative to canvas box (for OnPointerMove)
	relRect  ui.Rect // relative to canvas box (offset by r.X, r.Y on Draw)
	cornerR  float32
	fill     s.Color
	calendar bool
	dayStr   string
	hasDay   bool
	dayStats stats.DayStats
	wday     int
	hour     int
	hourData stats.HeatCell
}

type heatCacheKey struct {
	snap      *stats.Snapshot
	srcIdx    int
	rangeIdx  int
	metric    int
	mode      int
	accentIdx int
	dark      bool
	w, h      float32
}

var heatWdayNames = [7]string{"一", "二", "三", "四", "五", "六", "日"}

func formatHeatCellTip(hc heatCell) string {
	if hc.calendar {
		if !hc.hasDay {
			return hc.dayStr + " · 无记录"
		}
		if hc.dayStats.Input+hc.dayStats.CacheRead > 0 {
			return fmt.Sprintf(
				"%s · %s · 命中率 %.1f%% · %s 次",
				hc.dayStr,
				stats.CompactTokens(hc.dayStats.Total()),
				hc.dayStats.CacheHitRate(),
				stats.FormatNumber(int64(hc.dayStats.Responses)),
			)
		}
		return fmt.Sprintf(
			"%s · %s · %s 次",
			hc.dayStr,
			stats.CompactTokens(hc.dayStats.Total()),
			stats.FormatNumber(int64(hc.dayStats.Responses)),
		)
	}
	return fmt.Sprintf(
		"周%s %02d:00–%02d:59 · %s · %s 次",
		heatWdayNames[hc.wday],
		hc.hour,
		hc.hour,
		stats.CompactTokens(hc.hourData.Tokens),
		stats.FormatNumber(int64(hc.hourData.Responses)),
	)
}

func heatmapChart(
	c *ui.Context,
	snapSig *ui.Signal[*stats.Snapshot],
	srcSnapGet, srcSnapPeek func() stats.SourceSnapshot,
	sumGet, sumPeek func() stats.RangeSummary,
	sourceIdx *ui.Signal[int],
	rangeIdx *ui.Signal[int],
	metricSig *ui.Signal[int],
	modeSig *ui.Signal[int],
	layoutMode *ui.Signal[int],
	accentIdx *ui.Signal[int],
	hoverSig *ui.Signal[string],
) {
	hoveredIdx := -1
	hoveredTip := ""
	var canvas ui.Element

	var (
		cacheValid bool
		cacheKey   heatCacheKey
		cells      []heatCell
		labels     []chartTextLabel
	)

	labelStyle := s.Of(s.FontSize(10.5), s.FontWeight(s.Regular))

	rebuildHeatCache := func(key heatCacheKey) {
		cells = cells[:0]
		labels = labels[:0]
		srcSnap := srcSnapPeek()
		sum := sumPeek()
		sk := stats.SourceAll
		if key.srcIdx >= 0 && key.srcIdx < len(stats.AllSourceKeys) {
			sk = stats.AllSourceKeys[key.srcIdx]
		}

		if key.mode == 0 {
			const rows = 7
			const leftPad = float32(18)
			const topPad = float32(15)
			gap := float32(3)
			if key.w < 380 {
				gap = 2.5
			}

			gridW := max(float32(10), key.w-leftPad)
			gridH := max(float32(10), key.h-topPad)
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
			originX := leftPad + max(float32(0), (gridW-totalGridW)/2)
			originY := topPad
			cornerR := min(float32(2.6), cell*0.24)

			wdayLabels := [7]string{"一", "", "三", "", "五", "", ""}
			for row := 0; row < rows; row++ {
				if wdayLabels[row] == "" {
					continue
				}
				lay := c.ShapeText(wdayLabels[row], labelStyle, 0)
				cy := originY + float32(row)*step + (cell-lay.Height)/2
				labels = append(labels, chartTextLabel{dx: 0, dy: cy, lay: lay})
			}

			endDate := time.Now()
			if srcSnap.LastDate != "" {
				if parsed, err := time.Parse("2006-01-02", srcSnap.LastDate); err == nil && parsed.After(endDate) {
					endDate = parsed
				}
			}

			endWday := (int(endDate.Weekday()) + 6) % 7
			startDate := endDate.AddDate(0, 0, -(cols-1)*7-endWday)

			var maxVal float64 = 1
			for _, ds := range srcSnap.AllDays {
				v := float64(ds.Total())
				if key.metric == 1 {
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
					if colX-lastLabelX >= 28 && key.w-colX >= 22 {
						mLay := c.ShapeText(fmt.Sprintf("%d月", int(lastMonth)), labelStyle, 0)
						labels = append(labels, chartTextLabel{dx: colX, dy: 0, lay: mLay})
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
						if key.metric == 0 {
							val = float64(ds.Total())
						} else {
							val = float64(ds.Responses)
						}
					}

					rel := ui.Rect{
						X: colX,
						Y: originY + float32(row)*step,
						W: cell,
						H: cell,
					}
					pad := gap / 2
					cells = append(cells, heatCell{
						hitRect: ui.Rect{
							X: rel.X - pad,
							Y: rel.Y - pad,
							W: rel.W + gap,
							H: rel.H + gap,
						},
						relRect:  rel,
						cornerR:  cornerR,
						fill:     heatmapColor(val, maxVal, key.dark, sk, key.accentIdx),
						calendar: true,
						dayStr:   dayStr,
						hasDay:   hasDay,
						dayStats: ds,
					})
				}
			}
		} else {
			const cols = 24
			const rows = 7
			const leftPad = float32(22)
			const topPad = float32(17)
			const gap = float32(2.5)

			gridW := max(float32(24), key.w-leftPad)
			gridH := max(float32(14), key.h-topPad)
			cellW := (gridW - float32(cols-1)*gap) / float32(cols)
			cellH := (gridH - float32(rows-1)*gap) / float32(rows)
			originX := leftPad
			originY := topPad

			for h := 0; h < cols; h += 3 {
				hLay := c.ShapeText(fmt.Sprintf("%02d", h), labelStyle, 0)
				hx := originX + float32(h)*(cellW+gap) + (cellW-hLay.Width)/2
				labels = append(labels, chartTextLabel{dx: hx, dy: 0, lay: hLay})
			}

			var maxVal float64 = 1
			for w := 0; w < rows; w++ {
				for h := 0; h < cols; h++ {
					cell := sum.WeekdayHour[w][h]
					v := float64(cell.Tokens)
					if key.metric == 1 {
						v = float64(cell.Responses)
					}
					if v > maxVal {
						maxVal = v
					}
				}
			}

			for w := 0; w < rows; w++ {
				wLay := c.ShapeText("周"+heatWdayNames[w], labelStyle, 0)
				wy := originY + float32(w)*(cellH+gap) + (cellH-wLay.Height)/2
				labels = append(labels, chartTextLabel{dx: 0, dy: wy, lay: wLay})

				for h := 0; h < cols; h++ {
					cellData := sum.WeekdayHour[w][h]
					v := float64(cellData.Tokens)
					if key.metric == 1 {
						v = float64(cellData.Responses)
					}
					rel := ui.Rect{
						X: originX + float32(h)*(cellW+gap),
						Y: originY + float32(w)*(cellH+gap),
						W: cellW,
						H: cellH,
					}
					pad := gap / 2
					cells = append(cells, heatCell{
						hitRect: ui.Rect{
							X: rel.X - pad,
							Y: rel.Y - pad,
							W: rel.W + gap,
							H: rel.H + gap,
						},
						relRect:  rel,
						cornerR:  2.5,
						fill:     heatmapColor(v, maxVal, key.dark, sk, key.accentIdx),
						calendar: false,
						wday:     w,
						hour:     h,
						hourData: cellData,
					})
				}
			}
		}
		cacheKey = key
		cacheValid = true
	}

	canvas = ui.Box().
		Label("活跃热力画布").
		Style(
			s.Width(s.Fill),
			s.Height(func() s.Length {
				if layoutMode.Get() == 1 {
					return s.Px(128)
				}
				return s.Px(106)
			}),
		).
		OnPointerMove(func(x, y float32) {
			found := -1
			for i, h := range cells {
				if x >= h.hitRect.X && x <= h.hitRect.X+h.hitRect.W && y >= h.hitRect.Y && y <= h.hitRect.Y+h.hitRect.H {
					found = i
					break
				}
			}
			if found != hoveredIdx {
				hoveredIdx = found
				if found >= 0 {
					hoveredTip = formatHeatCellTip(cells[found])
				} else {
					hoveredTip = ""
				}
				hoverSig.Set(hoveredTip)
				canvas.Repaint()
			}
		}).
		OnHover(func(in bool) {
			if !in && hoveredIdx != -1 {
				hoveredIdx = -1
				hoveredTip = ""
				hoverSig.Set("")
				canvas.Repaint()
			}
		}).
		Draw(func(p *ui.Painter, r ui.Rect) {
			th := p.Theme()
			key := heatCacheKey{
				snap:      snapSig.Peek(),
				srcIdx:    sourceIdx.Peek(),
				rangeIdx:  rangeIdx.Peek(),
				metric:    metricSig.Peek(),
				mode:      modeSig.Peek(),
				accentIdx: accentIdx.Peek(),
				dark:      th.Dark,
				w:         r.W,
				h:         r.H,
			}
			if !cacheValid || cacheKey != key {
				rebuildHeatCache(key)
				if hoveredIdx >= len(cells) {
					hoveredIdx = -1
					hoveredTip = ""
				}
			}

			for _, lb := range labels {
				p.Text(lb.lay, r.X+lb.dx, r.Y+lb.dy, th.TextMuted)
			}
			for _, cell := range cells {
				p.Fill(ui.Rect{
					X: r.X + cell.relRect.X,
					Y: r.Y + cell.relRect.Y,
					W: cell.relRect.W,
					H: cell.relRect.H,
				}, cell.fill, cell.cornerR)
			}

			if hoveredIdx >= 0 && hoveredIdx < len(cells) {
				hh := cells[hoveredIdx]
				drawRect := ui.Rect{
					X: r.X + hh.relRect.X,
					Y: r.Y + hh.relRect.Y,
					W: hh.relRect.W,
					H: hh.relRect.H,
				}
				p.Border(drawRect, th.Text.Alpha(0.92), 1.5, hh.cornerR)
				drawFloatingTip(p, c, r, drawRect, hoveredTip, th)
			}
		})

	ui.Effect(func() {
		srcSnapGet()
		sumGet()
		sourceIdx.Get()
		rangeIdx.Get()
		metricSig.Get()
		modeSig.Get()
		layoutMode.Get()
		accentIdx.Get()
		cacheValid = false
		hoveredIdx = -1
		hoveredTip = ""
		canvas.Repaint()
	})
}

type dailyBarSeg struct {
	relRect ui.Rect // relative to canvas box (offset by r.X, r.Y on Draw)
	col     s.Color
}

type dailyCurveSeg struct {
	c1x, c1y, c2x, c2y, x, y float32 // relative to canvas box
}

type dailyColHit struct {
	x0, x1     float32 // relative to canvas X (for OnPointerMove)
	bandRect   ui.Rect // relative to canvas box
	cx, cy     float32 // relative to canvas box (curve crosshair)
	anchorRect ui.Rect // relative to canvas box (tooltip anchor)
	day        string
	hasDay     bool
	ds         stats.DayStats
}

type dailyCacheKey struct {
	snap      *stats.Snapshot
	srcIdx    int
	rangeIdx  int
	mode      int
	accentIdx int
	dark      bool
	w, h      float32
}

func formatDayInfo(curDay string, hasDay bool, ds stats.DayStats) string {
	if !hasDay {
		return curDay + " · 无记录"
	}
	if ds.Input+ds.CacheRead > 0 {
		return fmt.Sprintf(
			"%s · %s · 缓 %.1f%% · 入 %s · 出 %s",
			curDay,
			stats.CompactTokens(ds.Total()),
			ds.CacheHitRate(),
			stats.CompactTokens(ds.Input),
			stats.CompactTokens(ds.Output),
		)
	}
	return fmt.Sprintf(
		"%s · %s (归档 %s)",
		curDay,
		stats.CompactTokens(ds.Total()),
		stats.CompactTokens(ds.TotalOnly),
	)
}

func dailyStackedChart(
	c *ui.Context,
	snapSig *ui.Signal[*stats.Snapshot],
	sumGet, sumPeek func() stats.RangeSummary,
	sourceIdx *ui.Signal[int],
	rangeIdx *ui.Signal[int],
	modeSig *ui.Signal[int],
	layoutMode *ui.Signal[int],
	accentIdx *ui.Signal[int],
	hoverSig *ui.Signal[string],
) {
	hoveredCol := -1
	hoveredTip := ""
	lastH := float32(134)
	var canvas ui.Element

	var (
		cacheValid   bool
		cacheKey     dailyCacheKey
		plotX        float32 // relative to canvas box
		plotY        float32
		plotW        float32
		plotH        float32
		plotBottom   float32
		hasData      bool
		accent       s.Color
		axisLabels   []chartTextLabel // relative to canvas box
		emptyLabel   chartTextLabel
		singlePt     bool
		singlePtX    float32
		singlePtY    float32
		totStartX    float32
		totStartY    float32
		totLastX     float32
		totSegs      []dailyCurveSeg
		cacheStartX  float32
		cacheStartY  float32
		cacheSegs    []dailyCurveSeg
		hasCacheLine bool
		pathOriginOK bool
		pathOriginX  float32
		pathOriginY  float32
		areaPath     ui.Path
		cacheLine    ui.Path
		totLine      ui.Path
		barSegs      []dailyBarSeg
		colsHit      []dailyColHit
	)

	labelStyle := s.Of(s.FontSize(10.5), s.FontWeight(s.Regular), s.FontFeatures("tnum"))

	rebuildDailyCache := func(key dailyCacheKey) {
		axisLabels = axisLabels[:0]
		barSegs = barSegs[:0]
		colsHit = colsHit[:0]
		totSegs = totSegs[:0]
		cacheSegs = cacheSegs[:0]
		hasCacheLine = false
		pathOriginOK = false
		singlePt = false
		hasData = false

		sum := sumPeek()
		sk := stats.SourceAll
		if key.srcIdx >= 0 && key.srcIdx < len(stats.AllSourceKeys) {
			sk = stats.AllSourceKeys[key.srcIdx]
		}
		accent = sourceColor(sk)
		if sk == stats.SourceAll {
			accent = getAccentPreset(key.accentIdx).Accent
		}

		const leftPad = float32(42)
		const rightPad = float32(6)
		const topPad = float32(8)
		const bottomPad = float32(18)

		plotX = leftPad
		plotY = topPad
		plotW = max(float32(10), key.w-leftPad-rightPad)
		plotH = max(float32(10), key.h-topPad-bottomPad)
		plotBottom = plotY + plotH

		var maxTok int64 = 1
		dayMap := make(map[string]stats.DayStats, len(sum.Days))
		for _, d := range sum.Days {
			dayMap[d.Day] = d
			if t := d.Total(); t > maxTok {
				maxTok = t
			}
		}

		for i := 0; i < 4; i++ {
			y := plotY + float32(i)*plotH/3
			val := int64(float64(maxTok) * float64(3-i) / 3.0)
			txt := "—"
			if len(sum.Days) > 0 {
				txt = stats.CompactTokens(val)
			}
			lay := c.ShapeText(txt, labelStyle, 0)
			axisLabels = append(axisLabels, chartTextLabel{
				dx:  max(float32(0), plotX-lay.Width-6),
				dy:  y - lay.Height/2,
				lay: lay,
			})
		}

		if len(sum.Days) == 0 {
			emptyLay := c.ShapeText("暂无数据", labelStyle, 0)
			emptyLabel = chartTextLabel{
				dx:  plotX + (plotW-emptyLay.Width)/2,
				dy:  plotY + (plotH-emptyLay.Height)/2,
				lay: emptyLay,
			}
			cacheKey = key
			cacheValid = true
			return
		}

		fromT, err1 := time.Parse("2006-01-02", sum.From)
		toT, err2 := time.Parse("2006-01-02", sum.To)
		if err1 != nil || err2 != nil || toT.Before(fromT) {
			cacheKey = key
			cacheValid = true
			return
		}
		hasData = true

		span := int(toT.Sub(fromT).Hours()/24) + 1
		if span < 1 {
			span = 1
		}
		stepW := plotW / float32(span)
		barW := min(float32(24), max(float32(1.5), stepW*0.72))

		if key.mode == 1 {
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

			if len(pts) == 1 {
				singlePt = true
				singlePtX = pts[0].x
				singlePtY = pts[0].totalY
			} else if len(pts) > 1 {
				buildSegs := func(ys []float32, dst []dailyCurveSeg) []dailyCurveSeg {
					n := len(ys)
					slopes := monotoneTangents(ys, stepW)
					third := stepW / 3
					for i := 0; i < n-1; i++ {
						dst = append(dst, dailyCurveSeg{
							c1x: pts[i].x + third,
							c1y: clampFloat32(ys[i]+slopes[i]*third, plotY, plotBottom),
							c2x: pts[i+1].x - third,
							c2y: clampFloat32(ys[i+1]-slopes[i+1]*third, plotY, plotBottom),
							x:   pts[i+1].x,
							y:   ys[i+1],
						})
					}
					return dst
				}

				totYs := make([]float32, len(pts))
				cacheYs := make([]float32, len(pts))
				for i, pt := range pts {
					totYs[i] = pt.totalY
					cacheYs[i] = pt.cacheY
				}

				totStartX, totStartY = pts[0].x, totYs[0]
				totLastX = pts[len(pts)-1].x
				totSegs = buildSegs(totYs, totSegs)
				if sum.CacheRead > 0 {
					hasCacheLine = true
					cacheStartX, cacheStartY = pts[0].x, cacheYs[0]
					cacheSegs = buildSegs(cacheYs, cacheSegs)
				}
			}

			for i, pt := range pts {
				x0 := plotX + float32(i)*stepW
				colsHit = append(colsHit, dailyColHit{
					x0:         x0,
					x1:         x0 + stepW,
					cx:         pt.x,
					cy:         pt.totalY,
					anchorRect: ui.Rect{X: pt.x - 4, Y: pt.totalY - 4, W: 8, H: 8},
					day:        pt.day,
					hasDay:     pt.hasDay,
					ds:         pt.ds,
				})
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

				segs := [5]struct {
					val int64
					col s.Color
				}{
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
					barSegs = append(barSegs, dailyBarSeg{
						relRect: ui.Rect{
							X: bx,
							Y: plotBottom - accH,
							W: barW,
							H: h,
						},
						col: sg.col,
					})
				}

				barTop := plotBottom - accH
				if barTop < plotY {
					barTop = plotY
				}
				colsHit = append(colsHit, dailyColHit{
					x0:         x0,
					x1:         x0 + stepW,
					bandRect:   ui.Rect{X: x0, Y: plotY, W: stepW, H: plotH},
					anchorRect: ui.Rect{X: bx, Y: barTop, W: barW, H: max(float32(4), accH)},
					day:        curDay,
					hasDay:     true,
					ds:         ds,
				})
			}
		}

		fromLay := c.ShapeText(sum.From, labelStyle, 0)
		axisLabels = append(axisLabels, chartTextLabel{dx: plotX, dy: plotBottom + 4, lay: fromLay})
		if span > 10 {
			midDay := fromT.AddDate(0, 0, span/2).Format("2006-01-02")
			midLay := c.ShapeText(midDay, labelStyle, 0)
			axisLabels = append(axisLabels, chartTextLabel{dx: plotX + (plotW-midLay.Width)/2, dy: plotBottom + 4, lay: midLay})
		}
		if sum.To != sum.From {
			toLay := c.ShapeText(sum.To, labelStyle, 0)
			axisLabels = append(axisLabels, chartTextLabel{dx: plotX + plotW - toLay.Width, dy: plotBottom + 4, lay: toLay})
		}

		cacheKey = key
		cacheValid = true
	}

	syncCurvePaths := func(ox, oy float32) {
		if pathOriginOK && pathOriginX == ox && pathOriginY == oy {
			return
		}
		areaPath.Reset()
		totLine.Reset()
		cacheLine.Reset()
		if len(totSegs) > 0 {
			areaPath.MoveTo(ox+totStartX, oy+totStartY)
			totLine.MoveTo(ox+totStartX, oy+totStartY)
			for _, sg := range totSegs {
				areaPath.CubeTo(ox+sg.c1x, oy+sg.c1y, ox+sg.c2x, oy+sg.c2y, ox+sg.x, oy+sg.y)
				totLine.CubeTo(ox+sg.c1x, oy+sg.c1y, ox+sg.c2x, oy+sg.c2y, ox+sg.x, oy+sg.y)
			}
			areaPath.LineTo(ox+totLastX, oy+plotBottom)
			areaPath.LineTo(ox+totStartX, oy+plotBottom)
			areaPath.Close()
		}
		if hasCacheLine && len(cacheSegs) > 0 {
			cacheLine.MoveTo(ox+cacheStartX, oy+cacheStartY)
			for _, sg := range cacheSegs {
				cacheLine.CubeTo(ox+sg.c1x, oy+sg.c1y, ox+sg.c2x, oy+sg.c2y, ox+sg.x, oy+sg.y)
			}
		}
		pathOriginX, pathOriginY = ox, oy
		pathOriginOK = true
	}

	canvas = ui.Box().
		Label("每日趋势画布").
		Style(
			s.Width(s.Fill),
			s.Height(func() s.Length {
				if layoutMode.Get() == 1 {
					return s.Px(128)
				}
				return s.Px(106)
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
					ch := colsHit[found]
					hoveredTip = formatDayInfo(ch.day, ch.hasDay, ch.ds)
				} else {
					hoveredTip = ""
				}
				hoverSig.Set(hoveredTip)
				canvas.Repaint()
			}
		}).
		OnHover(func(in bool) {
			if !in && hoveredCol != -1 {
				hoveredCol = -1
				hoveredTip = ""
				hoverSig.Set("")
				canvas.Repaint()
			}
		}).
		Draw(func(p *ui.Painter, r ui.Rect) {
			lastH = r.H
			th := p.Theme()
			key := dailyCacheKey{
				snap:      snapSig.Peek(),
				srcIdx:    sourceIdx.Peek(),
				rangeIdx:  rangeIdx.Peek(),
				mode:      modeSig.Peek(),
				accentIdx: accentIdx.Peek(),
				dark:      th.Dark,
				w:         r.W,
				h:         r.H,
			}
			if !cacheValid || cacheKey != key {
				rebuildDailyCache(key)
				if hoveredCol >= len(colsHit) {
					hoveredCol = -1
					hoveredTip = ""
				}
			}

			gridCol := s.RGBA(255, 255, 255, 0.07)
			if !th.Dark {
				gridCol = s.RGBA(15, 23, 42, 0.07)
			}
			px0, py0, pBot := r.X+plotX, r.Y+plotY, r.Y+plotBottom
			for i := 0; i < 4; i++ {
				y := py0 + float32(i)*plotH/3
				p.Line(px0, y, px0+plotW, y, 0.7, gridCol)
			}
			for _, lb := range axisLabels {
				p.Text(lb.lay, r.X+lb.dx, r.Y+lb.dy, th.TextMuted)
			}
			if !hasData {
				p.Text(emptyLabel.lay, r.X+emptyLabel.dx, r.Y+emptyLabel.dy, th.TextMuted)
				return
			}

			offsetRect := func(rel ui.Rect) ui.Rect {
				return ui.Rect{X: r.X + rel.X, Y: r.Y + rel.Y, W: rel.W, H: rel.H}
			}

			if key.mode == 1 {
				if singlePt {
					p.Line(px0, r.Y+singlePtY, px0+plotW, r.Y+singlePtY, 1.5, accent.Alpha(0.5))
					p.Fill(ui.Rect{X: r.X + singlePtX - 4, Y: r.Y + singlePtY - 4, W: 8, H: 8}, accent, 4)
				} else if len(totSegs) > 0 {
					syncCurvePaths(r.X, r.Y)
					p.FillPathGradient(&areaPath, ui.LinearGradient{
						Angle: 180,
						Oklab: true,
						Stops: []ui.GradientStop{
							{Color: accent.Alpha(0.24), At: 0},
							{Color: accent.Alpha(0.015), At: 1},
						},
					})
					if hasCacheLine {
						p.StrokePath(&cacheLine, 1.25, colorCacheRead.Alpha(0.72))
					}
					p.StrokePath(&totLine, 2.0, accent)
				}

				if hoveredCol >= 0 && hoveredCol < len(colsHit) {
					ch := colsHit[hoveredCol]
					cx, cy := r.X+ch.cx, r.Y+ch.cy
					p.Line(cx, py0, cx, pBot, 1, th.Text.Alpha(0.26))
					p.Fill(ui.Rect{X: cx - 4.5, Y: cy - 4.5, W: 9, H: 9}, accent, 4.5)
					p.Fill(ui.Rect{X: cx - 2, Y: cy - 2, W: 4, H: 4}, th.Text, 2)
					drawFloatingTip(p, c, r, offsetRect(ch.anchorRect), hoveredTip, th)
				}
			} else {
				if hoveredCol >= 0 && hoveredCol < len(colsHit) {
					hoverBand := s.RGBA(255, 255, 255, 0.06)
					if !th.Dark {
						hoverBand = s.RGBA(15, 23, 42, 0.05)
					}
					p.Fill(offsetRect(colsHit[hoveredCol].bandRect), hoverBand, 3)
				}
				for _, seg := range barSegs {
					p.Fill(offsetRect(seg.relRect), seg.col, 1.5)
				}
				if hoveredCol >= 0 && hoveredCol < len(colsHit) {
					ch := colsHit[hoveredCol]
					drawFloatingTip(p, c, r, offsetRect(ch.anchorRect), hoveredTip, th)
				}
			}
		})

	ui.Effect(func() {
		sumGet()
		sourceIdx.Get()
		rangeIdx.Get()
		modeSig.Get()
		layoutMode.Get()
		accentIdx.Get()
		cacheValid = false
		hoveredCol = -1
		hoveredTip = ""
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
