package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	searchHitLimit    = 120
	searchTypingDelay = 28 * time.Millisecond
)

type indexedTurn struct {
	Index int
	Role  string
	Text  string
}

type searchReqKey struct {
	snap   *stats.Snapshot
	rev    int
	source stats.SourceKey
	query  string
	mode   stats.SearchSortMode
}

type selectedSessState struct {
	sess stats.SessionInfo
	ok   bool
}

func selectedSessStateEqual(x, y selectedSessState) bool {
	if x.ok != y.ok {
		return false
	}
	if !x.ok {
		return true
	}
	return x.sess.ConvKey == y.sess.ConvKey &&
		x.sess.SessionID == y.sess.SessionID &&
		x.sess.CWD == y.sess.CWD &&
		x.sess.Model == y.sess.Model &&
		x.sess.Title == y.sess.Title &&
		x.sess.TotalTokens == y.sess.TotalTokens &&
		x.sess.Responses == y.sess.Responses &&
		x.sess.LastTS == y.sess.LastTS
}

func searchHitsEqual(x, y []stats.SearchHit) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		a, b := x[i], y[i]
		if a.Session.ConvKey != b.Session.ConvKey ||
			a.Session.TotalTokens != b.Session.TotalTokens ||
			a.Session.Responses != b.Session.Responses ||
			a.Session.LastTS != b.Session.LastTS ||
			a.Session.Title != b.Session.Title ||
			a.Session.CWD != b.Session.CWD ||
			a.Session.Model != b.Session.Model ||
			a.MatchField != b.MatchField ||
			a.MatchSnippet != b.MatchSnippet {
			return false
		}
	}
	return true
}

func (a *app) openSearch() {
	setFn := func() {
		a.searchOpen.Set(true)
	}
	a.mu.Lock()
	hasCtx := a.ctx != nil
	a.mu.Unlock()
	if hasCtx {
		a.postUI(setFn)
	} else {
		setFn()
	}
}

func (a *app) closeSearch() {
	a.previewOpen.Set(false)
	a.previewLoading.Set(false)
	a.previewTurns.Set(nil)
	a.searchOpen.Set(false)
}

func (a *app) toggleSearch() {
	if a.searchOpen.Peek() {
		a.closeSearch()
	} else {
		a.searchOpen.Set(true)
	}
}

func activeSessionFromHits(hits []stats.SearchHit, key string) (stats.SessionInfo, bool) {
	if len(hits) == 0 {
		return stats.SessionInfo{}, false
	}
	if key != "" {
		for i := range hits {
			if hits[i].Session.ConvKey == key {
				return hits[i].Session, true
			}
		}
	}
	return hits[0].Session, true
}

func (a *app) stepSelectedHit(hits []stats.SearchHit, delta int) {
	if len(hits) == 0 {
		return
	}
	cur := a.selectedSessKey.Peek()
	idx := 0
	found := false
	for i := range hits {
		if hits[i].Session.ConvKey == cur {
			idx = i
			found = true
			break
		}
	}
	if !found {
		a.selectedSessKey.Set(hits[0].Session.ConvKey)
		return
	}
	next := idx + delta
	if next < 0 {
		next = 0
	} else if next >= len(hits) {
		next = len(hits) - 1
	}
	a.selectedSessKey.Set(hits[next].Session.ConvKey)
}

func (a *app) copySelectedResumeCmd(c *ui.Context, hits []stats.SearchHit) {
	sess, ok := activeSessionFromHits(hits, a.selectedSessKey.Peek())
	if !ok {
		return
	}
	cmd := sess.ResumeCommand()
	if cmd == "" {
		return
	}
	if a.copyText != nil {
		a.copyText(cmd)
	}
	if c != nil {
		c.Toast("已复制命令")
	}
}

func (a *app) copySelectedID(c *ui.Context, hits []stats.SearchHit) {
	sess, ok := activeSessionFromHits(hits, a.selectedSessKey.Peek())
	if !ok || sess.SessionID == "" {
		return
	}
	if a.copyText != nil {
		a.copyText(sess.SessionID)
	}
	if c != nil {
		c.Toast("已复制 ID")
	}
}

func (a *app) openSelectedCWD(c *ui.Context, hits []stats.SearchHit) {
	sess, ok := activeSessionFromHits(hits, a.selectedSessKey.Peek())
	if !ok || strings.TrimSpace(sess.CWD) == "" {
		return
	}
	if a.openDir != nil {
		a.openDir(sess.CWD)
	}
	if c != nil {
		c.Toast("已打开目录")
	}
}

func (a *app) toggleSelectedPreview(hits []stats.SearchHit) {
	sess, ok := activeSessionFromHits(hits, a.selectedSessKey.Peek())
	if !ok {
		return
	}
	if a.previewOpen.Peek() && a.previewConvKey.Peek() == sess.ConvKey {
		a.previewOpen.Set(false)
		return
	}
	a.previewConvKey.Set(sess.ConvKey)
	a.previewTurns.Set(nil)
	a.previewLoading.Set(true)
	a.previewOpen.Set(true)

	targetKey := sess.ConvKey
	go func() {
		turns, _ := stats.LoadSessionPreview(sess, 8)
		indexed := make([]indexedTurn, 0, len(turns))
		for i, t := range turns {
			indexed = append(indexed, indexedTurn{
				Index: i,
				Role:  t.Role,
				Text:  t.Text,
			})
		}
		a.postUI(func() {
			if a.previewConvKey.Peek() != targetKey {
				return
			}
			a.previewTurns.Set(indexed)
			a.previewLoading.Set(false)
		})
	}()
}

func fallbackSearchResult(snap *stats.Snapshot, sk stats.SourceKey, q string, mode stats.SearchSortMode, limit int) stats.SearchResult {
	if snap == nil {
		return stats.SearchResult{}
	}
	if limit <= 0 {
		limit = searchHitLimit
	}
	// Fast O(limit) path for default browse: snap.Sessions is already sorted by LastTS DESC.
	if strings.TrimSpace(q) == "" && mode != stats.SortTokens {
		hits := make([]stats.SearchHit, 0, min(len(snap.Sessions), limit))
		matched := 0
		for _, sess := range snap.Sessions {
			if sk != "" && sk != stats.SourceAll && sess.Source != sk {
				continue
			}
			matched++
			if len(hits) < limit {
				hits = append(hits, stats.SearchHit{Session: sess})
			}
		}
		return stats.SearchResult{
			Hits:         hits,
			TotalMatched: matched,
			TotalDocs:    len(snap.Sessions),
		}
	}

	list := stats.SearchSessions(snap.Sessions, sk, q, mode == stats.SortTokens)
	hits := make([]stats.SearchHit, 0, min(len(list), limit))
	for i, sess := range list {
		if i >= limit {
			break
		}
		hits = append(hits, stats.SearchHit{Session: sess})
	}
	return stats.SearchResult{
		Hits:         hits,
		TotalMatched: len(list),
		TotalDocs:    len(snap.Sessions),
	}
}

func (a *app) searchPanelView(
	c *ui.Context,
	isComfy func() bool,
	glassActive func() bool,
	plateStyle, mutedText, numAttr s.Attr,
	searchInputRef *ui.Element,
) {
	initSnap := a.snapSig.Peek()
	initSource := a.currentSourceKeyPeek()
	initQuery := a.searchQuery.Peek()
	initMode := stats.SearchSortMode(a.searchSortMode.Peek())

	searchResSig := ui.NewSignalFunc(
		fallbackSearchResult(initSnap, initSource, initQuery, initMode, searchHitLimit),
		nil,
	)
	debouncedQuery := ui.NewSignal(initQuery)

	var (
		cancelDebounce func()
		cancelFetch    context.CancelFunc
		fetchSeq       uint64
		disposed       bool
		queryMounted   bool
	)
	ui.OnCleanup(func() {
		disposed = true
		fetchSeq++
		if cancelDebounce != nil {
			cancelDebounce()
			cancelDebounce = nil
		}
		if cancelFetch != nil {
			cancelFetch()
			cancelFetch = nil
		}
	})

	// Debounce active typing so rapid keystrokes and IME edits stay 120fps on the main thread.
	ui.Watch(a.searchQuery.Get, func(q, _ string) {
		if cancelDebounce != nil {
			cancelDebounce()
			cancelDebounce = nil
		}
		if !queryMounted || strings.TrimSpace(q) == "" || a.getSearchIdx() == nil {
			queryMounted = true
			debouncedQuery.Set(q)
			return
		}
		target := q
		cancelDebounce = c.After(searchTypingDelay, func() {
			cancelDebounce = nil
			if !disposed {
				debouncedQuery.Set(target)
			}
		})
	})

	// Execute FTS5 queries off the UI main thread with cancellation of superseded requests.
	ui.Watch(func() searchReqKey {
		return searchReqKey{
			snap:   a.snapSig.Get(),
			rev:    a.indexRevSig.Get(),
			source: a.currentSourceKey(),
			query:  debouncedQuery.Get(),
			mode:   stats.SearchSortMode(a.searchSortMode.Get()),
		}
	}, func(req, _ searchReqKey) {
		if cancelFetch != nil {
			cancelFetch()
			cancelFetch = nil
		}
		fetchSeq++
		mine := fetchSeq

		idx := a.getSearchIdx()
		if idx == nil {
			searchResSig.Set(fallbackSearchResult(req.snap, req.source, req.query, req.mode, searchHitLimit))
			return
		}

		ctx, stop := context.WithCancel(context.Background())
		cancelFetch = stop
		a.searchPending.Add(1)

		go func() {
			defer a.searchPending.Add(-1)
			res, err := idx.SearchContext(ctx, req.source, req.query, req.mode, searchHitLimit)
			canceled := ctx.Err() != nil
			stop()
			if canceled {
				return
			}
			if err != nil || (res.TotalDocs == 0 && req.snap != nil && len(req.snap.Sessions) > 0) {
				res = fallbackSearchResult(req.snap, req.source, req.query, req.mode, searchHitLimit)
			}
			c.Post(func() {
				if disposed || mine != fetchSeq {
					return
				}
				cancelFetch = nil
				searchResSig.Set(res)
			})
		}()
	})

	// Keep selection anchored on an existing match when filter or source changes.
	ui.WatchFunc(searchResSig.Get, func(res, _ stats.SearchResult) {
		hits := res.Hits
		cur := a.selectedSessKey.Peek()
		if len(hits) == 0 {
			if cur != "" {
				a.selectedSessKey.Set("")
			}
			return
		}
		for i := range hits {
			if hits[i].Session.ConvKey == cur {
				return
			}
		}
		a.selectedSessKey.Set(hits[0].Session.ConvKey)
	}, nil)

	// Close stale preview if selection moves to another session.
	ui.Watch(a.selectedSessKey.Get, func(sel, _ string) {
		if a.previewOpen.Peek() && sel != a.previewConvKey.Peek() {
			a.previewOpen.Set(false)
			a.previewTurns.Set(nil)
			a.previewLoading.Set(false)
		}
	})

	selectedSessMemo := ui.NewMemoFunc(func() selectedSessState {
		sess, ok := activeSessionFromHits(searchResSig.Get().Hits, a.selectedSessKey.Get())
		return selectedSessState{sess: sess, ok: ok}
	}, selectedSessStateEqual)

	focusSearchInput := func() {
		if searchInputRef != nil && searchInputRef.Valid() {
			searchInputRef.Focus()
		}
	}

	ui.Column().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Gap(7)).Children(func() {
		// 1. Clean Liquid Glass Search Bar + Capsule 3-way Sort Toggle
		ui.Row().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Dynamic(func() s.Attr {
				acc := getAccentPreset(a.accentIdx.Get()).Accent
				minH := s.MinHeight(40)
				pad := s.Padding(5, 10)
				gap := s.Gap(8)
				rad := s.Radius(12)
				if isComfy() {
					minH = s.MinHeight(44)
					pad = s.Padding(6, 12)
					gap = s.Gap(10)
					rad = s.Radius(13)
				}
				bg := colOpaquePlateBg
				border := colOpaquePlateBorder
				if glassActive() {
					bg = colSearchBarBg
					border = colGlassPlateBorder
				} else {
					bg = colSearchBarOpaqueBg
				}
				return s.Of(
					minH,
					pad,
					gap,
					rad,
					s.Background(bg),
					s.BorderWidth(1.25),
					s.BorderColor(border),
					s.Hover(s.BorderColor(acc.Alpha(0.32))),
					s.FocusWithin(s.BorderColor(acc.Alpha(0.68))),
				)
			}),
		).Children(func() {
			ui.Box().
				Style(s.Align(s.Center), s.Justify(s.Center), s.Cursor(s.CursorText)).
				OnClick(focusSearchInput).
				Children(func() {
					ui.Icon(svgSearch).Style(
						s.Dynamic(func() s.Attr {
							sz := s.FontSize(15)
							if isComfy() {
								sz = s.FontSize(16)
							}
							if a.searchQuery.Get() != "" {
								return s.Of(sz, s.TextColor(getAccentPreset(a.accentIdx.Get()).Accent))
							}
							return s.Of(sz, s.TextColor(s.Palette.TextMuted))
						}),
					)
				})

			ui.TextInput(a.searchQuery).
				Search().
				Placeholder("搜索对话、标题或目录…").
				OnSubmit(func() {
					a.copySelectedResumeCmd(c, searchResSig.Peek().Hits)
				}).
				OnTextKey(func(k ui.TextKey) bool {
					if k.Mods == 0 && k.Key == ui.KeyEscape {
						if a.previewOpen.Peek() {
							a.previewOpen.Set(false)
						} else {
							a.closeSearch()
						}
						return true
					}
					if k.Mods == 0 && k.Key == ui.KeyDown {
						a.stepSelectedHit(searchResSig.Peek().Hits, 1)
						return true
					}
					if k.Mods == 0 && k.Key == ui.KeyUp {
						a.stepSelectedHit(searchResSig.Peek().Hits, -1)
						return true
					}
					return false
				}).
				Label("搜索会话").
				Style(
					s.Grow(1),
					s.MinWidth(0),
					s.MinHeight(28),
					s.Background(s.Transparent),
					s.BorderWidth(0),
					s.Hover(s.BorderWidth(0)),
					s.Focused(s.BorderWidth(0)),
					s.Padding(3, 2),
					s.Dynamic(func() s.Attr {
						if isComfy() {
							return s.FontSize(14.5)
						}
						return s.FontSize(14)
					}),
				).
				Ref(searchInputRef)

			ui.Show(func() bool { return a.searchQuery.Get() != "" }, func() {
				ui.Button("清空").Label("清空搜索").Style(
					s.Background(colPillTrack),
					s.BorderWidth(0),
					s.Radius(999),
					s.Padding(3.5, 8.5),
					s.FontSize(11),
					s.FontWeight(s.Medium),
					s.TextColor(s.Palette.TextMuted),
					s.Cursor(s.CursorPointer),
					s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
				).OnClick(func() {
					a.searchQuery.Set("")
					focusSearchInput()
				})
			})

			// Capsule Sort Pill (相关 / 最近 / 用量)
			ui.Row().Style(
				s.Background(colPillTrack),
				s.Radius(999),
				s.Padding(2.5),
				s.Gap(1.5),
				s.Align(s.Center),
			).Children(func() {
				sortBtn := func(label string, mode int) {
					ui.Button(label).Style(
						s.BorderWidth(0),
						s.Radius(999),
						s.Padding(3.5, 8),
						s.FontSize(11),
						s.FontWeight(s.Medium),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							if a.searchSortMode.Get() == mode {
								return s.Of(s.Background(colPillActive), s.TextColor(s.Palette.Text))
							}
							return s.Of(
								s.Background(s.Transparent),
								s.TextColor(s.Palette.TextMuted),
								s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
							)
						}),
					).OnClick(func() {
						a.searchSortMode.Set(mode)
					})
				}
				sortBtn("相关", int(stats.SortRelevance))
				sortBtn("最近", int(stats.SortRecent))
				sortBtn("用量", int(stats.SortTokens))
			})
		})

		// 2. Quiet Match Count & Index Status
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(0, 3), s.Gap(8)).Children(func() {
			ui.Text(func() string {
				res := searchResSig.Get()
				sk := a.currentSourceKey()
				if sk != stats.SourceAll {
					return fmt.Sprintf("%s · %s / %s", sourceLabel(sk), stats.FormatNumber(int64(res.TotalMatched)), stats.FormatNumber(int64(res.TotalDocs)))
				}
				return fmt.Sprintf("%s / %s", stats.FormatNumber(int64(res.TotalMatched)), stats.FormatNumber(int64(res.TotalDocs)))
			}).Style(mutedText, numAttr, s.SingleLine(true))
			ui.Spacer()
			ui.Text(func() string {
				if st := a.indexStatusSig.Get(); st != "" {
					return st
				}
				return "Enter 复制"
			}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.SingleLine(true))
		})

		// 3. Virtualized FTS5 Hit List inside single clean glass plate
		ui.Column().Style(
			plateStyle,
			s.Grow(1),
			s.MinHeight(124),
			s.Padding(5),
			s.Gap(0),
		).Children(func() {
			ui.Show(
				func() bool { return len(searchResSig.Get().Hits) == 0 },
				func() {
					ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Text("无匹配会话").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
					})
				},
				func() {
					hitsMemo := ui.NewMemoFunc(func() []stats.SearchHit {
						return searchResSig.Get().Hits
					}, searchHitsEqual)
					ui.List(
						hitsMemo.Get,
						func(h stats.SearchHit) string { return h.Session.ConvKey },
						func(h stats.SearchHit, r ui.ListRow) {
							it := h.Session
							dotCol := sourceColor(it.Source)
							title := it.DisplayTitle()

							var badgeLabel string
							var badgeColor s.Color
							subLeft := ""
							if h.MatchSnippet != "" {
								subLeft = h.MatchSnippet
								switch h.MatchField {
								case "user":
									badgeLabel = "你"
									badgeColor = s.Palette.Accent
								case "agent":
									badgeLabel = "AI"
									badgeColor = colorCacheRead
								case "title":
									badgeLabel = "标题"
									badgeColor = s.Palette.TextMuted
								default:
									badgeLabel = "信息"
									badgeColor = s.Palette.TextMuted
								}
							} else {
								subLeft = it.ShortCWD()
								if subLeft == "" {
									subLeft = it.Model
								} else if it.Model != "" {
									subLeft = subLeft + " · " + it.Model
								}
								if subLeft == "" {
									subLeft = it.SessionID
								}
							}
							subRight := fmt.Sprintf("%d轮 · %s", it.Responses, relativeTimeCN(it.LastTS))

							ui.Column().Style(
								s.Width(s.Fill),
								s.Height(56),
								s.Padding(6, 10),
								s.Radius(9),
								s.Justify(s.Center),
								s.Gap(3.5),
								s.Dynamic(func() s.Attr {
									acc := getAccentPreset(a.accentIdx.Get()).Accent
									if r.Selected() {
										if r.Focused() {
											return s.Of(
												s.Background(acc.Alpha(0.18)),
												s.BorderWidth(1),
												s.BorderColor(acc.Alpha(0.42)),
											)
										}
										return s.Of(
											s.Background(acc.Alpha(0.15)),
											s.BorderWidth(1),
											s.BorderColor(acc.Alpha(0.32)),
										)
									}
									return s.Of(
										s.Background(s.Transparent),
										s.BorderWidth(1),
										s.BorderColor(s.Transparent),
										s.Hover(s.Background(colGhostHover)),
									)
								}),
							).Children(func() {
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(7)).Children(func() {
									ui.Box().Style(s.Width(5.5), s.Height(5.5), s.Radius(3), s.Background(dotCol))
									ui.Text(title).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.FontWeight(s.Medium), s.SingleLine(true))
									ui.Text(stats.CompactTokens(it.TotalTokens)).Style(s.FontSize(12), s.FontWeight(s.Semibold), numAttr)
								})
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
									ui.Text(sourceLabel(it.Source)).Style(
										s.FontSize(11),
										s.FontWeight(s.Semibold),
										s.TextColor(dotCol),
									)
									if badgeLabel != "" {
										ui.Box().Style(
											s.Radius(4),
											s.Padding(1, 4.5),
											s.Background(badgeColor.Alpha(0.15)),
										).Children(func() {
											ui.Text(badgeLabel).Style(s.FontSize(10), s.FontWeight(s.Semibold), s.TextColor(badgeColor))
										})
									}
									ui.Text(subLeft).Style(mutedText, s.Grow(1), s.MinWidth(0), s.SingleLine(true))
									ui.Text(subRight).Style(mutedText, numAttr, s.SingleLine(true))
								})
							})
						},
					).
						RowHeight(58).
						RowStyle(s.Of(s.Radius(9), s.Padding(0), s.Cursor(s.CursorPointer))).
						SelectionColor(s.Transparent).
						SelectionTextColor(s.Palette.Text).
						Select(a.selectedSessKey).
						OnActivate(func(h stats.SearchHit) {
							a.selectedSessKey.Set(h.Session.ConvKey)
							a.copySelectedResumeCmd(c, searchResSig.Peek().Hits)
						}).
						Scrollbars(false).
						Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0))
				},
			)
		})

		// 4. Collapsible On-Demand Preview Plate
		ui.Show(func() bool { return a.previewOpen.Get() }, func() {
			ui.Column().Style(
				plateStyle,
				s.Padding(9, 11),
				s.Gap(6),
				s.MaxHeight(176),
			).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Text("对话预览").Style(s.FontSize(12), s.FontWeight(s.Semibold))
					ui.Spacer()
					ui.Button("收起").Style(
						s.Background(s.Transparent),
						s.BorderWidth(0),
						s.Padding(2, 7),
						s.Radius(999),
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
					).OnClick(func() { a.previewOpen.Set(false) })
				})

				ui.Show(
					func() bool { return a.previewLoading.Get() },
					func() {
						ui.Text("加载中…").Style(mutedText)
					},
					func() {
						ui.Show(
							func() bool { return len(a.previewTurns.Get()) == 0 },
							func() {
								ui.Text("暂无正文预览").Style(mutedText)
							},
							func() {
								turnsMemo := ui.NewMemoFunc(func() []indexedTurn {
									return a.previewTurns.Get()
								}, nil)
								ui.ScrollView().Scrollbars(false).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(5)).Children(func() {
									ui.For(turnsMemo, func(t indexedTurn) int { return t.Index }, func(t indexedTurn) {
										roleLabel := "AI"
										roleColor := colorCacheRead
										if t.Role == "user" {
											roleLabel = "你"
											roleColor = s.Palette.Accent
										} else if t.Role == "title" {
											roleLabel = "标题"
											roleColor = s.Palette.TextMuted
										}
										ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(6)).Children(func() {
											ui.Text(roleLabel).Style(
												s.FontSize(11),
												s.FontWeight(s.Semibold),
												s.TextColor(roleColor),
												s.Width(28),
											)
											ui.Text(t.Text).Style(
												s.Grow(1),
												s.MinWidth(0),
												s.FontSize(12),
												s.LineHeight(1.4),
											)
										})
									})
								})
							},
						)
					},
				)
			})
		})

		// 5. Compact 1-Row Pinned Action Dock
		ui.Show(func() bool {
			return selectedSessMemo.Get().ok
		}, func() {
			ui.Column().Style(plateStyle, s.Padding(7, 9), s.Gap(5.5)).Children(func() {
				ui.Text(func() string {
					st := selectedSessMemo.Get()
					if !st.ok {
						return ""
					}
					return st.sess.ResumeCommand()
				}).Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted), numAttr, s.SingleLine(true))

				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
					// Primary Capsule CTA: Copy Resume Command
					ui.Button("").Label("复制命令").Style(
						s.Grow(1),
						s.TextColor(s.Hex("#ffffff")),
						s.BorderWidth(0),
						s.Radius(999),
						s.Padding(5.5, 11),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							p := getAccentPreset(a.accentIdx.Get())
							return s.Of(
								s.Background(p.Accent),
								s.Hover(s.Background(p.Hover)),
							)
						}),
					).OnClick(func() {
						a.copySelectedResumeCmd(c, searchResSig.Peek().Hits)
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(4.5)).Children(func() {
							ui.Icon(svgCopy).Style(s.FontSize(12))
							ui.Text("复制命令").Style(s.FontSize(12), s.FontWeight(s.Semibold))
						})
					})

					// Secondary Capsule: Open CWD
					ui.Button("").Label("打开目录").Disabled(func() bool {
						st := selectedSessMemo.Get()
						return !st.ok || strings.TrimSpace(st.sess.CWD) == ""
					}).Style(
						s.Background(colPillTrack),
						s.BorderWidth(0),
						s.Radius(999),
						s.Padding(5.5, 9),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(colGhostHover)),
					).OnClick(func() {
						a.openSelectedCWD(c, searchResSig.Peek().Hits)
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(3.5)).Children(func() {
							ui.Icon(svgFolder).Style(s.FontSize(12))
							ui.Text("目录").Style(s.FontSize(11.5), s.FontWeight(s.Medium))
						})
					})

					// Secondary Capsule: Copy ID
					ui.Button("").Label("复制 ID").Style(
						s.Background(colPillTrack),
						s.BorderWidth(0),
						s.Radius(999),
						s.Padding(5.5, 9),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(colGhostHover)),
					).OnClick(func() {
						a.copySelectedID(c, searchResSig.Peek().Hits)
					}).Children(func() {
						ui.Text("ID").Style(s.FontSize(11.5), s.FontWeight(s.Medium))
					})

					// Secondary Capsule: Toggle Preview
					ui.Button("").Label("预览").Style(
						s.BorderWidth(0),
						s.Radius(999),
						s.Padding(5.5, 9),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							if a.previewOpen.Get() {
								acc := getAccentPreset(a.accentIdx.Get()).Accent
								return s.Of(s.Background(acc.Alpha(0.16)), s.TextColor(acc))
							}
							return s.Of(s.Background(colPillTrack), s.Hover(s.Background(colGhostHover)))
						}),
					).OnClick(func() {
						a.toggleSelectedPreview(searchResSig.Peek().Hits)
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(3.5)).Children(func() {
							ui.Icon(svgEye).Style(s.FontSize(12.5))
							ui.Text(func() string {
								if a.previewOpen.Get() {
									return "收起"
								}
								return "预览"
							}).Style(s.FontSize(11.5), s.FontWeight(s.Medium))
						})
					})
				})
			})
		})
	})
}

func relativeTimeCN(ts int64) string {
	if ts <= 0 {
		return "未知"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%dm 前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh 前", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd 前", int(d.Hours()/24))
	default:
		return time.Unix(ts, 0).In(time.Local).Format("01-02")
	}
}
