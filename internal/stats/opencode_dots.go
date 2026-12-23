package stats

import (
	"database/sql"
	"encoding/json"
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

func scanOpenCode(dbPath string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	if dbPath == "" {
		out.Deletes = collectDeletedPaths(SourceOpenCode, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}
	st, ok := statDB(dbPath)
	if !ok {
		out.Deletes = collectDeletedPaths(SourceOpenCode, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}
	seen := map[string]struct{}{dbPath: {}}
	out.Deletes = collectDeletedPaths(SourceOpenCode, cached, seen)
	if entry, found := cached[dbPath]; found && entry.Stamp == st {
		out.Summaries = []*fileSummary{entry}
		out.Dirty = len(out.Deletes) > 0
		return out
	}

	events, metas, decodeErrs := parseOpenCodeDB(dbPath)
	fs, reqHashes := buildFileSummary(SourceOpenCode, dbPath, st, decodeErrs, events, metas)
	var rawEvs []CachedEvent
	if len(reqHashes) > 0 {
		rawEvs = events
	}
	out.Summaries = []*fileSummary{fs}
	out.Upserts = []cacheUpsert{{
		Source:    SourceOpenCode,
		Path:      dbPath,
		Summary:   fs,
		ReqHashes: reqHashes,
		RawEvents: rawEvs,
	}}
	out.Dirty = true
	return out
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
