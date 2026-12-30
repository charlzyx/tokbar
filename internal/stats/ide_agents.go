package stats

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// estimateTextTokens approximates token count when an IDE log does not persist server-side token usage.
func estimateTextTokens(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	var asciiBytes, nonASCIIRunes int64
	for _, r := range s {
		if r < 128 {
			asciiBytes++
		} else {
			nonASCIIRunes++
		}
	}
	est := asciiBytes/4 + (nonASCIIRunes*3+1)/2
	if est < 1 {
		est = 1
	}
	return est
}

func parseTimestampSec(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix()
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n > 1e12 {
			return n / 1000
		}
		return n
	}
	return 0
}

func normalizeEpochSec(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if n > 1e12 {
		return n / 1000
	}
	return n
}

func fileURIToPath(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "file://") {
		u = strings.TrimPrefix(u, "file://")
		if dec, err := url.PathUnescape(u); err == nil {
			u = dec
		}
	}
	return u
}

func openReadOnlySQLite(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")
	return db, nil
}

// ============================= CURSOR =============================

// DefaultCursorStateDB returns ~/Library/Application Support/Cursor/User/globalStorage/state.vscdb if present.
func DefaultCursorStateDB() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	candidates := []string{
		filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb"),
		filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// DefaultCursorChatDirs returns existing ~/.cursor/chats directories.
func DefaultCursorChatDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	var out []string
	for _, rel := range []string{filepath.Join(".cursor", "chats")} {
		p := filepath.Join(home, rel)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func scanCursor(stateDBPath string, chatDirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	seen := make(map[string]struct{})

	// 1. Cursor Desktop state.vscdb (cursorDiskKV)
	if stateDBPath != "" {
		if st, ok := statDB(stateDBPath); ok {
			seen[stateDBPath] = struct{}{}
			if entry, found := cached[stateDBPath]; found && entry.Stamp == st {
				out.Summaries = append(out.Summaries, entry)
			} else {
				evts, metas, errs := parseCursorStateDB(stateDBPath)
				fs, reqHashes := buildFileSummary(SourceCursor, stateDBPath, st, errs, evts, metas)
				var rawEvs []CachedEvent
				if len(reqHashes) > 0 {
					rawEvs = evts
				}
				out.Summaries = append(out.Summaries, fs)
				out.Upserts = append(out.Upserts, cacheUpsert{
					Source:    SourceCursor,
					Path:      stateDBPath,
					Summary:   fs,
					ReqHashes: reqHashes,
					RawEvents: rawEvs,
				})
				out.Dirty = true
			}
		}
	}

	// 2. Cursor CLI ~/.cursor/chats/*/*/store.db
	var storeDBs []string
	for _, root := range chatDirs {
		if root == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if d.Name() == "store.db" {
				storeDBs = append(storeDBs, p)
			}
			return nil
		})
	}
	for _, p := range storeDBs {
		st, ok := statDB(p)
		if !ok {
			continue
		}
		seen[p] = struct{}{}
		if entry, found := cached[p]; found && entry.Stamp == st {
			out.Summaries = append(out.Summaries, entry)
			continue
		}
		evts, metas, errs := parseCursorChatStoreDB(p)
		fs, reqHashes := buildFileSummary(SourceCursor, p, st, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    SourceCursor,
			Path:      p,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}

	out.Deletes = collectDeletedPaths(SourceCursor, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type cursorComposerInfo struct {
	ID        string
	Name      string
	Model     string
	CWD       string
	CreatedTS int64
}

type cursorBubbleRecord struct {
	Type        int    `json:"type"` // 1 = user, 2 = assistant
	Text        string `json:"text"`
	CreatedAt   string `json:"createdAt"`
	StartedAtMs int64  `json:"startedAtMs"`
	CompletedMs int64  `json:"completedAtMs"`
	TokenCount  struct {
		InputTokens  int64 `json:"inputTokens"`
		OutputTokens int64 `json:"outputTokens"`
	} `json:"tokenCount"`
	ModelInfo struct {
		ModelName string `json:"modelName"`
	} `json:"modelInfo"`
	WorkspaceUris []string `json:"workspaceUris"`
}

func parseCursorStateDB(dbPath string) ([]CachedEvent, []SessionMeta, int) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, nil, 0
	}
	defer db.Close()

	composers := map[string]cursorComposerInfo{}
	cRows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key LIKE 'composerData:%'`)
	if err == nil {
		for cRows.Next() {
			var k string
			var raw []byte
			if cRows.Scan(&k, &raw) != nil {
				continue
			}
			cid := strings.TrimPrefix(k, "composerData:")
			if cid == "" || strings.HasPrefix(cid, "empty-state") {
				continue
			}
			var cd struct {
				ComposerID    string `json:"composerId"`
				Name          string `json:"name"`
				Text          string `json:"text"`
				CreatedAt     int64  `json:"createdAt"`
				LastUpdatedAt int64  `json:"lastUpdatedAt"`
				ModelConfig   struct {
					ModelName string `json:"modelName"`
				} `json:"modelConfig"`
				AllAttached []string `json:"allAttachedFileCodeChunksUris"`
			}
			if json.Unmarshal(raw, &cd) != nil {
				continue
			}
			if cd.ComposerID != "" {
				cid = cd.ComposerID
			}
			cwd := ""
			for _, u := range cd.AllAttached {
				if p := fileURIToPath(u); p != "" {
					cwd = filepath.Dir(p)
					break
				}
			}
			ts := normalizeEpochSec(cd.LastUpdatedAt)
			if ts == 0 {
				ts = normalizeEpochSec(cd.CreatedAt)
			}
			model := strings.TrimSpace(cd.ModelConfig.ModelName)
			if model == "default" {
				model = ""
			}
			composers[cid] = cursorComposerInfo{
				ID:        cid,
				Name:      strings.TrimSpace(cd.Name),
				Model:     model,
				CWD:       cwd,
				CreatedTS: ts,
			}
		}
		_ = cRows.Close()
	}

	type groupedBubble struct {
		ts     int64
		seq    int
		rec    cursorBubbleRecord
		reqKey string
	}
	byComp := map[string][]groupedBubble{}
	decodeErrs := 0

	bRows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key LIKE 'bubbleId:%'`)
	if err != nil {
		return nil, nil, 0
	}
	seq := 0
	for bRows.Next() {
		var k string
		var raw []byte
		if bRows.Scan(&k, &raw) != nil {
			continue
		}
		rest := strings.TrimPrefix(k, "bubbleId:")
		if strings.Contains(rest, "/") {
			continue // skip sub-step/tool fragments
		}
		colon := strings.IndexByte(rest, ':')
		if colon <= 0 || colon >= len(rest)-1 {
			continue
		}
		cid := rest[:colon]
		bid := rest[colon+1:]

		var rec cursorBubbleRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			decodeErrs++
			continue
		}
		ts := normalizeEpochSec(rec.CompletedMs)
		if ts == 0 {
			ts = normalizeEpochSec(rec.StartedAtMs)
		}
		if ts == 0 {
			ts = parseTimestampSec(rec.CreatedAt)
		}
		seq++
		byComp[cid] = append(byComp[cid], groupedBubble{ts: ts, seq: seq, rec: rec, reqKey: bid})
	}
	_ = bRows.Close()

	var events []CachedEvent
	var metas []SessionMeta

	for cid, list := range byComp {
		sort.Slice(list, func(i, j int) bool {
			if list[i].ts != list[j].ts {
				return list[i].ts < list[j].ts
			}
			return list[i].seq < list[j].seq
		})
		ci := composers[cid]
		convKey := "cursor:" + cid
		firstUser := ""
		cwd := ci.CWD
		model := ci.Model
		var pendingUserTok int64
		emitted := 0

		for _, gb := range list {
			r := gb.rec
			txt := strings.TrimSpace(r.Text)
			if cwd == "" && len(r.WorkspaceUris) > 0 {
				cwd = fileURIToPath(r.WorkspaceUris[0])
			}
			if m := strings.TrimSpace(r.ModelInfo.ModelName); m != "" && m != "default" {
				model = m
			}
			if r.Type == 1 {
				if firstUser == "" && txt != "" {
					firstUser = truncateRunes(collapseWhitespace(txt), 240)
				}
				if r.TokenCount.InputTokens > 0 {
					pendingUserTok += r.TokenCount.InputTokens
				} else if txt != "" {
					pendingUserTok += estimateTextTokens(txt)
				}
				continue
			}
			// Assistant bubble (type == 2)
			inTok := r.TokenCount.InputTokens
			outTok := r.TokenCount.OutputTokens
			if inTok == 0 && outTok == 0 {
				inTok = pendingUserTok
				outTok = estimateTextTokens(txt)
			}
			pendingUserTok = 0
			if inTok == 0 && outTok == 0 {
				continue
			}
			ts := gb.ts
			if ts == 0 {
				ts = ci.CreatedTS
			}
			if ts == 0 {
				continue
			}
			mName := strings.TrimSpace(r.ModelInfo.ModelName)
			if mName == "" || mName == "default" {
				mName = model
			}
			if mName == "" {
				mName = "cursor-agent"
			}
			var durMs int64
			if r.StartedAtMs > 0 && r.CompletedMs > r.StartedAtMs {
				durMs = r.CompletedMs - r.StartedAtMs
			}
			events = append(events, CachedEvent{
				Source:     SourceCursor,
				ConvKey:    convKey,
				ReqID:      gb.reqKey,
				Timestamp:  ts,
				Model:      mName,
				Input:      inTok,
				Output:     outTok,
				DurationMs: durMs,
			})
			emitted++
		}

		if emitted == 0 && pendingUserTok > 0 {
			ts := ci.CreatedTS
			for _, gb := range list {
				if gb.ts > 0 {
					ts = gb.ts
					break
				}
			}
			if ts > 0 {
				mName := model
				if mName == "" {
					mName = "cursor-agent"
				}
				events = append(events, CachedEvent{
					Source:    SourceCursor,
					ConvKey:   convKey,
					Timestamp: ts,
					Model:     mName,
					Input:     pendingUserTok,
				})
				emitted++
			}
		}

		if emitted > 0 {
			title := ci.Name
			if title == "" {
				title = truncateRunes(firstUser, 80)
			}
			metas = append(metas, SessionMeta{
				ConvKey:    convKey,
				SessionID:  cid,
				Title:      title,
				Preview:    firstUser,
				CWD:        cwd,
				SourcePath: dbPath,
			})
		}
	}

	return events, metas, decodeErrs
}

func parseCursorChatStoreDB(dbPath string) ([]CachedEvent, []SessionMeta, int) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, nil, 0
	}
	defer db.Close()

	var agentID, title, cwd string
	var createdTS int64

	// Check sibling meta.json
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(dbPath), "meta.json")); err == nil {
		var mj struct {
			CreatedAtMs int64  `json:"createdAtMs"`
			UpdatedAtMs int64  `json:"updatedAtMs"`
			CWD         string `json:"cwd"`
		}
		if json.Unmarshal(raw, &mj) == nil {
			cwd = strings.TrimSpace(mj.CWD)
			createdTS = normalizeEpochSec(mj.UpdatedAtMs)
			if createdTS == 0 {
				createdTS = normalizeEpochSec(mj.CreatedAtMs)
			}
		}
	}

	// Read meta table (hex-encoded JSON)
	mRows, err := db.Query(`SELECT value FROM meta LIMIT 4`)
	if err == nil {
		for mRows.Next() {
			var hexVal string
			if mRows.Scan(&hexVal) != nil {
				continue
			}
			dec, dErr := hex.DecodeString(strings.TrimSpace(hexVal))
			if dErr != nil {
				continue
			}
			var mm struct {
				AgentID   string `json:"agentId"`
				Name      string `json:"name"`
				CreatedAt int64  `json:"createdAt"`
			}
			if json.Unmarshal(dec, &mm) == nil {
				if mm.AgentID != "" {
					agentID = mm.AgentID
				}
				if mm.Name != "" && mm.Name != "New Agent" {
					title = mm.Name
				}
				if createdTS == 0 {
					createdTS = normalizeEpochSec(mm.CreatedAt)
				}
			}
		}
		_ = mRows.Close()
	}

	if agentID == "" {
		agentID = filepath.Base(filepath.Dir(dbPath))
	}
	if createdTS == 0 {
		if info, err := os.Stat(dbPath); err == nil {
			createdTS = info.ModTime().Unix()
		}
	}

	bRows, err := db.Query(`SELECT data FROM blobs`)
	if err != nil {
		return nil, nil, 0
	}
	var userTok, asstTok int64
	var firstUser string
	turns := 0
	for bRows.Next() {
		var raw []byte
		if bRows.Scan(&raw) != nil {
			continue
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		txt := extractContentText(msg.Content)
		if txt == "" {
			continue
		}
		switch msg.Role {
		case "user":
			if cwd == "" {
				if idx := strings.Index(txt, "Workspace Path: "); idx >= 0 {
					rest := txt[idx+len("Workspace Path: "):]
					if nl := strings.IndexByte(rest, '\n'); nl > 0 {
						cwd = strings.TrimSpace(rest[:nl])
					}
				}
			}
			clean := stripCursorUserTags(txt)
			if firstUser == "" && clean != "" {
				firstUser = truncateRunes(collapseWhitespace(clean), 240)
			}
			userTok += estimateTextTokens(clean)
			turns++
		case "assistant":
			asstTok += estimateTextTokens(txt)
			turns++
		}
	}
	_ = bRows.Close()

	if turns == 0 || (userTok == 0 && asstTok == 0) {
		return nil, nil, 0
	}
	convKey := "cursor:chat-" + agentID
	if title == "" {
		title = truncateRunes(firstUser, 80)
	}
	evts := []CachedEvent{{
		Source:    SourceCursor,
		ConvKey:   convKey,
		Timestamp: createdTS,
		Model:     "cursor-cli",
		Input:     userTok,
		Output:    asstTok,
	}}
	metas := []SessionMeta{{
		ConvKey:    convKey,
		SessionID:  agentID,
		Title:      title,
		Preview:    firstUser,
		CWD:        cwd,
		SourcePath: dbPath,
	}}
	return evts, metas, 0
}

func stripCursorUserTags(s string) string {
	if idx := strings.Index(s, "<user_query>"); idx >= 0 {
		rest := s[idx+len("<user_query>"):]
		if end := strings.Index(rest, "</user_query>"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	if strings.HasPrefix(s, "<user_info>") {
		if end := strings.Index(s, "</user_info>"); end >= 0 {
			return strings.TrimSpace(s[end+len("</user_info>"):])
		}
		return ""
	}
	return strings.TrimSpace(s)
}

func extractCursorBodies(dbPath, sessionID string) (string, string) {
	if strings.HasSuffix(dbPath, "store.db") {
		return extractCursorStoreBodies(dbPath)
	}
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return "", ""
	}
	defer db.Close()
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key LIKE ?`, "bubbleId:"+sessionID+":%")
	if err != nil {
		return "", ""
	}
	defer rows.Close()
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for rows.Next() {
		var k string
		var raw []byte
		if rows.Scan(&k, &raw) != nil || strings.Contains(strings.TrimPrefix(k, "bubbleId:"), "/") {
			continue
		}
		var rec cursorBubbleRecord
		if json.Unmarshal(raw, &rec) != nil || strings.TrimSpace(rec.Text) == "" {
			continue
		}
		if rec.Type == 1 {
			uBuf.Add(rec.Text)
		} else if rec.Type == 2 {
			aBuf.Add(rec.Text)
		}
	}
	return uBuf.String(), aBuf.String()
}

func extractCursorStoreBodies(dbPath string) (string, string) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return "", ""
	}
	defer db.Close()
	rows, err := db.Query(`SELECT data FROM blobs`)
	if err != nil {
		return "", ""
	}
	defer rows.Close()
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for rows.Next() {
		var raw []byte
		if rows.Scan(&raw) != nil {
			continue
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		txt := extractContentText(msg.Content)
		if msg.Role == "user" {
			uBuf.Add(stripCursorUserTags(txt))
		} else if msg.Role == "assistant" {
			aBuf.Add(txt)
		}
	}
	return uBuf.String(), aBuf.String()
}

func loadCursorPreview(dbPath, sessionID string, maxTurns int) ([]PreviewTurn, error) {
	if strings.HasSuffix(dbPath, "store.db") {
		db, err := openReadOnlySQLite(dbPath)
		if err != nil {
			return nil, err
		}
		defer db.Close()
		rows, err := db.Query(`SELECT data FROM blobs`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var turns []PreviewTurn
		for rows.Next() && len(turns) < maxTurns {
			var raw []byte
			if rows.Scan(&raw) != nil {
				continue
			}
			raw = bytes.TrimSpace(raw)
			if len(raw) == 0 || raw[0] != '{' {
				continue
			}
			var msg struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg.Role != "user" && msg.Role != "assistant" {
				continue
			}
			txt := extractContentText(msg.Content)
			if msg.Role == "user" {
				txt = stripCursorUserTags(txt)
			}
			txt = collapseWhitespace(txt)
			if txt != "" {
				turns = append(turns, PreviewTurn{Role: msg.Role, Text: truncateRunes(txt, 420)})
			}
		}
		return turns, nil
	}

	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key LIKE ?`, "bubbleId:"+sessionID+":%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type item struct {
		ts   int64
		role string
		text string
	}
	var items []item
	for rows.Next() {
		var k string
		var raw []byte
		if rows.Scan(&k, &raw) != nil || strings.Contains(strings.TrimPrefix(k, "bubbleId:"), "/") {
			continue
		}
		var rec cursorBubbleRecord
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		txt := collapseWhitespace(rec.Text)
		if txt == "" {
			continue
		}
		role := "assistant"
		if rec.Type == 1 {
			role = "user"
		}
		ts := normalizeEpochSec(rec.CompletedMs)
		if ts == 0 {
			ts = parseTimestampSec(rec.CreatedAt)
		}
		items = append(items, item{ts: ts, role: role, text: txt})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ts < items[j].ts })
	var turns []PreviewTurn
	for _, it := range items {
		turns = append(turns, PreviewTurn{Role: it.role, Text: truncateRunes(it.text, 420)})
		if len(turns) >= maxTurns {
			break
		}
	}
	return turns, nil
}

// ============================= GITHUB COPILOT CHAT =============================

// DefaultCopilotDirs returns VS Code & VS Code Insiders workspaceStorage directories.
func DefaultCopilotDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	candidates := []string{
		filepath.Join(home, "Library", "Application Support", "Code", "User", "workspaceStorage"),
		filepath.Join(home, "Library", "Application Support", "Code - Insiders", "User", "workspaceStorage"),
		filepath.Join(home, ".config", "Code", "User", "workspaceStorage"),
		filepath.Join(home, ".config", "Code - Insiders", "User", "workspaceStorage"),
	}
	var out []string
	for _, d := range candidates {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func scanCopilot(wsRoots []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	var files []piSessionFile
	for _, root := range wsRoots {
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			chatDir := filepath.Join(root, ent.Name(), "chatSessions")
			cEnts, err := os.ReadDir(chatDir)
			if err != nil {
				continue
			}
			for _, ce := range cEnts {
				if ce.IsDir() {
					continue
				}
				name := ce.Name()
				if !strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".json") {
					continue
				}
				info, err := ce.Info()
				if err != nil || info.Size() <= 0 {
					continue
				}
				p := filepath.Join(chatDir, name)
				files = append(files, piSessionFile{
					Path: p,
					Stamp: dbStamp{
						DBMtimeNano: info.ModTime().UnixNano(),
						DBSize:      info.Size(),
					},
				})
			}
		}
	}

	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(SourceCopilot, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}

	out.Summaries = make([]*fileSummary, 0, len(files))
	seen := make(map[string]struct{}, len(files))

	for _, sf := range files {
		seen[sf.Path] = struct{}{}
		if entry, ok := cached[sf.Path]; ok && entry.Stamp == sf.Stamp {
			out.Summaries = append(out.Summaries, entry)
			continue
		}
		evts, meta, err := parseCopilotSession(sf.Path)
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(SourceCopilot, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    SourceCopilot,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}

	out.Deletes = collectDeletedPaths(SourceCopilot, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type copilotParsedSession struct {
	SessionID    string
	Title        string
	CWD          string
	CreationDate int64
	Requests     []*copilotReq
}

type copilotReq struct {
	RequestID  string
	Timestamp  int64
	Model      string
	UserText   string
	RespText   string
	DurationMs int64
	InputTok   int64
	OutputTok  int64
}

func readCopilotWorkspaceCWD(chatFilePath string) string {
	wsJSON := filepath.Join(filepath.Dir(filepath.Dir(chatFilePath)), "workspace.json")
	raw, err := os.ReadFile(wsJSON)
	if err != nil {
		return ""
	}
	var w struct {
		Folder string `json:"folder"`
	}
	if json.Unmarshal(raw, &w) == nil {
		return fileURIToPath(w.Folder)
	}
	return ""
}

func parseCopilotModel(details, modelID string) string {
	details = strings.TrimSpace(details)
	if details != "" {
		if idx := strings.Index(details, "•"); idx > 0 {
			details = strings.TrimSpace(details[:idx])
		}
		if details != "" && !strings.EqualFold(details, "GitHub Copilot") {
			return details
		}
	}
	m := strings.TrimSpace(modelID)
	m = strings.TrimPrefix(m, "copilot/")
	if m == "" || m == "auto" {
		return "copilot"
	}
	return m
}

func extractCopilotResponseText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var parts []struct {
		Kind  string          `json:"kind"`
		Value json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Kind == "toolInvocationSerialized" {
			continue
		}
		v := bytes.TrimSpace(p.Value)
		if len(v) > 0 && v[0] == '"' {
			var s string
			if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(strings.TrimSpace(s))
			}
		}
	}
	return b.String()
}

type rawCopilotResult struct {
	Details string `json:"details"`
	Timings struct {
		TotalElapsed int64 `json:"totalElapsed"`
	} `json:"timings"`
	Usage *struct {
		PromptTokens     int64 `json:"promptTokens"`
		CompletionTokens int64 `json:"completionTokens"`
		InputTokens      int64 `json:"inputTokens"`
		OutputTokens     int64 `json:"outputTokens"`
	} `json:"usage"`
	Metadata struct {
		PromptTokens int64 `json:"promptTokens"`
		OutputTokens int64 `json:"outputTokens"`
		Usage        *struct {
			PromptTokens     int64 `json:"promptTokens"`
			CompletionTokens int64 `json:"completionTokens"`
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
		} `json:"usage"`
	} `json:"metadata"`
}

func applyCopilotResult(req *copilotReq, res rawCopilotResult) {
	if res.Details != "" {
		req.Model = parseCopilotModel(res.Details, req.Model)
	}
	if res.Timings.TotalElapsed > 0 {
		req.DurationMs = res.Timings.TotalElapsed
	}
	if res.Usage != nil {
		if res.Usage.PromptTokens > 0 {
			req.InputTok = res.Usage.PromptTokens
		} else if res.Usage.InputTokens > 0 {
			req.InputTok = res.Usage.InputTokens
		}
		if res.Usage.CompletionTokens > 0 {
			req.OutputTok = res.Usage.CompletionTokens
		} else if res.Usage.OutputTokens > 0 {
			req.OutputTok = res.Usage.OutputTokens
		}
	}
	if res.Metadata.Usage != nil {
		if req.InputTok == 0 {
			req.InputTok = max(res.Metadata.Usage.PromptTokens, res.Metadata.Usage.InputTokens)
		}
		if req.OutputTok == 0 {
			req.OutputTok = max(res.Metadata.Usage.CompletionTokens, res.Metadata.Usage.OutputTokens)
		}
	}
	if req.InputTok == 0 && res.Metadata.PromptTokens > 0 {
		req.InputTok = res.Metadata.PromptTokens
	}
	if req.OutputTok == 0 && res.Metadata.OutputTokens > 0 {
		req.OutputTok = res.Metadata.OutputTokens
	}
}

type rawCopilotReqObj struct {
	RequestID string `json:"requestId"`
	Timestamp int64  `json:"timestamp"`
	ModelID   string `json:"modelId"`
	Message   struct {
		Text string `json:"text"`
	} `json:"message"`
	Response   json.RawMessage   `json:"response"`
	Result     *rawCopilotResult `json:"result"`
	ModelState struct {
		CompletedAt int64 `json:"completedAt"`
	} `json:"modelState"`
}

func buildCopilotReq(rr rawCopilotReqObj, fallbackTS int64) *copilotReq {
	ts := normalizeEpochSec(rr.ModelState.CompletedAt)
	if ts == 0 {
		ts = normalizeEpochSec(rr.Timestamp)
	}
	if ts == 0 {
		ts = fallbackTS
	}
	req := &copilotReq{
		RequestID: rr.RequestID,
		Timestamp: ts,
		Model:     parseCopilotModel("", rr.ModelID),
		UserText:  strings.TrimSpace(rr.Message.Text),
		RespText:  extractCopilotResponseText(rr.Response),
	}
	if rr.Result != nil {
		applyCopilotResult(req, *rr.Result)
	}
	return req
}

func loadCopilotFile(path string) (copilotParsedSession, error) {
	var out copilotParsedSession
	out.CWD = readCopilotWorkspaceCWD(path)

	parseRoot := func(raw []byte) {
		var root struct {
			SessionID    string             `json:"sessionId"`
			CustomTitle  string             `json:"customTitle"`
			CreationDate int64              `json:"creationDate"`
			Requests     []rawCopilotReqObj `json:"requests"`
		}
		if json.Unmarshal(raw, &root) != nil {
			return
		}
		out.SessionID = root.SessionID
		out.Title = strings.TrimSpace(root.CustomTitle)
		out.CreationDate = normalizeEpochSec(root.CreationDate)
		for _, rr := range root.Requests {
			out.Requests = append(out.Requests, buildCopilotReq(rr, out.CreationDate))
		}
	}

	if strings.HasSuffix(path, ".json") {
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return out, rErr
		}
		parseRoot(raw)
		return out, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var env struct {
			Kind int             `json:"kind"`
			K    []any           `json:"k"`
			V    json.RawMessage `json:"v"`
		}
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.Kind == 0 && len(env.K) == 0 {
			parseRoot(env.V)
			continue
		}
		if len(env.K) == 1 {
			k0, _ := env.K[0].(string)
			switch k0 {
			case "customTitle":
				var t string
				if json.Unmarshal(env.V, &t) == nil && strings.TrimSpace(t) != "" {
					out.Title = strings.TrimSpace(t)
				}
			case "requests":
				var added []rawCopilotReqObj
				if json.Unmarshal(env.V, &added) == nil {
					for _, rr := range added {
						out.Requests = append(out.Requests, buildCopilotReq(rr, out.CreationDate))
					}
				}
			}
			continue
		}
		if len(env.K) >= 3 {
			k0, _ := env.K[0].(string)
			idxF, okIdx := env.K[1].(float64)
			field, _ := env.K[2].(string)
			idx := int(idxF)
			if k0 == "requests" && okIdx && idx >= 0 && idx < len(out.Requests) {
				req := out.Requests[idx]
				switch field {
				case "response":
					if txt := extractCopilotResponseText(env.V); txt != "" {
						if req.RespText != "" {
							req.RespText += "\n"
						}
						req.RespText += txt
					}
				case "result":
					var res rawCopilotResult
					if json.Unmarshal(env.V, &res) == nil {
						applyCopilotResult(req, res)
					}
				case "modelState":
					var ms struct {
						CompletedAt int64 `json:"completedAt"`
					}
					if json.Unmarshal(env.V, &ms) == nil && ms.CompletedAt > 0 {
						req.Timestamp = normalizeEpochSec(ms.CompletedAt)
					}
				}
			}
		}
	}
	if out.SessionID == "" {
		base := filepath.Base(path)
		out.SessionID = strings.TrimSuffix(strings.TrimSuffix(base, ".jsonl"), ".json")
	}
	return out, sc.Err()
}

func parseCopilotSession(path string) ([]CachedEvent, SessionMeta, error) {
	sess, err := loadCopilotFile(path)
	if err != nil && len(sess.Requests) == 0 {
		return nil, SessionMeta{}, err
	}
	convKey := "copilot:" + sess.SessionID
	var events []CachedEvent
	firstUser := ""

	for _, r := range sess.Requests {
		if firstUser == "" && r.UserText != "" {
			firstUser = truncateRunes(collapseWhitespace(r.UserText), 240)
		}
		inTok := r.InputTok
		outTok := r.OutputTok
		if inTok == 0 && outTok == 0 {
			inTok = estimateTextTokens(r.UserText)
			outTok = estimateTextTokens(r.RespText)
		}
		if inTok == 0 && outTok == 0 {
			continue
		}
		ts := r.Timestamp
		if ts == 0 {
			ts = sess.CreationDate
		}
		if ts == 0 {
			continue
		}
		events = append(events, CachedEvent{
			Source:     SourceCopilot,
			ConvKey:    convKey,
			ReqID:      r.RequestID,
			Timestamp:  ts,
			Model:      r.Model,
			Input:      inTok,
			Output:     outTok,
			DurationMs: r.DurationMs,
		})
	}
	if len(events) == 0 {
		return nil, SessionMeta{}, nil
	}
	title := sess.Title
	if title == "" {
		title = truncateRunes(firstUser, 80)
	}
	meta := SessionMeta{
		ConvKey:    convKey,
		SessionID:  sess.SessionID,
		Title:      title,
		Preview:    firstUser,
		CWD:        sess.CWD,
		SourcePath: path,
	}
	return events, meta, nil
}

func extractCopilotBodies(path string) (string, string) {
	sess, err := loadCopilotFile(path)
	if err != nil && len(sess.Requests) == 0 {
		return "", ""
	}
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for _, r := range sess.Requests {
		uBuf.Add(r.UserText)
		aBuf.Add(r.RespText)
	}
	return uBuf.String(), aBuf.String()
}

func loadCopilotPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	sess, err := loadCopilotFile(path)
	if err != nil && len(sess.Requests) == 0 {
		return nil, err
	}
	var turns []PreviewTurn
	for _, r := range sess.Requests {
		if u := collapseWhitespace(r.UserText); u != "" {
			turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(u, 420)})
			if len(turns) >= maxTurns {
				break
			}
		}
		if a := collapseWhitespace(r.RespText); a != "" {
			turns = append(turns, PreviewTurn{Role: "assistant", Text: truncateRunes(a, 420)})
			if len(turns) >= maxTurns {
				break
			}
		}
	}
	return turns, nil
}

// ============================= ZED AGENT =============================

// DefaultZedDB returns ~/Library/Application Support/Zed/threads/threads.db if present.
func DefaultZedDB() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	candidates := []string{
		filepath.Join(home, "Library", "Application Support", "Zed", "threads", "threads.db"),
		filepath.Join(home, ".local", "share", "zed", "threads", "threads.db"),
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func scanZed(dbPath string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	if dbPath == "" {
		out.Deletes = collectDeletedPaths(SourceZed, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}
	st, ok := statDB(dbPath)
	if !ok {
		out.Deletes = collectDeletedPaths(SourceZed, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}
	seen := map[string]struct{}{dbPath: {}}
	out.Deletes = collectDeletedPaths(SourceZed, cached, seen)
	if entry, found := cached[dbPath]; found && entry.Stamp == st {
		out.Summaries = []*fileSummary{entry}
		out.Dirty = len(out.Deletes) > 0
		return out
	}
	evts, metas, errs := parseZedDB(dbPath)
	fs, reqHashes := buildFileSummary(SourceZed, dbPath, st, errs, evts, metas)
	var rawEvs []CachedEvent
	if len(reqHashes) > 0 {
		rawEvs = evts
	}
	out.Summaries = []*fileSummary{fs}
	out.Upserts = []cacheUpsert{{
		Source:    SourceZed,
		Path:      dbPath,
		Summary:   fs,
		ReqHashes: reqHashes,
		RawEvents: rawEvs,
	}}
	out.Dirty = true
	return out
}

type zedTokenUsage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
}

type zedThreadPayload struct {
	Title string `json:"title"`
	Model struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"model"`
	Cumulative zedTokenUsage            `json:"cumulative_token_usage"`
	Requests   map[string]zedTokenUsage `json:"request_token_usage"`
	Messages   []json.RawMessage        `json:"messages"`
}

func decodeZedBlob(dtype string, data []byte) ([]byte, error) {
	if dtype == "zstd" {
		dec, err := getZstdDecoder(nil)
		if err != nil {
			return nil, err
		}
		defer putZstdDecoder(dec)
		return dec.DecodeAll(data, nil)
	}
	return data, nil
}

func extractZedMessageTurns(msgs []json.RawMessage) []PreviewTurn {
	var turns []PreviewTurn
	for _, raw := range msgs {
		var env map[string]json.RawMessage
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		if uRaw, ok := env["User"]; ok {
			var u struct {
				Content []struct {
					Text string `json:"Text"`
				} `json:"content"`
			}
			if json.Unmarshal(uRaw, &u) == nil {
				var parts []string
				for _, c := range u.Content {
					if t := strings.TrimSpace(c.Text); t != "" {
						parts = append(parts, t)
					}
				}
				if len(parts) > 0 {
					turns = append(turns, PreviewTurn{Role: "user", Text: strings.Join(parts, "\n")})
				}
			}
		} else if aRaw, ok := env["Agent"]; ok {
			var a struct {
				Content []struct {
					Text string `json:"Text"`
				} `json:"content"`
			}
			if json.Unmarshal(aRaw, &a) == nil {
				var parts []string
				for _, c := range a.Content {
					if t := strings.TrimSpace(c.Text); t != "" {
						parts = append(parts, t)
					}
				}
				if len(parts) > 0 {
					turns = append(turns, PreviewTurn{Role: "assistant", Text: strings.Join(parts, "\n")})
				}
			}
		}
	}
	return turns
}

func parseZedDB(dbPath string) ([]CachedEvent, []SessionMeta, int) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, nil, 0
	}
	defer db.Close()

	rows, err := db.Query(`SELECT id, coalesce(summary, ''), coalesce(updated_at, ''), coalesce(created_at, ''), coalesce(folder_paths, ''), coalesce(data_type, ''), data FROM threads`)
	if err != nil {
		return nil, nil, 0
	}
	defer rows.Close()

	var events []CachedEvent
	var metas []SessionMeta
	decodeErrs := 0

	for rows.Next() {
		var id, summary, updatedAt, createdAt, folderPaths, dtype string
		var blob []byte
		if rows.Scan(&id, &summary, &updatedAt, &createdAt, &folderPaths, &dtype, &blob) != nil {
			continue
		}
		raw, err := decodeZedBlob(dtype, blob)
		if err != nil {
			decodeErrs++
			continue
		}
		var pl zedThreadPayload
		if err := json.Unmarshal(raw, &pl); err != nil {
			decodeErrs++
			continue
		}
		ts := parseTimestampSec(updatedAt)
		if ts == 0 {
			ts = parseTimestampSec(createdAt)
		}
		if ts == 0 {
			continue
		}
		model := strings.TrimSpace(pl.Model.Model)
		if model == "" {
			model = "zed-agent"
		}
		turns := extractZedMessageTurns(pl.Messages)
		firstUser := ""
		var estIn, estOut int64
		for _, t := range turns {
			if t.Role == "user" {
				if firstUser == "" {
					firstUser = truncateRunes(collapseWhitespace(t.Text), 240)
				}
				estIn += estimateTextTokens(t.Text)
			} else {
				estOut += estimateTextTokens(t.Text)
			}
		}

		convKey := "zed:" + id
		emitted := 0
		if len(pl.Requests) > 0 {
			reqIDs := make([]string, 0, len(pl.Requests))
			for rk := range pl.Requests {
				reqIDs = append(reqIDs, rk)
			}
			sort.Strings(reqIDs)
			for _, rk := range reqIDs {
				u := pl.Requests[rk]
				if u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheCreationTokens == 0 {
					continue
				}
				events = append(events, CachedEvent{
					Source:     SourceZed,
					ConvKey:    convKey,
					ReqID:      rk,
					Timestamp:  ts,
					Model:      model,
					Input:      u.InputTokens,
					Output:     u.OutputTokens,
					CacheRead:  u.CacheReadTokens,
					CacheWrite: u.CacheCreationTokens,
				})
				emitted++
			}
		}
		if emitted == 0 && pl.Cumulative.InputTokens+pl.Cumulative.OutputTokens+pl.Cumulative.CacheReadTokens+pl.Cumulative.CacheCreationTokens > 0 {
			events = append(events, CachedEvent{
				Source:     SourceZed,
				ConvKey:    convKey,
				Timestamp:  ts,
				Model:      model,
				Input:      pl.Cumulative.InputTokens,
				Output:     pl.Cumulative.OutputTokens,
				CacheRead:  pl.Cumulative.CacheReadTokens,
				CacheWrite: pl.Cumulative.CacheCreationTokens,
			})
			emitted++
		}
		if emitted == 0 && (estIn > 0 || estOut > 0) {
			events = append(events, CachedEvent{
				Source:    SourceZed,
				ConvKey:   convKey,
				Timestamp: ts,
				Model:     model,
				Input:     estIn,
				Output:    estOut,
			})
			emitted++
		}
		if emitted > 0 {
			title := strings.TrimSpace(summary)
			if title == "" {
				title = strings.TrimSpace(pl.Title)
			}
			if title == "" {
				title = truncateRunes(firstUser, 80)
			}
			cwd := strings.TrimSpace(folderPaths)
			if nl := strings.IndexAny(cwd, "\n,"); nl > 0 {
				cwd = strings.TrimSpace(cwd[:nl])
			}
			metas = append(metas, SessionMeta{
				ConvKey:    convKey,
				SessionID:  id,
				Title:      title,
				Preview:    firstUser,
				CWD:        cwd,
				SourcePath: dbPath,
			})
		}
	}
	return events, metas, decodeErrs
}

func extractZedBodies(dbPath, sessionID string) (string, string) {
	turns, _ := loadZedPreview(dbPath, sessionID, 400)
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for _, t := range turns {
		if t.Role == "user" {
			uBuf.Add(t.Text)
		} else {
			aBuf.Add(t.Text)
		}
	}
	return uBuf.String(), aBuf.String()
}

func loadZedPreview(dbPath, sessionID string, maxTurns int) ([]PreviewTurn, error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var dtype string
	var blob []byte
	if err := db.QueryRow(`SELECT coalesce(data_type, ''), data FROM threads WHERE id = ? LIMIT 1`, sessionID).Scan(&dtype, &blob); err != nil {
		return nil, err
	}
	raw, err := decodeZedBlob(dtype, blob)
	if err != nil {
		return nil, err
	}
	var pl zedThreadPayload
	if err := json.Unmarshal(raw, &pl); err != nil {
		return nil, err
	}
	turns := extractZedMessageTurns(pl.Messages)
	if len(turns) > maxTurns {
		turns = turns[:maxTurns]
	}
	for i := range turns {
		turns[i].Text = truncateRunes(collapseWhitespace(turns[i].Text), 420)
	}
	return turns, nil
}

// unused utf8 reference guard
var _ = utf8.RuneCountInString
