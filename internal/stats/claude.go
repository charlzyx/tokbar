package stats

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// DefaultClaudeDirs returns existing ~/.claude/projects directories.
func DefaultClaudeDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	d := filepath.Join(home, ".claude", "projects")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return []string{d}
	}
	return nil
}

type claudeScanResult struct {
	Events       []CachedEvent
	Meta         []SessionMeta
	DecodeErrors int
	FileCount    int
}

func scanClaude(dirs []string, cached map[string]cachedDBEntry) (claudeScanResult, bool, map[string]cachedDBEntry) {
	var res claudeScanResult
	files := discoverPiSessions(dirs) // walks *.jsonl recursively
	res.FileCount = len(files)
	if len(files) == 0 {
		return res, len(cached) > 0, map[string]cachedDBEntry{}
	}

	newCache := make(map[string]cachedDBEntry, len(files))
	var jobs []piSessionFile
	for _, sf := range files {
		if entry, ok := cached[sf.Path]; ok && entry.Stamp == sf.Stamp {
			newCache[sf.Path] = entry
			res.DecodeErrors += entry.DecodeErrors
			res.Events = append(res.Events, entry.Events...)
			res.Meta = append(res.Meta, entry.Meta...)
			continue
		}
		jobs = append(jobs, sf)
	}

	dirty := len(jobs) > 0 || len(newCache) != len(cached)
	if len(jobs) > 0 {
		type cRes struct {
			sf    piSessionFile
			entry cachedDBEntry
		}
		workers := min(runtime.NumCPU(), 8)
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan piSessionFile, len(jobs))
		resCh := make(chan cRes, len(jobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for sf := range jobCh {
					evts, meta, err := parseClaudeSession(sf.Path)
					errs := 0
					if err != nil {
						errs = 1
					}
					var metas []SessionMeta
					if meta.ConvKey != "" {
						metas = []SessionMeta{meta}
					}
					resCh <- cRes{
						sf: sf,
						entry: cachedDBEntry{
							Stamp:        sf.Stamp,
							DecodeErrors: errs,
							Events:       evts,
							Meta:         metas,
						},
					}
				}
			}()
		}
		for _, sf := range jobs {
			jobCh <- sf
		}
		close(jobCh)
		wg.Wait()
		close(resCh)

		for cr := range resCh {
			newCache[cr.sf.Path] = cr.entry
			res.DecodeErrors += cr.entry.DecodeErrors
			res.Events = append(res.Events, cr.entry.Events...)
			res.Meta = append(res.Meta, cr.entry.Meta...)
		}
	}

	return res, dirty, newCache
}

type claudeUsageJSON struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	OutputTokensDetails      *struct {
		ThinkingTokens int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

type claudeRow struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"sessionId"`
	CWD         string          `json:"cwd"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	Timestamp   json.RawMessage `json:"timestamp"`
	Message     *struct {
		ID      string           `json:"id"`
		Model   string           `json:"model"`
		Content json.RawMessage  `json:"content"`
		Usage   *claudeUsageJSON `json:"usage"`
	} `json:"message"`
}

func parseClaudeSession(path string) ([]CachedEvent, SessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	defer f.Close()

	var fallbackTS int64
	if info, err := f.Stat(); err == nil {
		fallbackTS = info.ModTime().Unix()
	}

	br := bufio.NewReaderSize(f, 256*1024)
	assistantTag := []byte(`"assistant"`)
	userTag := []byte(`"user"`)
	usageTag := []byte(`"usage"`)

	// Keep the last event per message.id so multi-block assistant updates aren't double-counted.
	byMsgID := map[string]int{}
	var events []CachedEvent
	var sessionID, cwd, firstUser string

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			isAsst := bytes.Contains(line, assistantTag) && bytes.Contains(line, usageTag)
			isUser := (firstUser == "" || cwd == "" || sessionID == "") && bytes.Contains(line, userTag)
			if isAsst || isUser {
				var row claudeRow
				if json.Unmarshal(line, &row) == nil {
					if sessionID == "" && strings.TrimSpace(row.SessionID) != "" {
						sessionID = strings.TrimSpace(row.SessionID)
					}
					if cwd == "" && strings.TrimSpace(row.CWD) != "" {
						cwd = strings.TrimSpace(row.CWD)
					}
					if firstUser == "" && row.Type == "user" && !row.IsMeta && !row.IsSidechain && row.Message != nil {
						if txt := collapseWhitespace(extractContentText(row.Message.Content)); txt != "" {
							firstUser = truncateRunes(txt, 220)
						}
					}
					if row.Type == "assistant" && row.Message != nil && row.Message.Usage != nil {
						u := row.Message.Usage
						inp := max(0, u.InputTokens)
						cr := max(0, u.CacheReadInputTokens)
						cw := max(0, u.CacheCreationInputTokens)
						out := max(0, u.OutputTokens)
						var think int64
						if u.OutputTokensDetails != nil {
							think = max(0, u.OutputTokensDetails.ThinkingTokens)
						}
						if inp+cr+cw+out > 0 {
							ts, ok := parseFlexibleTimestamp(row.Timestamp)
							if !ok {
								ts = fallbackTS
							}
							sid := strings.TrimSpace(row.SessionID)
							if sid == "" {
								sid = sessionID
							}
							if sid == "" {
								sid = path
							}
							model := strings.TrimSpace(row.Message.Model)
							if model == "" {
								model = "claude"
							}
							msgID := strings.TrimSpace(row.Message.ID)
							reqID := ""
							if msgID != "" {
								reqID = "claude:" + msgID
							}
							ev := CachedEvent{
								Source:     SourceClaude,
								ConvKey:    "claude:" + sid,
								Timestamp:  ts,
								Model:      model,
								ReqID:      reqID,
								Input:      inp,
								Output:     out,
								Thinking:   think,
								CacheRead:  cr,
								CacheWrite: cw,
							}
							if msgID != "" {
								if pos, exists := byMsgID[msgID]; exists {
									events[pos] = ev
								} else {
									byMsgID[msgID] = len(events)
									events = append(events, ev)
								}
							} else {
								events = append(events, ev)
							}
						}
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return events, SessionMeta{}, err
		}
	}

	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	meta := SessionMeta{
		ConvKey:    "claude:" + sessionID,
		SessionID:  sessionID,
		Preview:    firstUser,
		CWD:        cwd,
		SourcePath: path,
	}
	return events, meta, nil
}

// Keep unused fs import guard clean if needed
var _ = fs.ModePerm
var _ = sort.Strings
