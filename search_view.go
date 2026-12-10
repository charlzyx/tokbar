package main

import (
	"fmt"
	"strings"
	"time"

	"agycount/internal/stats"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type indexedTurn struct {
	Index int
	Role  string
	Text  string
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

func activeSessionFromList(list []stats.SessionInfo, key string) (stats.SessionInfo, bool) {
	if len(list) == 0 {
		return stats.SessionInfo{}, false
	}
	if key != "" {
		for _, it := range list {
			if it.ConvKey == key {
				return it, true
			}
		}
	}
	return list[0], true
}

func (a *app) stepSelectedSession(list []stats.SessionInfo, delta int) {
	if len(list) == 0 {
		return
	}
	cur := a.selectedSessKey.Peek()
	idx := 0
	found := false
	for i, it := range list {
		if it.ConvKey == cur {
			idx = i
			found = true
			break
		}
	}
	if !found {
		a.selectedSessKey.Set(list[0].ConvKey)
		return
	}
	next := idx + delta
	if next < 0 {
		next = 0
	} else if next >= len(list) {
		next = len(list) - 1
	}
	a.selectedSessKey.Set(list[next].ConvKey)
}

func (a *app) copySelectedResumeCmd(c *ui.Context, list []stats.SessionInfo) {
	sess, ok := activeSessionFromList(list, a.selectedSessKey.Peek())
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

func (a *app) copySelectedID(c *ui.Context, list []stats.SessionInfo) {
	sess, ok := activeSessionFromList(list, a.selectedSessKey.Peek())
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

func (a *app) openSelectedCWD(c *ui.Context, list []stats.SessionInfo) {
	sess, ok := activeSessionFromList(list, a.selectedSessKey.Peek())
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

func (a *app) toggleSelectedPreview(list []stats.SessionInfo) {
	sess, ok := activeSessionFromList(list, a.selectedSessKey.Peek())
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

func sessionsFromHits(hits []stats.SearchHit) []stats.SessionInfo {
	out := make([]stats.SessionInfo, len(hits))
	for i, h := range hits {
		out[i] = h.Session
	}
	return out
}

func (a *app) searchPanelView(c *ui.Context, cardStyle, mutedText, numAttr s.Attr, searchInputRef *ui.Element) {
	searchResMemo := ui.NewMemoFunc(func() stats.SearchResult {
		snap := a.snapSig.Get()
		_ = a.indexRevSig.Get()
		sk := a.currentSourceKey()
		q := a.searchQuery.Get()
		mode := stats.SearchSortMode(a.searchSortMode.Get())

		if a.searchIdx != nil {
			if res, err := a.searchIdx.Search(sk, q, mode, 200); err == nil {
				if res.TotalDocs > 0 || snap == nil || len(snap.Sessions) == 0 {
					return res
				}
			}
		}

		if snap == nil {
			return stats.SearchResult{}
		}
		list := stats.SearchSessions(snap.Sessions, sk, q, mode == stats.SortTokens)
		hits := make([]stats.SearchHit, 0, min(len(list), 200))
		for i, sess := range list {
			if i >= 200 {
				break
			}
			hits = append(hits, stats.SearchHit{Session: sess})
		}
		return stats.SearchResult{
			Hits:         hits,
			TotalMatched: len(list),
			TotalDocs:    len(snap.Sessions),
		}
	}, nil)

	// Keep selection anchored on an existing match when filter or source changes.
	ui.WatchFunc(func() stats.SearchResult {
		return searchResMemo.Get()
	}, func(res, _ stats.SearchResult) {
		hits := res.Hits
		cur := a.selectedSessKey.Peek()
		if len(hits) == 0 {
			if cur != "" {
				a.selectedSessKey.Set("")
			}
			return
		}
		for _, h := range hits {
			if h.Session.ConvKey == cur {
				return
			}
		}
		a.selectedSessKey.Set(hits[0].Session.ConvKey)
	}, nil)

	// Close stale preview if selection moves to another session.
	ui.Watch(func() string {
		return a.selectedSessKey.Get()
	}, func(sel, _ string) {
		if a.previewOpen.Peek() && sel != a.previewConvKey.Peek() {
			a.previewOpen.Set(false)
			a.previewTurns.Set(nil)
			a.previewLoading.Set(false)
		}
	})

	ui.Column().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Gap(8)).Children(func() {
		// 1. Search Input Bar + 3-way Sort Toggle (相关 / 最近 / 用量)
		ui.Row().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Gap(6),
			s.Background(colCardBg),
			s.BorderWidth(1),
			s.BorderColor(colCardBorder),
			s.Radius(11),
			s.Padding(6, 8),
		).Children(func() {
			ui.Icon(svgSearch).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted))

			ui.TextInput(a.searchQuery).
				Placeholder("搜索对话、标题或目录…").
				OnSubmit(func() {
					a.copySelectedResumeCmd(c, sessionsFromHits(searchResMemo.Peek().Hits))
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
						a.stepSelectedSession(sessionsFromHits(searchResMemo.Peek().Hits), 1)
						return true
					}
					if k.Mods == 0 && k.Key == ui.KeyUp {
						a.stepSelectedSession(sessionsFromHits(searchResMemo.Peek().Hits), -1)
						return true
					}
					return false
				}).
				Label("搜索会话").
				Style(
					s.Grow(1),
					s.MinWidth(0),
					s.Background(s.Transparent),
					s.BorderWidth(0),
					s.Padding(2, 0),
					s.FontSize(13),
				).
				Ref(searchInputRef)

			ui.Show(func() bool { return a.searchQuery.Get() != "" }, func() {
				ui.Button("清空").Label("清空搜索").Style(
					s.Background(colPillTrack),
					s.BorderWidth(0),
					s.Radius(5),
					s.Padding(2, 6),
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.Cursor(s.CursorPointer),
					s.Hover(s.Background(colGhostHover), s.TextColor(s.Palette.Text)),
				).OnClick(func() {
					a.searchQuery.Set("")
					if searchInputRef != nil && searchInputRef.Valid() {
						searchInputRef.Focus()
					}
				})
			})

			// Compact Sort Pill (相关 / 最近 / 用量)
			ui.Row().Style(
				s.Background(colPillTrack),
				s.Radius(7),
				s.Padding(2),
				s.Gap(1),
				s.Align(s.Center),
			).Children(func() {
				sortBtn := func(label string, mode int) {
					ui.Button(label).Style(
						s.BorderWidth(0),
						s.Radius(5),
						s.Padding(2.5, 6),
						s.FontSize(11),
						s.FontWeight(s.Medium),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							if a.searchSortMode.Get() == mode {
								return s.Of(s.Background(colPillActive), s.TextColor(s.Palette.Text))
							}
							return s.Of(s.Background(s.Transparent), s.TextColor(s.Palette.TextMuted))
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

		// 2. Match Count & Index Status
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(0, 2), s.Gap(8)).Children(func() {
			ui.Text(func() string {
				res := searchResMemo.Get()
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

		// 3. Virtualized FTS5 Hit List
		ui.Column().Style(
			cardStyle,
			s.Grow(1),
			s.MinHeight(120),
			s.Padding(5),
			s.Gap(0),
		).Children(func() {
			ui.Show(
				func() bool { return len(searchResMemo.Get().Hits) == 0 },
				func() {
					ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Text("无匹配会话").Style(s.FontSize(12.5), s.TextColor(s.Palette.TextMuted))
					})
				},
				func() {
					hitsMemo := ui.NewMemoFunc(func() []stats.SearchHit {
						return searchResMemo.Get().Hits
					}, nil)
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
								s.Padding(6, 9),
								s.Radius(8),
								s.Justify(s.Center),
								s.Gap(3.5),
								s.Dynamic(func() s.Attr {
									acc := getAccentPreset(a.accentIdx.Get()).Accent
									if r.Selected() {
										return s.Of(
											s.Background(acc.Alpha(0.16)),
											s.BorderWidth(1),
											s.BorderColor(acc.Alpha(0.35)),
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
									ui.Box().Style(s.Width(6), s.Height(6), s.Radius(3), s.Background(dotCol))
									ui.Text(title).Style(s.Grow(1), s.MinWidth(0), s.FontSize(12.5), s.FontWeight(s.Medium), s.SingleLine(true))
									ui.Text(stats.CompactTokens(it.TotalTokens)).Style(s.FontSize(12), s.FontWeight(s.Semibold), numAttr)
								})
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
									ui.Text(sourceLabel(it.Source)).Style(
										s.FontSize(10.5),
										s.FontWeight(s.Semibold),
										s.TextColor(dotCol),
									)
									if badgeLabel != "" {
										ui.Box().Style(
											s.Radius(3.5),
											s.Padding(0.5, 4),
											s.Background(badgeColor.Alpha(0.16)),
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
						RowStyle(s.Of(s.Radius(8), s.Padding(0), s.Cursor(s.CursorPointer))).
						Select(a.selectedSessKey).
						OnActivate(func(h stats.SearchHit) {
							a.selectedSessKey.Set(h.Session.ConvKey)
							a.copySelectedResumeCmd(c, sessionsFromHits(searchResMemo.Peek().Hits))
						}).
						Scrollbars(false).
						Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0))
				},
			)
		})

		// 4. Collapsible On-Demand Preview Card
		ui.Show(func() bool { return a.previewOpen.Get() }, func() {
			ui.Column().Style(
				cardStyle,
				s.Padding(10, 12),
				s.Gap(6),
				s.MaxHeight(168),
			).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Text("对话预览").Style(s.FontSize(12), s.FontWeight(s.Semibold))
					ui.Spacer()
					ui.Button("收起").Style(
						s.Background(s.Transparent),
						s.BorderWidth(0),
						s.Padding(2, 6),
						s.Radius(5),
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
												s.FontSize(10.5),
												s.FontWeight(s.Semibold),
												s.TextColor(roleColor),
												s.Width(26),
											)
											ui.Text(t.Text).Style(
												s.Grow(1),
												s.MinWidth(0),
												s.FontSize(11.5),
												s.LineHeight(1.38),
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

		// 5. Pinned Action Dock
		ui.Show(func() bool {
			_, ok := activeSessionFromList(sessionsFromHits(searchResMemo.Get().Hits), a.selectedSessKey.Get())
			return ok
		}, func() {
			ui.Column().Style(cardStyle, s.Padding(8, 10), s.Gap(6)).Children(func() {
				// Command / Meta line
				ui.Text(func() string {
					sess, ok := activeSessionFromList(sessionsFromHits(searchResMemo.Get().Hits), a.selectedSessKey.Get())
					if !ok {
						return ""
					}
					return sess.ResumeCommand()
				}).Style(mutedText, numAttr, s.SingleLine(true))

				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
					// Primary CTA: Copy Resume Command
					ui.Button("").Label("复制命令").Style(
						s.Grow(1),
						s.TextColor(s.Hex("#ffffff")),
						s.BorderWidth(0),
						s.Radius(8),
						s.Padding(5.5, 8),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							p := getAccentPreset(a.accentIdx.Get())
							return s.Of(
								s.Background(p.Accent),
								s.Hover(s.Background(p.Hover)),
							)
						}),
					).OnClick(func() {
						a.copySelectedResumeCmd(c, sessionsFromHits(searchResMemo.Peek().Hits))
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(4)).Children(func() {
							ui.Icon(svgCopy).Style(s.FontSize(12))
							ui.Text("复制命令").Style(s.FontSize(11.5), s.FontWeight(s.Semibold))
						})
					})

					// Secondary: Open CWD
					ui.Button("").Label("打开目录").Disabled(func() bool {
						sess, ok := activeSessionFromList(sessionsFromHits(searchResMemo.Get().Hits), a.selectedSessKey.Get())
						return !ok || strings.TrimSpace(sess.CWD) == ""
					}).Style(
						s.Background(colPillTrack),
						s.BorderWidth(0),
						s.Radius(8),
						s.Padding(5.5, 7.5),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(colGhostHover)),
					).OnClick(func() {
						a.openSelectedCWD(c, sessionsFromHits(searchResMemo.Peek().Hits))
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(3.5)).Children(func() {
							ui.Icon(svgFolder).Style(s.FontSize(12))
							ui.Text("目录").Style(s.FontSize(11), s.FontWeight(s.Medium))
						})
					})

					// Secondary: Copy ID
					ui.Button("").Label("复制 ID").Style(
						s.Background(colPillTrack),
						s.BorderWidth(0),
						s.Radius(8),
						s.Padding(5.5, 7.5),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(colGhostHover)),
					).OnClick(func() {
						a.copySelectedID(c, sessionsFromHits(searchResMemo.Peek().Hits))
					}).Children(func() {
						ui.Text("ID").Style(s.FontSize(11), s.FontWeight(s.Medium))
					})

					// Secondary: Toggle Preview
					ui.Button("").Label("预览").Style(
						s.BorderWidth(0),
						s.Radius(8),
						s.Padding(5.5, 7.5),
						s.Cursor(s.CursorPointer),
						s.Dynamic(func() s.Attr {
							if a.previewOpen.Get() {
								acc := getAccentPreset(a.accentIdx.Get()).Accent
								return s.Of(s.Background(acc.Alpha(0.18)), s.TextColor(acc))
							}
							return s.Of(s.Background(colPillTrack), s.Hover(s.Background(colGhostHover)))
						}),
					).OnClick(func() {
						a.toggleSelectedPreview(sessionsFromHits(searchResMemo.Peek().Hits))
					}).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
							ui.Icon(svgEye).Style(s.FontSize(12.5))
							ui.Text(func() string {
								if a.previewOpen.Get() {
									return "收起"
								}
								return "预览"
							}).Style(s.FontSize(11), s.FontWeight(s.Medium))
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
