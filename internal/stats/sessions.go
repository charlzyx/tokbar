package stats

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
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
	ConvKey     string
	Source      SourceKey
	SessionID   string
	Title       string
	Preview     string
	CWD         string
	SourcePath  string
	Model       string
	Responses   int
	Input       int64
	Output      int64
	CacheRead   int64
	CacheWrite  int64
	TotalOnly   int64
	TotalTokens int64
	FirstTS     int64
	LastTS      int64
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
	case SourceDots:
		return "dots conversation #" + sid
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
	return strings.Join(strings.Fields(s), " ")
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

func readAgySummaries(agyDirs []string) map[string]SessionMeta {
	out := make(map[string]SessionMeta)
	seenDB := make(map[string]struct{})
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
			if _, err := os.Stat(dbPath); err != nil {
				continue
			}
			readOneAgySummaryDB(dbPath, out)
		}
	}
	return out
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
		turns, err = loadAgyPreview(s)
	case SourceOMP, SourcePi:
		turns, err = loadPiPreview(s.SourcePath, maxTurns)
	case SourceClaude:
		turns, err = loadClaudePreview(s.SourcePath, maxTurns)
	case SourceCodex:
		turns, err = loadCodexPreview(s.SourcePath, maxTurns)
	case SourceOpenCode:
		turns, err = loadOpenCodePreview(s.SourcePath, s.SessionID, maxTurns)
	case SourceDots:
		turns, err = loadDotsPreview(s.SourcePath, s.SessionID, maxTurns)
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

func loadAgyPreview(s SessionInfo) ([]PreviewTurn, error) {
	if s.SourcePath == "" || s.SessionID == "" {
		return nil, nil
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

		var userBody, agentBody string
		qErr := db.QueryRow(`SELECT coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts WHERE conversation_id = ? LIMIT 1`, s.SessionID).Scan(&userBody, &agentBody)
		_ = db.Close()
		if qErr == nil {
			var turns []PreviewTurn
			if u := collapseWhitespace(userBody); u != "" {
				turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(u, 420)})
			}
			if a := collapseWhitespace(agentBody); a != "" {
				turns = append(turns, PreviewTurn{Role: "assistant", Text: truncateRunes(a, 520)})
			}
			if len(turns) > 0 {
				return turns, nil
			}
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

	br := bufio.NewReaderSize(f, 128*1024)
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

	br := bufio.NewReaderSize(f, 128*1024)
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
		dec, err := zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		reader = dec
	}

	br := bufio.NewReaderSize(reader, 128*1024)
	var turns []PreviewTurn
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
					if txt := collapseWhitespace(row.Payload.Message); txt != "" {
						turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(txt, 320)})
					}
				case row.Type == "event_msg" && row.Payload.Type == "agent_message":
					if txt := collapseWhitespace(row.Payload.Message); txt != "" {
						turns = append(turns, PreviewTurn{Role: "assistant", Text: truncateRunes(txt, 320)})
					}
				case row.Type == "response_item" && row.Payload.Type == "message" && (row.Payload.Role == "user" || row.Payload.Role == "assistant"):
					if txt := collapseWhitespace(extractContentText(row.Payload.Content)); txt != "" {
						// Skip huge AGENTS.md / system instruction preamble payloads.
						if !strings.HasPrefix(txt, "# AGENTS.md instructions") && !strings.HasPrefix(txt, "<environment_context>") {
							turns = append(turns, PreviewTurn{Role: row.Payload.Role, Text: truncateRunes(txt, 320)})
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

	rows, err := db.Query(`
		SELECT m.type, p.data
		FROM session_message m
		JOIN session_part p ON p.message_id = m.id
		WHERE m.session_id = ? AND p.type = 'text'
		ORDER BY m.time_created ASC, p.ordinal ASC
		LIMIT ?`, sessionID, maxTurns*2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var turns []PreviewTurn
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
	return turns, nil
}

func loadDotsPreview(dbPath, sessionID string, maxTurns int) ([]PreviewTurn, error) {
	if dbPath == "" || sessionID == "" {
		return nil, nil
	}
	cid, err := strconv.ParseInt(sessionID, 10, 64)
	if err != nil {
		return nil, nil
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query(`SELECT record FROM entries WHERE conversation_id = ? ORDER BY id ASC`, cid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var turns []PreviewTurn
	for rows.Next() && len(turns) < maxTurns {
		var recStr string
		if err := rows.Scan(&recStr); err != nil {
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
		switch rec.Kind {
		case "posy.user":
			if rec.Data != nil {
				if txt := collapseWhitespace(rec.Data.Text); txt != "" {
					turns = append(turns, PreviewTurn{Role: "user", Text: truncateRunes(txt, 320)})
				}
			}
		case "pi.user", "dots.user", "pi.assistant":
			for _, m := range rec.Model {
				if txt := collapseWhitespace(extractContentText(m.Content)); txt != "" {
					role := m.Role
					if role == "" {
						if rec.Kind == "pi.assistant" {
							role = "assistant"
						} else {
							role = "user"
						}
					}
					turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 320)})
					if len(turns) >= maxTurns {
						break
					}
				}
			}
		}
	}
	return turns, nil
}

// buildSessionsFromEvents aggregates valid events into searchable SessionInfo items enriched with metaMap.
func buildSessionsFromEvents(validEvents []CachedEvent, metaMap map[string]SessionMeta) []SessionInfo {
	type sessAgg struct {
		info        SessionInfo
		modelTokens map[string]int64
	}
	byKey := make(map[string]*sessAgg)

	for _, ev := range validEvents {
		if ev.ConvKey == "" {
			continue
		}
		ag, ok := byKey[ev.ConvKey]
		if !ok {
			sid, srcPath := deriveSessionIDFromConvKey(ev.Source, ev.ConvKey)
			ag = &sessAgg{
				info: SessionInfo{
					ConvKey:    ev.ConvKey,
					Source:     ev.Source,
					SessionID:  sid,
					SourcePath: srcPath,
					FirstTS:    ev.Timestamp,
					LastTS:     ev.Timestamp,
				},
				modelTokens: make(map[string]int64, 2),
			}
			byKey[ev.ConvKey] = ag
		}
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
			ag.modelTokens[ev.Model] += tot
		}
	}

	out := make([]SessionInfo, 0, len(byKey))
	for _, ag := range byKey {
		bestModel := ""
		var bestTok int64 = -1
		for m, tok := range ag.modelTokens {
			if tok > bestTok || (tok == bestTok && m < bestModel) {
				bestTok = tok
				bestModel = m
			}
		}
		ag.info.Model = bestModel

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

	return SearchSessions(out, SourceAll, "", false)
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
