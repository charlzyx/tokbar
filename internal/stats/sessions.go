package stats

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// SessionMeta stores searchable human-readable metadata for a single conversation.
type SessionMeta struct {
	ConvKey    string
	SessionID  string
	Title      string
	Preview    string
	CWD        string
	SourcePath string
}

// SessionInfo represents one aggregated local agent session across any supported tool.
type SessionInfo struct {
	ConvKey         string
	Source          SourceKey
	SessionID       string
	Title           string
	Preview         string
	CWD             string
	SourcePath      string
	SourceMtimeNano int64
	SourceSize      int64
	Model           string
	Responses       int
	Input           int64
	Output          int64
	CacheRead       int64
	CacheWrite      int64
	TotalOnly       int64
	TotalTokens     int64
	FirstTS         int64
	LastTS          int64
}

// PreviewTurn is one conversational message shown in on-demand session preview.
type PreviewTurn struct {
	Role string
	Text string
}

var cachedHomeDir = func() string {
	h, _ := os.UserHomeDir()
	return h
}()

// DisplayTitle returns the best concise title for UI lists.
func (s SessionInfo) DisplayTitle() string {
	if t := collapseWhitespace(s.Title); t != "" {
		return truncateRunes(t, 76)
	}
	if p := collapseWhitespace(s.Preview); p != "" {
		return truncateRunes(p, 76)
	}
	if c := s.ShortCWD(); c != "" {
		return c
	}
	if s.SessionID != "" {
		return truncateRunes(s.SessionID, 40)
	}
	return truncateRunes(s.ConvKey, 40)
}

// ShortCWD formats CWD with ~ replacing the user's home directory.
func (s SessionInfo) ShortCWD() string {
	c := strings.TrimSpace(s.CWD)
	if c == "" {
		return ""
	}
	if cachedHomeDir != "" && (c == cachedHomeDir || strings.HasPrefix(c, cachedHomeDir+string(filepath.Separator))) {
		if c == cachedHomeDir {
			return "~"
		}
		return "~" + c[len(cachedHomeDir):]
	}
	return c
}

// CacheHitRate returns cached prompt percentage (0..100) for this session.
func (s SessionInfo) CacheHitRate() float64 {
	denom := s.Input + s.CacheRead
	if denom <= 0 {
		return 0
	}
	return float64(s.CacheRead) / float64(denom) * 100
}

// ResumeCommand returns a copy-ready CLI command to resume or inspect the session.
func (s SessionInfo) ResumeCommand() string {
	sid := strings.TrimSpace(s.SessionID)
	if sid == "" {
		return ""
	}
	var cmd string
	switch s.Source {
	case SourceAgy:
		return "agy --conversation " + shellQuote(sid)
	case SourceCodex:
		cmd = "codex resume " + shellQuote(sid)
	case SourceOMP:
		cmd = "omp --resume " + shellQuote(sid)
	case SourcePi:
		cmd = "pi --session " + shellQuote(sid)
	case SourceClaude:
		cmd = "claude --resume " + shellQuote(sid)
	case SourceOpenCode:
		cmd = "opencode --session " + shellQuote(sid)
	case SourceCursor:
		cmd = "cursor ."
	case SourceCopilot, SourceCline, SourceRoo:
		cmd = "code ."
	case SourceZed:
		cmd = "zed ."
	case SourceGemini:
		cmd = "gemini --resume " + shellQuote(sid)
	case SourceQwen:
		cmd = "qwen --resume " + shellQuote(sid)
	case SourceDroid:
		cmd = "droid --resume " + shellQuote(sid)
	case SourceAmp:
		cmd = "amp threads continue " + shellQuote(sid)
	default:
		return sid
	}
	if cwd := strings.TrimSpace(s.CWD); cwd != "" {
		return "cd " + shellQuote(cwd) + " && " + cmd
	}
	return cmd
}

// SearchSessions filters sessions by source and case-insensitive whitespace-separated query tokens.
func SearchSessions(sessions []SessionInfo, source SourceKey, query string, sortByTokens bool) []SessionInfo {
	q := strings.ToLower(strings.TrimSpace(query))
	var terms []string
	if q != "" {
		terms = strings.Fields(q)
	}

	out := make([]SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		if source != "" && source != SourceAll && s.Source != source {
			continue
		}
		if len(terms) > 0 && !sessionMatchesTerms(s, terms) {
			continue
		}
		out = append(out, s)
	}

	sort.Slice(out, func(i, j int) bool {
		if sortByTokens {
			if out[i].TotalTokens != out[j].TotalTokens {
				return out[i].TotalTokens > out[j].TotalTokens
			}
			if out[i].LastTS != out[j].LastTS {
				return out[i].LastTS > out[j].LastTS
			}
			return out[i].ConvKey < out[j].ConvKey
		}
		if out[i].LastTS != out[j].LastTS {
			return out[i].LastTS > out[j].LastTS
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].ConvKey < out[j].ConvKey
	})

	return out
}

func sessionMatchesTerms(s SessionInfo, terms []string) bool {
	haystack := strings.ToLower(strings.Join([]string{
		s.Title,
		s.Preview,
		s.CWD,
		s.Model,
		s.SessionID,
		string(s.Source),
	}, "\n"))
	for _, t := range terms {
		if !strings.Contains(haystack, t) {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("@%+=:,./_-", rune(c))) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func collapseWhitespace(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
				if !inSpace {
					inSpace = true
				}
			} else {
				if inSpace && b.Len() > 0 {
					b.WriteByte(' ')
				}
				inSpace = false
				b.WriteByte(c)
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			if !inSpace {
				inSpace = true
			}
		} else {
			if inSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			inSpace = false
			b.WriteString(s[i : i+sz])
		}
		i += sz
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func extractContentText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if raw[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &parts) == nil {
			var texts []string
			for _, p := range parts {
				if (p.Type == "" || p.Type == "text" || p.Type == "input_text" || p.Type == "output_text") && strings.TrimSpace(p.Text) != "" {
					texts = append(texts, strings.TrimSpace(p.Text))
				}
			}
			return strings.Join(texts, "\n")
		}
	}
	return ""
}

func deriveSessionIDFromConvKey(src SourceKey, convKey string) (sessionID string, sourcePath string) {
	prefix := string(src) + ":"
	rest := strings.TrimPrefix(convKey, prefix)
	if rest == convKey {
		if idx := strings.IndexByte(convKey, ':'); idx >= 0 {
			rest = convKey[idx+1:]
		}
	}
	switch src {
	case SourceAgy:
		sourcePath = rest
		base := filepath.Base(rest)
		sessionID = strings.TrimSuffix(base, ".db")
	default:
		sessionID = rest
	}
	return sessionID, sourcePath
}

type cachedAgySummary struct {
	stamp   dbStamp
	entries map[string]SessionMeta
}

var (
	agySummaryCacheMu sync.Mutex
	agySummaryCache   = map[string]cachedAgySummary{}
)

func readAgySummaries(agyDirs []string) (map[string]SessionMeta, string) {
	out := make(map[string]SessionMeta)
	seenDB := make(map[string]struct{})
	var stampParts []string
	for _, dir := range agyDirs {
		if dir == "" {
			continue
		}
		// Prefer sibling conversation_summaries.db (e.g. ~/.gemini/antigravity/conversation_summaries.db),
		// fallback to inside dir itself for custom test dirs.
		candidates := []string{
			filepath.Join(filepath.Dir(dir), "conversation_summaries.db"),
			filepath.Join(dir, "conversation_summaries.db"),
		}
		for _, dbPath := range candidates {
			if _, ok := seenDB[dbPath]; ok {
				continue
			}
			seenDB[dbPath] = struct{}{}
			st, ok := statDB(dbPath)
			if !ok {
				continue
			}
			stampParts = append(stampParts, fmt.Sprintf("%s:%d:%d:%d:%d", dbPath, st.DBMtimeNano, st.DBSize, st.WALMtimeNano, st.WALSize))
			agySummaryCacheMu.Lock()
			cached, hit := agySummaryCache[dbPath]
			agySummaryCacheMu.Unlock()
			if hit && cached.stamp == st {
				for k, v := range cached.entries {
					out[k] = v
				}
				continue
			}
			fresh := make(map[string]SessionMeta)
			readOneAgySummaryDB(dbPath, fresh)
			agySummaryCacheMu.Lock()
			agySummaryCache[dbPath] = cachedAgySummary{stamp: st, entries: fresh}
			agySummaryCacheMu.Unlock()
			for k, v := range fresh {
				out[k] = v
			}
		}
	}
	return out, strings.Join(stampParts, "|")
}

func readOneAgySummaryDB(dbPath string, out map[string]SessionMeta) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query(`SELECT conversation_id, coalesce(title, ''), coalesce(preview, ''), coalesce(workspace_uris, '') FROM conversation_summaries`)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var cid, title, preview, urisRaw string
		if err := rows.Scan(&cid, &title, &preview, &urisRaw); err != nil {
			continue
		}
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		out["agy-id:"+cid] = SessionMeta{
			SessionID: cid,
			Title:     strings.TrimSpace(title),
			Preview:   strings.TrimSpace(preview),
			CWD:       parseWorkspaceURIs(urisRaw),
		}
	}
}

func parseWorkspaceURIs(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return ""
	}
	var uris []string
	if strings.HasPrefix(raw, "[") {
		_ = json.Unmarshal([]byte(raw), &uris)
	} else {
		uris = []string{raw}
	}
	for _, u := range uris {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if strings.HasPrefix(u, "file://") {
			u = strings.TrimPrefix(u, "file://")
			if decoded, err := url.PathUnescape(u); err == nil {
				u = decoded
			}
		}
		if u != "" {
			return u
		}
	}
	return ""
}

// LoadSessionPreview loads up to maxTurns user/assistant conversation excerpts for one session on demand.
func LoadSessionPreview(s SessionInfo, maxTurns int) ([]PreviewTurn, error) {
	if maxTurns <= 0 {
		maxTurns = 8
	}
	var turns []PreviewTurn
	var err error

	switch s.Source {
	case SourceAgy:
		turns, err = loadAgyPreview(s, maxTurns)
	case SourceOMP, SourcePi:
		turns, err = loadPiPreview(s.SourcePath, maxTurns)
	case SourceClaude:
		turns, err = loadClaudePreview(s.SourcePath, maxTurns)
	case SourceCodex:
		turns, err = loadCodexPreview(s.SourcePath, maxTurns)
	case SourceOpenCode:
		turns, err = loadOpenCodePreview(s.SourcePath, s.SessionID, maxTurns)
	case SourceCursor:
		turns, err = loadCursorPreview(s.SourcePath, s.SessionID, maxTurns)
	case SourceCopilot:
		turns, err = loadCopilotPreview(s.SourcePath, maxTurns)
	case SourceZed:
		turns, err = loadZedPreview(s.SourcePath, s.SessionID, maxTurns)
	case SourceGemini:
		turns, err = loadGeminiPreview(s.SourcePath, maxTurns)
	case SourceCline, SourceRoo:
		turns, err = loadClinePreview(s.SourcePath, maxTurns)
	case SourceQwen, SourceDroid:
		turns, err = loadGenericJSONLPreview(s.SourcePath, maxTurns)
	case SourceAmp:
		turns, err = loadAmpPreview(s.SourcePath, maxTurns)
	}

	if len(turns) > 0 {
		return turns, err
	}
	if p := strings.TrimSpace(s.Preview); p != "" {
		return []PreviewTurn{{Role: "user", Text: truncateRunes(p, 500)}}, err
	}
	if t := strings.TrimSpace(s.Title); t != "" {
		return []PreviewTurn{{Role: "title", Text: t}}, err
	}
	return nil, err
}

func loadAgyTranscriptPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	userTag := []byte(`"USER_INPUT"`)
	plannerTag := []byte(`"PLANNER_RESPONSE"`)
	contentTag := []byte(`"content"`)

	var turns []PreviewTurn
	for len(turns) < maxTurns {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			isUser := bytes.Contains(line, userTag)
			isPlanner := !isUser && bytes.Contains(line, plannerTag) && bytes.Contains(line, contentTag)
			if isUser || isPlanner {
				var row struct {
					Type    string `json:"type"`
					Content string `json:"content"`
				}
				if json.Unmarshal(line, &row) == nil && row.Content != "" {
					switch row.Type {
					case "USER_INPUT":
						if txt := collapseWhitespace(unwrapAgyUserRequest(row.Content)); txt != "" {
							turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(txt, 360)})
						}
					case "PLANNER_RESPONSE":
						if txt := collapseWhitespace(row.Content); txt != "" {
							turns = append(turns, PreviewTurn{Role: "assistant", Text: truncateRunes(txt, 420)})
						}
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return turns, err
		}
	}
	return turns, nil
}

func loadAgyPreview(s SessionInfo, maxTurns int) ([]PreviewTurn, error) {
	if s.SourcePath == "" || s.SessionID == "" {
		return nil, nil
	}
	if trPath := agyTranscriptPath(s.SourcePath, s.SessionID); trPath != "" {
		if turns, err := loadAgyTranscriptPreview(trPath, maxTurns); err == nil && len(turns) > 0 {
			return turns, nil
		}
	}
	candidates := []string{
		filepath.Join(filepath.Dir(filepath.Dir(s.SourcePath)), "conversation_summaries.db"),
		filepath.Join(filepath.Dir(s.SourcePath), "conversation_summaries.db"),
	}
	for _, sumDB := range candidates {
		if _, err := os.Stat(sumDB); err != nil {
			continue
		}
		db, err := sql.Open("sqlite", sumDB)
		if err != nil {
			continue
		}
		_, _ = db.Exec("PRAGMA query_only = ON;")
		_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

		// Check PK in conversation_summaries first (0.1ms) before scanning unindexed conversations_fts.
		var exists int
		if db.QueryRow(`SELECT 1 FROM conversation_summaries WHERE conversation_id = ? LIMIT 1`, s.SessionID).Scan(&exists) != nil {
			_ = db.Close()
			continue
		}

		hasChunkIdx := tableHasColumn(db, "conversations_fts", "chunk_index")
		q := `SELECT 0, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts WHERE conversation_id = ?`
		if hasChunkIdx {
			q = `SELECT coalesce(chunk_index, 0), coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts WHERE conversation_id = ? AND chunk_index >= 0 ORDER BY chunk_index ASC`
		}
		rows, qErr := db.Query(q, s.SessionID)
		if qErr != nil {
			_ = db.Close()
			continue
		}
		var uParts, aParts []string
		for rows.Next() {
			var cidx int
			var uBody, aBody string
			if rows.Scan(&cidx, &uBody, &aBody) != nil {
				continue
			}
			if u := collapseWhitespace(cleanAgyUserBody(uBody)); u != "" && len(uParts) < 4 {
				uParts = append(uParts, u)
			}
			if a := collapseWhitespace(aBody); a != "" && len(aParts) < 4 {
				aParts = append(aParts, a)
			}
		}
		_ = rows.Close()
		_ = db.Close()

		var turns []PreviewTurn
		if len(uParts) > 0 {
			turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(strings.Join(uParts, " "), 420)})
		}
		if len(aParts) > 0 {
			turns = append(turns, PreviewTurn{Role: "assistant", Text: truncateRunes(strings.Join(aParts, " "), 520)})
		}
		if len(turns) > 0 {
			return turns, nil
		}
	}
	return nil, nil
}

func loadPiPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	var turns []PreviewTurn
	for len(turns) < maxTurns {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var row struct {
				Type    string `json:"type"`
				Message *struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &row) == nil && row.Type == "message" && row.Message != nil {
				role := row.Message.Role
				if role == "user" || role == "assistant" {
					if txt := collapseWhitespace(extractContentText(row.Message.Content)); txt != "" {
						turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 320)})
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return turns, err
		}
	}
	return turns, nil
}

func loadClaudePreview(path string, maxTurns int) ([]PreviewTurn, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	var turns []PreviewTurn
	for len(turns) < maxTurns {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var row struct {
				Type        string `json:"type"`
				IsMeta      bool   `json:"isMeta"`
				IsSidechain bool   `json:"isSidechain"`
				Message     *struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &row) == nil && !row.IsMeta && !row.IsSidechain && (row.Type == "user" || row.Type == "assistant") && row.Message != nil {
				if txt := collapseWhitespace(extractContentText(row.Message.Content)); txt != "" {
					turns = append(turns, PreviewTurn{Role: row.Type, Text: truncateRunes(txt, 320)})
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return turns, err
		}
	}
	return turns, nil
}

func loadCodexPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var reader io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		dec, err := getZstdDecoder(f)
		if err != nil {
			return nil, err
		}
		defer putZstdDecoder(dec)
		reader = dec
	}

	br := getBufioReader128(reader)
	defer putBufioReader128(br)
	var turns []PreviewTurn
	seenTurn := make(map[uint64]struct{}, maxTurns*2)
	addTurn := func(role, raw string) {
		txt := collapseWhitespace(raw)
		if txt == "" || isCodexSystemPreamble(txt) {
			return
		}
		h := fnv64a(role + "\x00" + txt)
		if _, dup := seenTurn[h]; dup {
			return
		}
		seenTurn[h] = struct{}{}
		turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 320)})
	}
	for len(turns) < maxTurns {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var row struct {
				Type    string `json:"type"`
				Payload *struct {
					Type    string          `json:"type"`
					Role    string          `json:"role"`
					Message string          `json:"message"`
					Content json.RawMessage `json:"content"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &row) == nil && row.Payload != nil {
				switch {
				case row.Type == "event_msg" && row.Payload.Type == "user_message":
					addTurn("user", row.Payload.Message)
				case row.Type == "event_msg" && row.Payload.Type == "agent_message":
					addTurn("assistant", row.Payload.Message)
				case row.Type == "response_item" && row.Payload.Type == "message" && (row.Payload.Role == "user" || row.Payload.Role == "assistant"):
					addTurn(row.Payload.Role, extractContentText(row.Payload.Content))
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return turns, err
		}
	}
	return turns, nil
}

func loadOpenCodePreview(dbPath, sessionID string, maxTurns int) ([]PreviewTurn, error) {
	if dbPath == "" || sessionID == "" {
		return nil, nil
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	var turns []PreviewTurn
	if rows, err := db.Query(`
		SELECT m.type, p.data
		FROM session_message m
		JOIN session_part p ON p.message_id = m.id
		WHERE m.session_id = ? AND p.type = 'text'
		ORDER BY m.time_created ASC, p.ordinal ASC
		LIMIT ?`, sessionID, maxTurns*2); err == nil {
		for rows.Next() && len(turns) < maxTurns {
			var role, dataStr string
			if err := rows.Scan(&role, &dataStr); err != nil {
				continue
			}
			var d struct {
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(dataStr), &d) == nil {
				if txt := collapseWhitespace(d.Text); txt != "" {
					turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 320)})
				}
			}
		}
		_ = rows.Close()
	}

	if len(turns) == 0 {
		if mRows, err := db.Query(`
			SELECT type, data
			FROM session_message
			WHERE session_id = ? AND type IN ('user', 'assistant')
			ORDER BY time_created ASC
			LIMIT ?`, sessionID, maxTurns*4); err == nil {
			for mRows.Next() && len(turns) < maxTurns {
				var role, dataStr string
				if mRows.Scan(&role, &dataStr) != nil {
					continue
				}
				var d struct {
					Text    string          `json:"text"`
					Content json.RawMessage `json:"content"`
				}
				if json.Unmarshal([]byte(dataStr), &d) != nil {
					continue
				}
				txt := strings.TrimSpace(d.Text)
				if txt == "" {
					txt = extractContentText(d.Content)
				}
				if txt = collapseWhitespace(txt); txt != "" {
					turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 320)})
				}
			}
			_ = mRows.Close()
		}
	}
	return turns, nil
}

type sessAgg struct {
	info          SessionInfo
	firstModel    string
	firstModelTok int64
	modelTokens   map[string]int64
}

type sessionAggregator struct {
	byKey   map[string]*sessAgg
	lastKey string
	lastAgg *sessAgg
}

func newSessionAggregator(hint int) *sessionAggregator {
	initCap := min(max(hint, 64), 16384)
	return &sessionAggregator{
		byKey: make(map[string]*sessAgg, initCap),
	}
}

func (sa *sessionAggregator) getOrCreate(src SourceKey, convKey string, firstTS, lastTS int64) *sessAgg {
	if convKey == sa.lastKey && sa.lastAgg != nil {
		return sa.lastAgg
	}
	ag, ok := sa.byKey[convKey]
	if !ok {
		sid, srcPath := deriveSessionIDFromConvKey(src, convKey)
		ag = &sessAgg{
			info: SessionInfo{
				ConvKey:    convKey,
				Source:     src,
				SessionID:  sid,
				SourcePath: srcPath,
				FirstTS:    firstTS,
				LastTS:     lastTS,
			},
		}
		sa.byKey[convKey] = ag
	}
	sa.lastKey = convKey
	sa.lastAgg = ag
	return ag
}

func (sa *sessionAggregator) addEvent(ev *CachedEvent) {
	if ev.ConvKey == "" {
		return
	}
	ag := sa.getOrCreate(ev.Source, ev.ConvKey, ev.Timestamp, ev.Timestamp)
	ag.info.Responses++
	ag.info.Input += ev.Input
	ag.info.Output += ev.Output
	ag.info.CacheRead += ev.CacheRead
	ag.info.CacheWrite += ev.CacheWrite
	ag.info.TotalOnly += ev.TotalOnly
	tot := ev.Total()
	ag.info.TotalTokens += tot
	if ev.Timestamp > 0 && (ag.info.FirstTS == 0 || ev.Timestamp < ag.info.FirstTS) {
		ag.info.FirstTS = ev.Timestamp
	}
	if ev.Timestamp > ag.info.LastTS {
		ag.info.LastTS = ev.Timestamp
	}
	if ev.Model != "" {
		if ag.modelTokens != nil {
			ag.modelTokens[ev.Model] += tot
		} else if ag.firstModel == "" || ag.firstModel == ev.Model {
			ag.firstModel = ev.Model
			ag.firstModelTok += tot
		} else {
			ag.modelTokens = map[string]int64{
				ag.firstModel: ag.firstModelTok,
				ev.Model:      tot,
			}
		}
	}
}

func isSubagentPath(p string) bool {
	return strings.Contains(p, string(filepath.Separator)+"subagents"+string(filepath.Separator)) ||
		strings.Contains(p, "/subagents/")
}

func updateSessionSourceStamp(info *SessionInfo, srcPath string, st dbStamp) {
	if srcPath != "" {
		if info.SourcePath == "" || (isSubagentPath(info.SourcePath) && !isSubagentPath(srcPath)) {
			info.SourcePath = srcPath
			if st.DBMtimeNano != 0 || st.DBSize != 0 {
				info.SourceMtimeNano = st.DBMtimeNano
				info.SourceSize = st.DBSize
			}
			return
		}
	}
	if srcPath == "" || srcPath == info.SourcePath {
		if st.DBMtimeNano != 0 || st.DBSize != 0 {
			info.SourceMtimeNano = st.DBMtimeNano
			info.SourceSize = st.DBSize
		}
	}
}

func (sa *sessionAggregator) addEventWithStamp(ev *CachedEvent, srcPath string, st dbStamp) {
	if ev.ConvKey == "" {
		return
	}
	sa.addEvent(ev)
	if sa.lastAgg != nil && sa.lastKey == ev.ConvKey {
		updateSessionSourceStamp(&sa.lastAgg.info, srcPath, st)
	}
}

func (sa *sessionAggregator) addRollupSession(src SourceKey, rs *rollupSession, srcPath string, st dbStamp) {
	if rs.ConvKey == "" {
		return
	}
	ag := sa.getOrCreate(src, rs.ConvKey, rs.FirstTS, rs.LastTS)
	ag.info.Responses += int(rs.Responses)
	ag.info.Input += rs.Input
	ag.info.Output += rs.Output
	ag.info.CacheRead += rs.CacheRead
	ag.info.CacheWrite += rs.CacheWrite
	ag.info.TotalOnly += rs.TotalOnly
	ag.info.TotalTokens += rs.Input + rs.Output + rs.CacheRead + rs.CacheWrite + rs.TotalOnly
	if rs.FirstTS > 0 && (ag.info.FirstTS == 0 || rs.FirstTS < ag.info.FirstTS) {
		ag.info.FirstTS = rs.FirstTS
	}
	if rs.LastTS > ag.info.LastTS {
		ag.info.LastTS = rs.LastTS
	}
	updateSessionSourceStamp(&ag.info, srcPath, st)
	for _, mt := range rs.ModelTokens {
		if mt.Model == "" {
			continue
		}
		if ag.modelTokens != nil {
			ag.modelTokens[mt.Model] += mt.Tokens
		} else if ag.firstModel == "" || ag.firstModel == mt.Model {
			ag.firstModel = mt.Model
			ag.firstModelTok += mt.Tokens
		} else {
			ag.modelTokens = map[string]int64{
				ag.firstModel: ag.firstModelTok,
				mt.Model:      mt.Tokens,
			}
		}
	}
}

func (sa *sessionAggregator) finish(metaMap map[string]SessionMeta) []SessionInfo {
	out := make([]SessionInfo, 0, len(sa.byKey))
	for _, ag := range sa.byKey {
		if ag.modelTokens != nil {
			bestModel := ""
			var bestTok int64 = -1
			for m, tok := range ag.modelTokens {
				if tok > bestTok || (tok == bestTok && m < bestModel) {
					bestTok = tok
					bestModel = m
				}
			}
			ag.info.Model = bestModel
		} else {
			ag.info.Model = ag.firstModel
		}

		if metaMap != nil {
			if m, ok := metaMap[ag.info.ConvKey]; ok {
				applySessionMeta(&ag.info, m)
			} else if ag.info.Source == SourceAgy && ag.info.SessionID != "" {
				if m, ok := metaMap["agy-id:"+ag.info.SessionID]; ok {
					applySessionMeta(&ag.info, m)
				}
			}
		}
		out = append(out, ag.info)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].LastTS != out[j].LastTS {
			return out[i].LastTS > out[j].LastTS
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].ConvKey < out[j].ConvKey
	})
	return out
}

// buildSessionsFromEvents aggregates valid events into searchable SessionInfo items enriched with metaMap.
func buildSessionsFromEvents(validEvents []CachedEvent, metaMap map[string]SessionMeta) []SessionInfo {
	sa := newSessionAggregator(len(validEvents) / 16)
	for i := range validEvents {
		sa.addEvent(&validEvents[i])
	}
	return sa.finish(metaMap)
}

func applySessionMeta(s *SessionInfo, m SessionMeta) {
	if m.SessionID != "" {
		s.SessionID = m.SessionID
	}
	if m.Title != "" && s.Title == "" {
		s.Title = m.Title
	}
	if m.Preview != "" && s.Preview == "" {
		s.Preview = m.Preview
	}
	if m.CWD != "" && s.CWD == "" {
		s.CWD = m.CWD
	}
	if m.SourcePath != "" && s.SourcePath == "" {
		s.SourcePath = m.SourcePath
	}
}
