package stats

import (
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

func scanClaude(dirs []string, cached map[string]*fileSummary) sourceScanOutput {
	var out sourceScanOutput
	files := discoverPiSessions(dirs) // walks *.jsonl recursively
	if len(files) == 0 {
		out.Deletes = collectDeletedPaths(SourceClaude, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return out
	}

	out.Summaries = make([]*fileSummary, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	var jobs []piSessionFile
	for _, sf := range files {
		seen[sf.Path] = struct{}{}
		if entry, ok := cached[sf.Path]; ok && entry.Stamp == sf.Stamp {
			out.Summaries = append(out.Summaries, entry)
			continue
		}
		jobs = append(jobs, sf)
	}

	out.Deletes = collectDeletedPaths(SourceClaude, cached, seen)
	out.Dirty = len(jobs) > 0 || len(out.Deletes) > 0
	if len(jobs) > 0 {
		workers := min(runtime.NumCPU(), 8, len(jobs))
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan piSessionFile, len(jobs))
		resCh := make(chan cacheUpsert, len(jobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for sf := range jobCh {
					acquireParseSlot()
					evts, meta, err := parseClaudeSession(sf.Path)
					releaseParseSlot()
					errs := 0
					if err != nil {
						errs = 1
					}
					var metas []SessionMeta
					if meta.ConvKey != "" {
						metas = []SessionMeta{meta}
					}
					fs, reqHashes := buildFileSummary(SourceClaude, sf.Path, sf.Stamp, errs, evts, metas)
					var rawEvs []CachedEvent
					if len(reqHashes) > 0 {
						rawEvs = evts
					}
					resCh <- cacheUpsert{
						Source:    SourceClaude,
						Path:      sf.Path,
						Summary:   fs,
						ReqHashes: reqHashes,
						RawEvents: rawEvs,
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

		out.Upserts = make([]cacheUpsert, 0, len(jobs))
		for u := range resCh {
			out.Summaries = append(out.Summaries, u.Summary)
			out.Upserts = append(out.Upserts, u)
		}
	}

	return out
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

	br := getBufioReader256(f)
	defer putBufioReader256(br)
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
