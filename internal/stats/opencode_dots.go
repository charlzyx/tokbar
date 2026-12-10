package stats

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultOpenCodeDB returns ~/.local/share/opencode/opencode.db if it exists.
func DefaultOpenCodeDB() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	p := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// DefaultDotsDB returns ~/.dots/dots.sqlite if it exists.
func DefaultDotsDB() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	p := filepath.Join(home, ".dots", "dots.sqlite")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

type openCodeMessageData struct {
	Model   json.RawMessage `json:"model"`
	ModelID string          `json:"modelID"`
	Tokens  *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     *struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

func scanOpenCode(dbPath string, cached map[string]cachedDBEntry) ([]CachedEvent, []SessionMeta, int, bool, map[string]cachedDBEntry) {
	if dbPath == "" {
		return nil, nil, 0, len(cached) > 0, map[string]cachedDBEntry{}
	}
	st, ok := statDB(dbPath)
	if !ok {
		return nil, nil, 0, len(cached) > 0, map[string]cachedDBEntry{}
	}
	if entry, found := cached[dbPath]; found && entry.Stamp == st {
		return entry.Events, entry.Meta, entry.DecodeErrors, false, cached
	}

	events, metas, decodeErrs := parseOpenCodeDB(dbPath)
	newMap := map[string]cachedDBEntry{
		dbPath: {
			Stamp:        st,
			DecodeErrors: decodeErrs,
			Events:       events,
			Meta:         metas,
		},
	}
	return events, metas, decodeErrs, true, newMap
}

func parseOpenCodeDB(dbPath string) ([]CachedEvent, []SessionMeta, int) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, nil, 0
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query(`SELECT id, session_id, time_created, data FROM session_message WHERE type = 'assistant' AND data LIKE '%"tokens"%'`)
	if err != nil {
		return nil, nil, 0
	}
	defer rows.Close()

	var events []CachedEvent
	decodeErrs := 0

	for rows.Next() {
		var id, sessionID, dataStr string
		var timeCreatedMs int64
		if err := rows.Scan(&id, &sessionID, &timeCreatedMs, &dataStr); err != nil {
			continue
		}
		var d openCodeMessageData
		if err := json.Unmarshal([]byte(dataStr), &d); err != nil {
			decodeErrs++
			continue
		}
		if d.Tokens == nil {
			continue
		}
		inp := max(0, d.Tokens.Input)
		out := max(0, d.Tokens.Output)
		reason := max(0, d.Tokens.Reasoning)
		var cr, cw int64
		if d.Tokens.Cache != nil {
			cr = max(0, d.Tokens.Cache.Read)
			cw = max(0, d.Tokens.Cache.Write)
		}
		// OpenCode stores reasoning separately from output.
		totalOut := out + reason
		if inp+totalOut+cr+cw == 0 {
			continue
		}

		model := strings.TrimSpace(d.ModelID)
		if model == "" && len(d.Model) > 0 {
			rawM := strings.TrimSpace(string(d.Model))
			if strings.HasPrefix(rawM, `"`) {
				_ = json.Unmarshal(d.Model, &model)
			} else if strings.HasPrefix(rawM, `{`) {
				var mo struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(d.Model, &mo) == nil {
					model = mo.ID
				}
			}
			model = strings.TrimSpace(model)
		}
		if model == "" {
			model = "opencode"
		}

		ts := timeCreatedMs
		if ts > 1_000_000_000_000 {
			ts /= 1000
		}

		events = append(events, CachedEvent{
			Source:     SourceOpenCode,
			ConvKey:    "opencode:" + sessionID,
			Timestamp:  ts,
			Model:      model,
			ReqID:      "opencode:" + id,
			Input:      inp,
			Output:     totalOut,
			Thinking:   reason,
			CacheRead:  cr,
			CacheWrite: cw,
		})
	}

	var metas []SessionMeta
	if sRows, err := db.Query(`SELECT id, coalesce(title, ''), coalesce(directory, '') FROM session_v2`); err == nil {
		for sRows.Next() {
			var sid, title, dir string
			if sRows.Scan(&sid, &title, &dir) == nil && sid != "" {
				metas = append(metas, SessionMeta{
					ConvKey:    "opencode:" + sid,
					SessionID:  sid,
					Title:      strings.TrimSpace(title),
					CWD:        strings.TrimSpace(dir),
					SourcePath: dbPath,
				})
			}
		}
		_ = sRows.Close()
	}
	return events, metas, decodeErrs
}

type dotsModelItem struct {
	Role       string `json:"role"`
	Model      string `json:"model"`
	Timestamp  int64  `json:"timestamp"`
	DurationMs int64  `json:"durationMs"`
	Usage      *struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Reasoning  int64 `json:"reasoning"`
	} `json:"usage"`
}

type dotsEntryRecord struct {
	Kind  string          `json:"kind"`
	Model []dotsModelItem `json:"model"`
	Data  *struct {
		ModelUsage []dotsModelItem `json:"modelUsage"`
	} `json:"data"`
}

func scanDots(dbPath string, cached map[string]cachedDBEntry) ([]CachedEvent, []SessionMeta, int, bool, map[string]cachedDBEntry) {
	if dbPath == "" {
		return nil, nil, 0, len(cached) > 0, map[string]cachedDBEntry{}
	}
	st, ok := statDB(dbPath)
	if !ok {
		return nil, nil, 0, len(cached) > 0, map[string]cachedDBEntry{}
	}
	if entry, found := cached[dbPath]; found && entry.Stamp == st {
		return entry.Events, entry.Meta, entry.DecodeErrors, false, cached
	}

	events, metas, decodeErrs := parseDotsDB(dbPath)
	newMap := map[string]cachedDBEntry{
		dbPath: {
			Stamp:        st,
			DecodeErrors: decodeErrs,
			Events:       events,
			Meta:         metas,
		},
	}
	return events, metas, decodeErrs, true, newMap
}

func parseDotsDB(dbPath string) ([]CachedEvent, []SessionMeta, int) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, nil, 0
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query(`SELECT id, conversation_id, record FROM entries WHERE record LIKE '%"usage"%'`)
	if err != nil {
		return nil, nil, 0
	}
	defer rows.Close()

	var events []CachedEvent
	decodeErrs := 0

	for rows.Next() {
		var entryID, convID int64
		var recStr string
		if err := rows.Scan(&entryID, &convID, &recStr); err != nil {
			continue
		}
		var rec dotsEntryRecord
		if err := json.Unmarshal([]byte(recStr), &rec); err != nil {
			decodeErrs++
			continue
		}

		var items []dotsModelItem
		switch rec.Kind {
		case "pi.assistant":
			items = rec.Model
		case "dots.interjection.result":
			if rec.Data != nil {
				items = rec.Data.ModelUsage
			}
		default:
			continue
		}

		for idx, it := range items {
			if rec.Kind == "pi.assistant" && it.Role != "assistant" {
				continue
			}
			if it.Usage == nil {
				continue
			}
			inp := max(0, it.Usage.Input)
			out := max(0, it.Usage.Output)
			cr := max(0, it.Usage.CacheRead)
			cw := max(0, it.Usage.CacheWrite)
			think := max(0, it.Usage.Reasoning)
			if inp+out+cr+cw == 0 {
				continue
			}

			model := strings.TrimSpace(it.Model)
			if model == "" {
				model = "dots"
			}
			ts := it.Timestamp
			if ts > 1_000_000_000_000 {
				ts /= 1000
			}

			events = append(events, CachedEvent{
				Source:     SourceDots,
				ConvKey:    fmt.Sprintf("dots:%d", convID),
				Timestamp:  ts,
				Model:      model,
				ReqID:      fmt.Sprintf("dots:%d:%d", entryID, idx),
				Input:      inp,
				Output:     out,
				Thinking:   think,
				CacheRead:  cr,
				CacheWrite: cw,
				DurationMs: max(0, it.DurationMs),
			})
		}
	}

	var metas []SessionMeta
	seenConv := make(map[int64]struct{})
	if uRows, err := db.Query(`SELECT conversation_id, record FROM entries WHERE record LIKE '%"role":"user"%' OR record LIKE '%"kind":"posy.user"%' ORDER BY id ASC`); err == nil {
		for uRows.Next() {
			var convID int64
			var recStr string
			if uRows.Scan(&convID, &recStr) != nil {
				continue
			}
			if _, ok := seenConv[convID]; ok {
				continue
			}
			var rec struct {
				Kind  string `json:"kind"`
				Model []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"model"`
				Data *struct {
					Text string `json:"text"`
				} `json:"data"`
			}
			if json.Unmarshal([]byte(recStr), &rec) != nil {
				continue
			}
			var preview string
			if rec.Kind == "posy.user" && rec.Data != nil {
				preview = collapseWhitespace(rec.Data.Text)
			} else {
				for _, m := range rec.Model {
					if m.Role == "user" {
						if txt := collapseWhitespace(extractContentText(m.Content)); txt != "" {
							preview = txt
							break
						}
					}
				}
			}
			if preview != "" {
				seenConv[convID] = struct{}{}
				cidStr := fmt.Sprintf("%d", convID)
				metas = append(metas, SessionMeta{
					ConvKey:    "dots:" + cidStr,
					SessionID:  cidStr,
					Preview:    truncateRunes(preview, 220),
					SourcePath: dbPath,
				})
			}
		}
		_ = uRows.Close()
	}
	return events, metas, decodeErrs
}
