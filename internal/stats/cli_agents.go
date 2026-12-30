package stats

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ============================= GEMINI CLI =============================

// DefaultGeminiDirs returns ~/.gemini/tmp if it exists (Google Gemini CLI chat sessions).
func DefaultGeminiDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	d := filepath.Join(home, ".gemini", "tmp")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return []string{d}
	}
	return nil
}

func discoverFilesByExt(dirs []string, matchFn func(path string, name string) bool) []piSessionFile {
	var out []piSessionFile
	seen := map[string]struct{}{}
	for _, root := range dirs {
		if root == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !matchFn(p, d.Name()) {
				return nil
			}
			if _, ok := seen[p]; ok {
				return nil
			}
			seen[p] = struct{}{}
			info, err := d.Info()
			if err == nil && info.Size() > 0 {
				out = append(out, piSessionFile{
					Path: p,
					Stamp: dbStamp{
						DBMtimeNano: info.ModTime().UnixNano(),
						DBSize:      info.Size(),
					},
				})
			}
			return nil
		})
	}
	return out
}

func scanGemini(dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	return scanGeminiFamily(SourceGemini, dirs, cached)
}

func scanGeminiFamily(src SourceKey, dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverFilesByExt(dirs, func(p, name string) bool {
		return strings.HasPrefix(name, "session-") && strings.HasSuffix(name, ".json")
	})
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(src, cached, nil)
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
		evts, meta, err := parseGeminiSessionFile(src, sf.Path)
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(src, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    src,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}
	out.Deletes = collectDeletedPaths(src, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type geminiSessionDoc struct {
	SessionID   string `json:"sessionId"`
	StartTime   string `json:"startTime"`
	LastUpdated string `json:"lastUpdated"`
	Summary     string `json:"summary"`
	Messages    []struct {
		ID        string          `json:"id"`
		Timestamp string          `json:"timestamp"`
		Type      string          `json:"type"` // "user" | "gemini" | "assistant"
		Content   json.RawMessage `json:"content"`
		Model     string          `json:"model"`
		Tokens    *struct {
			Input    int64 `json:"input"`
			Output   int64 `json:"output"`
			Cached   int64 `json:"cached"`
			Thoughts int64 `json:"thoughts"`
			Tool     int64 `json:"tool"`
			Total    int64 `json:"total"`
		} `json:"tokens"`
	} `json:"messages"`
}

func parseGeminiSessionFile(src SourceKey, path string) ([]CachedEvent, SessionMeta, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	var doc geminiSessionDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, SessionMeta{}, err
	}
	sid := strings.TrimSpace(doc.SessionID)
	if sid == "" {
		sid = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	convKey := string(src) + ":" + sid
	fallbackTS := parseTimestampSec(doc.LastUpdated)
	if fallbackTS == 0 {
		fallbackTS = parseTimestampSec(doc.StartTime)
	}
	firstUser := ""
	var events []CachedEvent

	for _, m := range doc.Messages {
		txt := extractContentText(m.Content)
		if m.Type == "user" {
			if firstUser == "" && txt != "" {
				firstUser = truncateRunes(collapseWhitespace(txt), 240)
			}
			continue
		}
		if m.Tokens == nil {
			continue
		}
		inTok := m.Tokens.Input
		cacheRead := m.Tokens.Cached
		if cacheRead > 0 && inTok >= cacheRead {
			inTok -= cacheRead
		}
		outTok := m.Tokens.Output + m.Tokens.Thoughts + m.Tokens.Tool
		var totalOnly int64
		if inTok+outTok+cacheRead == 0 && m.Tokens.Total > 0 {
			totalOnly = m.Tokens.Total
		}
		if inTok+outTok+cacheRead+totalOnly == 0 {
			continue
		}
		ts := parseTimestampSec(m.Timestamp)
		if ts == 0 {
			ts = fallbackTS
		}
		if ts == 0 {
			continue
		}
		model := strings.TrimSpace(m.Model)
		if model == "" {
			model = string(src)
		}
		events = append(events, CachedEvent{
			Source:    src,
			ConvKey:   convKey,
			ReqID:     m.ID,
			Timestamp: ts,
			Model:     model,
			Input:     inTok,
			Output:    outTok,
			Thinking:  m.Tokens.Thoughts,
			CacheRead: cacheRead,
			TotalOnly: totalOnly,
		})
	}

	if len(events) == 0 {
		return nil, SessionMeta{}, nil
	}
	title := strings.TrimSpace(doc.Summary)
	if title == "" {
		title = truncateRunes(firstUser, 80)
	}
	return events, SessionMeta{
		ConvKey:    convKey,
		SessionID:  sid,
		Title:      title,
		Preview:    firstUser,
		SourcePath: path,
	}, nil
}

func extractGeminiBodies(path string) (string, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var doc geminiSessionDoc
	if json.Unmarshal(raw, &doc) != nil {
		return "", ""
	}
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for _, m := range doc.Messages {
		txt := extractContentText(m.Content)
		if m.Type == "user" {
			uBuf.Add(txt)
		} else {
			aBuf.Add(txt)
		}
	}
	return uBuf.String(), aBuf.String()
}

func loadGeminiPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	raw, err := readFileCapped(path, maxPreviewFileBytes)
	if err != nil {
		if errors.Is(err, errPreviewFileTooLarge) {
			return nil, nil
		}
		return nil, err
	}
	var doc geminiSessionDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	var turns []PreviewTurn
	for _, m := range doc.Messages {
		txt := collapseWhitespace(extractContentText(m.Content))
		if txt == "" {
			continue
		}
		role := "assistant"
		if m.Type == "user" {
			role = "user"
		}
		turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(txt, 420)})
		if len(turns) >= maxTurns {
			break
		}
	}
	return turns, nil
}

// ============================= CLINE / ROO CODE / KILO CODE =============================

func vscodeGlobalStorageRoots(extIDs ...string) []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	bases := []string{
		filepath.Join(home, "Library", "Application Support", "Code", "User", "globalStorage"),
		filepath.Join(home, "Library", "Application Support", "Code - Insiders", "User", "globalStorage"),
		filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage"),
		filepath.Join(home, "Library", "Application Support", "Windsurf", "User", "globalStorage"),
		filepath.Join(home, ".config", "Code", "User", "globalStorage"),
		filepath.Join(home, ".config", "Cursor", "User", "globalStorage"),
	}
	var out []string
	for _, b := range bases {
		for _, ext := range extIDs {
			d := filepath.Join(b, ext, "tasks")
			if info, err := os.Stat(d); err == nil && info.IsDir() {
				out = append(out, d)
			}
		}
	}
	return out
}

// DefaultClineDirs returns existing Cline tasks directories across VS Code / Cursor / Windsurf.
func DefaultClineDirs() []string {
	return vscodeGlobalStorageRoots("saoudrizwan.claude-dev")
}

// DefaultRooDirs returns existing Roo Code & Kilo Code tasks directories.
func DefaultRooDirs() []string {
	return vscodeGlobalStorageRoots("rooveterinaryinc.roo-cline", "kilocode.kilo-code")
}

func scanClineFamily(src SourceKey, taskRoots []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverFilesByExt(taskRoots, func(p, name string) bool {
		return name == "ui_messages.json"
	})
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(src, cached, nil)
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
		evts, meta, err := parseClineTask(src, sf.Path)
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(src, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    src,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}
	out.Deletes = collectDeletedPaths(src, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type clineUIMessage struct {
	TS   int64  `json:"ts"`
	Type string `json:"type"`
	Say  string `json:"say"`
	Ask  string `json:"ask"`
	Text string `json:"text"`
}

func parseClineTask(src SourceKey, uiPath string) ([]CachedEvent, SessionMeta, error) {
	raw, err := os.ReadFile(uiPath)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	var msgs []clineUIMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, SessionMeta{}, err
	}
	taskID := filepath.Base(filepath.Dir(uiPath))
	convKey := string(src) + ":" + taskID
	firstUser := ""
	var events []CachedEvent

	for _, m := range msgs {
		if firstUser == "" && m.Say == "text" && strings.TrimSpace(m.Text) != "" {
			firstUser = truncateRunes(collapseWhitespace(m.Text), 240)
		}
		if m.Say != "api_req_started" || strings.TrimSpace(m.Text) == "" {
			continue
		}
		var req struct {
			TokensIn    int64  `json:"tokensIn"`
			TokensOut   int64  `json:"tokensOut"`
			CacheWrites int64  `json:"cacheWrites"`
			CacheReads  int64  `json:"cacheReads"`
			Model       string `json:"model"`
			ModelID     string `json:"modelId"`
		}
		if json.Unmarshal([]byte(m.Text), &req) != nil {
			continue
		}
		if req.TokensIn+req.TokensOut+req.CacheWrites+req.CacheReads == 0 {
			continue
		}
		ts := normalizeEpochSec(m.TS)
		if ts == 0 {
			continue
		}
		model := strings.TrimSpace(req.Model)
		if model == "" {
			model = strings.TrimSpace(req.ModelID)
		}
		if model == "" {
			model = string(src)
		}
		events = append(events, CachedEvent{
			Source:     src,
			ConvKey:    convKey,
			Timestamp:  ts,
			Model:      model,
			Input:      req.TokensIn,
			Output:     req.TokensOut,
			CacheWrite: req.CacheWrites,
			CacheRead:  req.CacheReads,
		})
	}
	if len(events) == 0 {
		return nil, SessionMeta{}, nil
	}
	return events, SessionMeta{
		ConvKey:    convKey,
		SessionID:  taskID,
		Title:      truncateRunes(firstUser, 80),
		Preview:    firstUser,
		SourcePath: uiPath,
	}, nil
}

func extractClineBodies(uiPath string) (string, string) {
	turns, _ := loadClinePreview(uiPath, 400)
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

func loadClinePreview(uiPath string, maxTurns int) ([]PreviewTurn, error) {
	// Prefer api_conversation_history.json when present alongside ui_messages.json.
	histPath := filepath.Join(filepath.Dir(uiPath), "api_conversation_history.json")
	if raw, err := readFileCapped(histPath, maxPreviewFileBytes); err == nil {
		var hist []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &hist) == nil && len(hist) > 0 {
			var turns []PreviewTurn
			for _, h := range hist {
				if h.Role != "user" && h.Role != "assistant" {
					continue
				}
				txt := collapseWhitespace(extractContentText(h.Content))
				if txt != "" {
					turns = append(turns, PreviewTurn{Role: h.Role, Text: truncateRunes(txt, 420)})
					if len(turns) >= maxTurns {
						break
					}
				}
			}
			if len(turns) > 0 {
				return turns, nil
			}
		}
	}

	raw, err := readFileCapped(uiPath, maxPreviewFileBytes)
	if err != nil {
		if errors.Is(err, errPreviewFileTooLarge) {
			return nil, nil
		}
		return nil, err
	}
	var msgs []clineUIMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	var turns []PreviewTurn
	for _, m := range msgs {
		if m.Say == "api_req_started" || strings.TrimSpace(m.Text) == "" {
			continue
		}
		role := "assistant"
		if m.Say == "user_feedback" || (m.Say == "text" && len(turns) == 0) {
			role = "user"
		}
		turns = append(turns, PreviewTurn{Role: role, Text: truncateRunes(collapseWhitespace(m.Text), 420)})
		if len(turns) >= maxTurns {
			break
		}
	}
	return turns, nil
}

// ============================= QWEN CODE =============================

// DefaultQwenDirs returns existing ~/.qwen/projects and ~/.qwen/tmp directories.
func DefaultQwenDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	var out []string
	for _, rel := range []string{filepath.Join(".qwen", "projects"), filepath.Join(".qwen", "tmp")} {
		d := filepath.Join(home, rel)
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func scanQwen(dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverFilesByExt(dirs, func(p, name string) bool {
		return strings.HasSuffix(name, ".jsonl") || (strings.HasPrefix(name, "session-") && strings.HasSuffix(name, ".json"))
	})
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(SourceQwen, cached, nil)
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
		var evts []CachedEvent
		var meta SessionMeta
		var err error
		if strings.HasSuffix(sf.Path, ".json") {
			evts, meta, err = parseGeminiSessionFile(SourceQwen, sf.Path)
		} else {
			evts, meta, err = parseGenericAgentJSONL(SourceQwen, sf.Path)
		}
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(SourceQwen, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    SourceQwen,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}
	out.Deletes = collectDeletedPaths(SourceQwen, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

// ============================= FACTORY DROID =============================

// DefaultDroidDirs returns ~/.factory/sessions if present.
func DefaultDroidDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	d := filepath.Join(home, ".factory", "sessions")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return []string{d}
	}
	return nil
}

func scanDroid(dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverFilesByExt(dirs, func(p, name string) bool {
		return strings.HasSuffix(name, ".jsonl")
	})
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(SourceDroid, cached, nil)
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
		evts, meta, err := parseGenericAgentJSONL(SourceDroid, sf.Path)
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(SourceDroid, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    SourceDroid,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}
	out.Deletes = collectDeletedPaths(SourceDroid, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type genericUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	InputTokensCamel         int64 `json:"inputTokens"`
	OutputTokensCamel        int64 `json:"outputTokens"`
	CacheReadCamel           int64 `json:"cacheReadTokens"`
	CacheReadInputCamel      int64 `json:"cacheReadInputTokens"`
	CacheCreationCamel       int64 `json:"cacheCreationInputTokens"`
}

func (u genericUsage) toCounts() (inTok, outTok, cacheRead, cacheWrite int64) {
	inTok = max(u.InputTokens, max(u.PromptTokens, u.InputTokensCamel))
	outTok = max(u.OutputTokens, max(u.CompletionTokens, u.OutputTokensCamel))
	cacheRead = max(u.CacheReadInputTokens, max(u.CacheReadCamel, u.CacheReadInputCamel))
	cacheWrite = max(u.CacheCreationInputTokens, u.CacheCreationCamel)
	return
}

func parseGenericAgentJSONL(src SourceKey, path string) ([]CachedEvent, SessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	defer f.Close()

	var fallbackTS int64
	if info, err := f.Stat(); err == nil {
		fallbackTS = info.ModTime().Unix()
	}

	sid := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	title := ""
	cwd := ""
	firstUser := ""
	var events []CachedEvent
	var pendingUserTok int64

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var rec struct {
			Type       string        `json:"type"`
			ID         string        `json:"id"`
			SessionID  string        `json:"sessionId"`
			Title      string        `json:"title"`
			CWD        string        `json:"cwd"`
			Timestamp  any           `json:"timestamp"`
			Model      string        `json:"model"`
			Usage      *genericUsage `json:"usage"`
			TokenUsage *genericUsage `json:"tokenUsage"`
			Message    *struct {
				ID      string          `json:"id"`
				Role    string          `json:"role"`
				Model   string          `json:"model"`
				Content json.RawMessage `json:"content"`
				Usage   *genericUsage   `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if rec.SessionID != "" {
			sid = rec.SessionID
		} else if rec.Type == "session_start" && rec.ID != "" {
			sid = rec.ID
		}
		if rec.Title != "" && title == "" {
			title = strings.TrimSpace(rec.Title)
		}
		if rec.CWD != "" && cwd == "" {
			cwd = strings.TrimSpace(rec.CWD)
		}

		role := ""
		var txt string
		var model string
		var usage *genericUsage
		if rec.Message != nil {
			role = rec.Message.Role
			txt = extractContentText(rec.Message.Content)
			model = rec.Message.Model
			usage = rec.Message.Usage
		}
		if role == "" && (rec.Type == "user" || rec.Type == "assistant") {
			role = rec.Type
		}
		if model == "" {
			model = rec.Model
		}
		if usage == nil {
			if rec.Usage != nil {
				usage = rec.Usage
			} else if rec.TokenUsage != nil {
				usage = rec.TokenUsage
			}
		}

		if role == "user" {
			if firstUser == "" && txt != "" {
				firstUser = truncateRunes(collapseWhitespace(txt), 240)
			}
			pendingUserTok += estimateTextTokens(txt)
			continue
		}
		if role != "assistant" && usage == nil {
			continue
		}

		var inTok, outTok, cacheRead, cacheWrite int64
		if usage != nil {
			inTok, outTok, cacheRead, cacheWrite = usage.toCounts()
		}
		if inTok+outTok+cacheRead+cacheWrite == 0 {
			inTok = pendingUserTok
			outTok = estimateTextTokens(txt)
		}
		pendingUserTok = 0
		if inTok+outTok+cacheRead+cacheWrite == 0 {
			continue
		}

		var ts int64
		switch tv := rec.Timestamp.(type) {
		case string:
			ts = parseTimestampSec(tv)
		case float64:
			ts = normalizeEpochSec(int64(tv))
		}
		if ts == 0 {
			ts = fallbackTS
		}
		if model == "" {
			model = string(src)
		}
		convKey := string(src) + ":" + sid
		reqID := rec.ID
		if rec.Message != nil && rec.Message.ID != "" {
			reqID = rec.Message.ID
		}
		events = append(events, CachedEvent{
			Source:     src,
			ConvKey:    convKey,
			ReqID:      reqID,
			Timestamp:  ts,
			Model:      model,
			Input:      inTok,
			Output:     outTok,
			CacheRead:  cacheRead,
			CacheWrite: cacheWrite,
		})
	}
	if len(events) == 0 {
		return nil, SessionMeta{}, sc.Err()
	}
	convKey := string(src) + ":" + sid
	if title == "" {
		title = truncateRunes(firstUser, 80)
	}
	return events, SessionMeta{
		ConvKey:    convKey,
		SessionID:  sid,
		Title:      title,
		Preview:    firstUser,
		CWD:        cwd,
		SourcePath: path,
	}, sc.Err()
}

func extractGenericJSONLBodies(path string) (string, string) {
	if strings.HasSuffix(path, ".json") {
		return extractGeminiBodies(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var rec struct {
			Type    string `json:"type"`
			Message *struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Message == nil {
			continue
		}
		txt := extractContentText(rec.Message.Content)
		if rec.Message.Role == "user" {
			uBuf.Add(txt)
		} else if rec.Message.Role == "assistant" {
			aBuf.Add(txt)
		}
	}
	return uBuf.String(), aBuf.String()
}

func loadGenericJSONLPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	if strings.HasSuffix(path, ".json") {
		return loadGeminiPreview(path, maxTurns)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var turns []PreviewTurn
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() && len(turns) < maxTurns {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var rec struct {
			Message *struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Message == nil {
			continue
		}
		if rec.Message.Role != "user" && rec.Message.Role != "assistant" {
			continue
		}
		txt := collapseWhitespace(extractContentText(rec.Message.Content))
		if txt != "" {
			turns = append(turns, PreviewTurn{Role: rec.Message.Role, Text: truncateRunes(txt, 420)})
		}
	}
	return turns, sc.Err()
}

// ============================= AMP =============================

// DefaultAmpDirs returns existing Amp thread directories (~/.local/share/amp/threads, ~/.amp/threads).
func DefaultAmpDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	var out []string
	for _, d := range []string{
		filepath.Join(home, ".local", "share", "amp", "threads"),
		filepath.Join(home, ".amp", "threads"),
	} {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func scanAmp(dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverFilesByExt(dirs, func(p, name string) bool {
		return strings.HasSuffix(name, ".json")
	})
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(SourceAmp, cached, nil)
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
		evts, meta, err := parseAmpThread(sf.Path)
		errs := 0
		if err != nil {
			errs = 1
		}
		var metas []SessionMeta
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
		fs, reqHashes := buildFileSummary(SourceAmp, sf.Path, sf.Stamp, errs, evts, metas)
		var rawEvs []CachedEvent
		if len(reqHashes) > 0 {
			rawEvs = evts
		}
		out.Summaries = append(out.Summaries, fs)
		out.Upserts = append(out.Upserts, cacheUpsert{
			Source:    SourceAmp,
			Path:      sf.Path,
			Summary:   fs,
			ReqHashes: reqHashes,
			RawEvents: rawEvs,
		})
		out.Dirty = true
	}
	out.Deletes = collectDeletedPaths(SourceAmp, cached, seen)
	if len(out.Deletes) > 0 {
		out.Dirty = true
	}
	return out
}

type ampThreadDoc struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Created  int64  `json:"created"`
	CWD      string `json:"cwd"`
	Messages []struct {
		Role      string          `json:"role"`
		Model     string          `json:"model"`
		Timestamp any             `json:"timestamp"`
		Content   json.RawMessage `json:"content"`
		Usage     *genericUsage   `json:"usage"`
	} `json:"messages"`
}

func parseAmpThread(path string) ([]CachedEvent, SessionMeta, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	var doc ampThreadDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, SessionMeta{}, err
	}
	sid := strings.TrimSpace(doc.ID)
	if sid == "" {
		sid = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	convKey := "amp:" + sid
	fallbackTS := normalizeEpochSec(doc.Created)
	if fallbackTS == 0 {
		if info, err := os.Stat(path); err == nil {
			fallbackTS = info.ModTime().Unix()
		}
	}
	firstUser := ""
	var events []CachedEvent
	var pendingUserTok int64

	for _, m := range doc.Messages {
		txt := extractContentText(m.Content)
		if m.Role == "user" {
			if firstUser == "" && txt != "" {
				firstUser = truncateRunes(collapseWhitespace(txt), 240)
			}
			pendingUserTok += estimateTextTokens(txt)
			continue
		}
		if m.Role != "assistant" && m.Usage == nil {
			continue
		}
		var inTok, outTok, cacheRead, cacheWrite int64
		if m.Usage != nil {
			inTok, outTok, cacheRead, cacheWrite = m.Usage.toCounts()
		}
		if inTok+outTok+cacheRead+cacheWrite == 0 {
			inTok = pendingUserTok
			outTok = estimateTextTokens(txt)
		}
		pendingUserTok = 0
		if inTok+outTok+cacheRead+cacheWrite == 0 {
			continue
		}
		ts := fallbackTS
		switch tv := m.Timestamp.(type) {
		case string:
			if t := parseTimestampSec(tv); t > 0 {
				ts = t
			}
		case float64:
			if t := normalizeEpochSec(int64(tv)); t > 0 {
				ts = t
			}
		}
		model := strings.TrimSpace(m.Model)
		if model == "" {
			model = "amp"
		}
		events = append(events, CachedEvent{
			Source:     SourceAmp,
			ConvKey:    convKey,
			Timestamp:  ts,
			Model:      model,
			Input:      inTok,
			Output:     outTok,
			CacheRead:  cacheRead,
			CacheWrite: cacheWrite,
		})
	}
	if len(events) == 0 {
		return nil, SessionMeta{}, nil
	}
	title := strings.TrimSpace(doc.Title)
	if title == "" {
		title = truncateRunes(firstUser, 80)
	}
	return events, SessionMeta{
		ConvKey:    convKey,
		SessionID:  sid,
		Title:      title,
		Preview:    firstUser,
		CWD:        strings.TrimSpace(doc.CWD),
		SourcePath: path,
	}, nil
}

func extractAmpBodies(path string) (string, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var doc ampThreadDoc
	if json.Unmarshal(raw, &doc) != nil {
		return "", ""
	}
	uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	for _, m := range doc.Messages {
		txt := extractContentText(m.Content)
		if m.Role == "user" {
			uBuf.Add(txt)
		} else if m.Role == "assistant" {
			aBuf.Add(txt)
		}
	}
	return uBuf.String(), aBuf.String()
}

func loadAmpPreview(path string, maxTurns int) ([]PreviewTurn, error) {
	raw, err := readFileCapped(path, maxPreviewFileBytes)
	if err != nil {
		if errors.Is(err, errPreviewFileTooLarge) {
			return nil, nil
		}
		return nil, err
	}
	var doc ampThreadDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	var turns []PreviewTurn
	for _, m := range doc.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := collapseWhitespace(extractContentText(m.Content))
		if txt != "" {
			turns = append(turns, PreviewTurn{Role: m.Role, Text: truncateRunes(txt, 420)})
			if len(turns) >= maxTurns {
				break
			}
		}
	}
	return turns, nil
}
