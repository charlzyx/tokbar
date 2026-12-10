package stats

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// DefaultCodexDir returns ~/.codex if present.
func DefaultCodexDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

type codexStateThread struct {
	ID               string
	RolloutPath      string
	UpdatedAt        int64
	Model            string
	TokensUsed       int64
	Title            string
	FirstUserMessage string
	CWD              string
}

type codexRolloutFile struct {
	Path     string
	ThreadID string
	IsZst    bool
	Stamp    dbStamp
}

type codexScanResult struct {
	Events       []CachedEvent
	Meta         []SessionMeta
	DecodeErrors int
	ThreadCount  int
	CachedZst    int
	TotalZst     int
	PendingZst   []CodexZstJob
}

func scanCodex(codexDir string, cached map[string]cachedDBEntry) (codexScanResult, bool, map[string]cachedDBEntry) {
	var res codexScanResult
	if _, err := os.Stat(codexDir); err != nil {
		return res, len(cached) > 0, map[string]cachedDBEntry{}
	}

	stateThreads := readCodexStateThreads(codexDir)
	res.ThreadCount = len(stateThreads)
	threadModelMap := make(map[string]string, len(stateThreads))
	for _, th := range stateThreads {
		if th.Model != "" {
			threadModelMap[th.ID] = th.Model
		}
	}

	rollouts := discoverCodexRollouts(codexDir)
	rolloutByThread := make(map[string]string, len(rollouts))
	for _, rf := range rollouts {
		if rf.ThreadID != "" {
			rolloutByThread[rf.ThreadID] = rf.Path
		}
	}
	res.Meta = make([]SessionMeta, 0, len(stateThreads))
	for _, th := range stateThreads {
		srcPath := rolloutByThread[th.ID]
		if srcPath == "" {
			srcPath = th.RolloutPath
		}
		res.Meta = append(res.Meta, SessionMeta{
			ConvKey:    "codex:" + th.ID,
			SessionID:  th.ID,
			Title:      strings.TrimSpace(th.Title),
			Preview:    strings.TrimSpace(th.FirstUserMessage),
			CWD:        strings.TrimSpace(th.CWD),
			SourcePath: srcPath,
		})
	}
	newCache := make(map[string]cachedDBEntry, len(rollouts))

	var plainJobs []codexRolloutFile
	var uncachedZst []codexRolloutFile
	coveredThreads := make(map[string]struct{}, len(rollouts))
	coveredPaths := make(map[string]struct{}, len(rollouts))

	for _, rf := range rollouts {
		if rf.IsZst {
			res.TotalZst++
			if entry, ok := cached[rf.Path]; ok && entry.Stamp == rf.Stamp {
				newCache[rf.Path] = entry
				res.CachedZst++
				res.DecodeErrors += entry.DecodeErrors
				if len(entry.Events) > 0 {
					res.Events = append(res.Events, entry.Events...)
					if rf.ThreadID != "" {
						coveredThreads[rf.ThreadID] = struct{}{}
					}
					coveredPaths[rf.Path] = struct{}{}
				}
			} else {
				uncachedZst = append(uncachedZst, rf)
			}
			continue
		}

		if entry, ok := cached[rf.Path]; ok && entry.Stamp == rf.Stamp {
			newCache[rf.Path] = entry
			res.DecodeErrors += entry.DecodeErrors
			if len(entry.Events) > 0 {
				res.Events = append(res.Events, entry.Events...)
				if rf.ThreadID != "" {
					coveredThreads[rf.ThreadID] = struct{}{}
				}
				coveredPaths[rf.Path] = struct{}{}
			}
		} else {
			plainJobs = append(plainJobs, rf)
		}
	}

	dirty := len(plainJobs) > 0 || len(newCache) != len(cached)

	if len(plainJobs) > 0 {
		type plainRes struct {
			rf    codexRolloutFile
			entry cachedDBEntry
		}
		workers := min(runtime.NumCPU(), 6)
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan codexRolloutFile, len(plainJobs))
		resCh := make(chan plainRes, len(plainJobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rf := range jobCh {
					evts, err := parseCodexRollout(rf.Path, rf.ThreadID, threadModelMap[rf.ThreadID])
					errs := 0
					if err != nil {
						errs = 1
					}
					resCh <- plainRes{
						rf: rf,
						entry: cachedDBEntry{
							Stamp:        rf.Stamp,
							DecodeErrors: errs,
							Events:       evts,
						},
					}
				}
			}()
		}
		for _, rf := range plainJobs {
			jobCh <- rf
		}
		close(jobCh)
		wg.Wait()
		close(resCh)

		for pr := range resCh {
			newCache[pr.rf.Path] = pr.entry
			res.DecodeErrors += pr.entry.DecodeErrors
			if len(pr.entry.Events) > 0 {
				res.Events = append(res.Events, pr.entry.Events...)
				if pr.rf.ThreadID != "" {
					coveredThreads[pr.rf.ThreadID] = struct{}{}
				}
				coveredPaths[pr.rf.Path] = struct{}{}
			}
		}
	}

	// Sort uncached .zst newest-first for progressive background enrichment.
	sort.Slice(uncachedZst, func(i, j int) bool {
		return uncachedZst[i].Stamp.DBMtimeNano > uncachedZst[j].Stamp.DBMtimeNano
	})
	for _, rf := range uncachedZst {
		res.PendingZst = append(res.PendingZst, CodexZstJob{
			Path:          rf.Path,
			ThreadID:      rf.ThreadID,
			FallbackModel: threadModelMap[rf.ThreadID],
			Stamp:         rf.Stamp,
		})
	}

	// Instant fallback from state_5.sqlite for any thread not yet covered by a parsed rollout.
	for _, th := range stateThreads {
		if th.TokensUsed <= 0 {
			continue
		}
		if _, ok := coveredThreads[th.ID]; ok {
			continue
		}
		if th.RolloutPath != "" {
			if _, ok := coveredPaths[th.RolloutPath]; ok {
				continue
			}
		}
		model := strings.TrimSpace(th.Model)
		if model == "" {
			model = "codex"
		}
		res.Events = append(res.Events, CachedEvent{
			Source:    SourceCodex,
			ConvKey:   "codex:" + th.ID,
			Timestamp: th.UpdatedAt,
			Model:     model,
			TotalOnly: th.TokensUsed,
		})
	}

	return res, dirty, newCache
}

// EnrichCodexZstBatch unpacks up to maxFiles uncached .jsonl.zst rollouts into the default disk cache.
func EnrichCodexZstBatch(jobs []CodexZstJob, maxFiles int) int {
	return EnrichCodexZstBatchWithCache(jobs, maxFiles, defaultCacheFilePath())
}

// EnrichCodexZstBatchWithCache unpacks up to maxFiles uncached .jsonl.zst rollouts into cachePath.
func EnrichCodexZstBatchWithCache(jobs []CodexZstJob, maxFiles int, cachePath string) int {
	if len(jobs) == 0 || maxFiles <= 0 {
		return 0
	}
	if len(jobs) > maxFiles {
		jobs = jobs[:maxFiles]
	}

	type zRes struct {
		path  string
		entry cachedDBEntry
	}

	workers := min(runtime.NumCPU(), 4)
	if workers < 1 {
		workers = 1
	}
	jobCh := make(chan CodexZstJob, len(jobs))
	resCh := make(chan zRes, len(jobs))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				evts, err := parseCodexRollout(j.Path, j.ThreadID, j.FallbackModel)
				errs := 0
				if err != nil {
					errs = 1
				}
				resCh <- zRes{
					path: j.Path,
					entry: cachedDBEntry{
						Stamp:        j.Stamp,
						DecodeErrors: errs,
						Events:       evts,
					},
				}
			}
		}()
	}
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)
	wg.Wait()
	close(resCh)

	dc := loadCache(cachePath)
	if dc.CodexEntries == nil {
		dc.CodexEntries = map[string]cachedDBEntry{}
	}
	processed := 0
	for r := range resCh {
		dc.CodexEntries[r.path] = r.entry
		processed++
	}
	if processed > 0 && cachePath != "" {
		saveCache(cachePath, dc)
	}
	return processed
}

func readCodexStateThreads(codexDir string) []codexStateThread {
	stateDB := filepath.Join(codexDir, "state_5.sqlite")
	if _, err := os.Stat(stateDB); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", stateDB)
	if err != nil {
		return nil
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query("SELECT id, rollout_path, updated_at, coalesce(model, ''), tokens_used, coalesce(title, ''), coalesce(first_user_message, ''), coalesce(cwd, '') FROM threads WHERE tokens_used > 0")
	hasExtended := err == nil
	if !hasExtended {
		rows, err = db.Query("SELECT id, rollout_path, updated_at, coalesce(model, ''), tokens_used FROM threads WHERE tokens_used > 0")
		if err != nil {
			return nil
		}
	}
	defer rows.Close()

	var out []codexStateThread
	for rows.Next() {
		var th codexStateThread
		if hasExtended {
			if err := rows.Scan(&th.ID, &th.RolloutPath, &th.UpdatedAt, &th.Model, &th.TokensUsed, &th.Title, &th.FirstUserMessage, &th.CWD); err != nil {
				continue
			}
		} else {
			if err := rows.Scan(&th.ID, &th.RolloutPath, &th.UpdatedAt, &th.Model, &th.TokensUsed); err != nil {
				continue
			}
		}
		out = append(out, th)
	}
	return out
}

func discoverCodexRollouts(codexDir string) []codexRolloutFile {
	roots := []string{
		filepath.Join(codexDir, "sessions"),
		filepath.Join(codexDir, "archived_sessions"),
	}
	var out []codexRolloutFile
	seen := map[string]struct{}{}

	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			isZst := strings.HasSuffix(name, ".jsonl.zst")
			isPlain := !isZst && strings.HasSuffix(name, ".jsonl")
			if !isZst && !isPlain {
				return nil
			}
			if _, ok := seen[path]; ok {
				return nil
			}
			seen[path] = struct{}{}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			tid := extractThreadIDFromName(name)
			out = append(out, codexRolloutFile{
				Path:     path,
				ThreadID: tid,
				IsZst:    isZst,
				Stamp: dbStamp{
					DBMtimeNano: info.ModTime().UnixNano(),
					DBSize:      info.Size(),
				},
			})
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func extractThreadIDFromName(name string) string {
	base := strings.TrimSuffix(name, ".zst")
	base = strings.TrimSuffix(base, ".jsonl")
	if len(base) >= 36 {
		cand := base[len(base)-36:]
		if strings.Count(cand, "-") == 4 {
			return cand
		}
	}
	return ""
}

type codexUsageNumbers struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Ordinal   *int64          `json:"ordinal"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMetaPayload struct {
	ID string `json:"id"`
}

type codexTurnContextPayload struct {
	Model string `json:"model"`
}

type codexEventMsgPayload struct {
	Type string `json:"type"`
	Info *struct {
		TotalTokenUsage *codexUsageNumbers `json:"total_token_usage"`
		LastTokenUsage  *codexUsageNumbers `json:"last_token_usage"`
	} `json:"info"`
}

type codexUsageRecordPayload struct {
	ResponseID string             `json:"response_id"`
	Usage      *codexUsageNumbers `json:"usage"`
}

func parseCodexRollout(path, threadID, fallbackModel string) ([]CachedEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var reader io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		zr, err := zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		reader = zr
	}

	var fallbackTS int64
	if info, err := f.Stat(); err == nil {
		fallbackTS = info.ModTime().Unix()
	}

	br := bufio.NewReaderSize(reader, 256*1024)
	convID := threadID
	currentModel := strings.TrimSpace(fallbackModel)
	if currentModel == "" {
		currentModel = "codex"
	}

	var prev codexUsageNumbers
	hasPrev := false
	var events []CachedEvent
	var recordEvents []CachedEvent
	seenRecords := map[string]struct{}{}

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			hasMeta := bytes.Contains(line, []byte(`"session_meta"`))
			hasTurn := bytes.Contains(line, []byte(`"turn_context"`))
			hasTC := bytes.Contains(line, []byte(`"token_count"`))
			hasTUR := bytes.Contains(line, []byte(`"token_usage_record"`))
			if hasMeta || hasTurn || hasTC || hasTUR {
				var env codexLine
				if json.Unmarshal(line, &env) == nil {
					switch env.Type {
					case "session_meta":
						if convID == "" {
							var mp codexSessionMetaPayload
							if json.Unmarshal(env.Payload, &mp) == nil && mp.ID != "" {
								convID = mp.ID
							}
						}
					case "turn_context":
						var tp codexTurnContextPayload
						if json.Unmarshal(env.Payload, &tp) == nil && strings.TrimSpace(tp.Model) != "" {
							currentModel = strings.TrimSpace(tp.Model)
						}
					case "event_msg":
						if hasTC {
							var ep codexEventMsgPayload
							if json.Unmarshal(env.Payload, &ep) == nil && ep.Type == "token_count" && ep.Info != nil {
								ev, nextPrev, nextHasPrev, ok := normalizeCodexTokenEvent(
									convID, path, currentModel, env.Timestamp, fallbackTS,
									ep.Info.TotalTokenUsage, ep.Info.LastTokenUsage,
									prev, hasPrev,
								)
								prev = nextPrev
								hasPrev = nextHasPrev
								if ok {
									events = append(events, ev)
								}
							}
						}
					case "token_usage_record":
						var rp codexUsageRecordPayload
						if json.Unmarshal(env.Payload, &rp) == nil && rp.Usage != nil {
							recKey := strings.TrimSpace(rp.ResponseID)
							if recKey == "" && env.Ordinal != nil {
								recKey = "ord:" + strconv.FormatInt(*env.Ordinal, 10)
							}
							if recKey != "" {
								if _, dup := seenRecords[recKey]; dup {
									break
								}
								seenRecords[recKey] = struct{}{}
							}
							if ev, _, _, ok := normalizeCodexTokenEvent(
								convID, path, currentModel, env.Timestamp, fallbackTS,
								nil, rp.Usage, codexUsageNumbers{}, false,
							); ok {
								recordEvents = append(recordEvents, ev)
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
			if len(events) == 0 && len(recordEvents) > 0 {
				events = recordEvents
			}
			return events, err
		}
	}

	if len(events) == 0 && len(recordEvents) > 0 {
		events = recordEvents
	}

	if convID == "" {
		convID = path
	}
	convKey := "codex:" + convID
	for i := range events {
		events[i].ConvKey = convKey
	}
	return events, nil
}

func normalizeCodexTokenEvent(
	convID, path, model, tsStr string, fallbackTS int64,
	tot, last *codexUsageNumbers,
	prev codexUsageNumbers, hasPrev bool,
) (CachedEvent, codexUsageNumbers, bool, bool) {
	var dIn, dCached, dCW, dOut, dReason int64

	if tot != nil && tot.TotalTokens > 0 {
		if hasPrev && tot.TotalTokens == prev.TotalTokens &&
			tot.InputTokens == prev.InputTokens &&
			tot.CachedInputTokens == prev.CachedInputTokens &&
			tot.OutputTokens == prev.OutputTokens {
			// Duplicate heartbeat emission
			return CachedEvent{}, prev, true, false
		}
		if !hasPrev {
			dIn = tot.InputTokens
			dCached = tot.CachedInputTokens
			dCW = tot.CacheWriteInputTokens
			dOut = tot.OutputTokens
			dReason = tot.ReasoningOutputTokens
		} else if tot.TotalTokens > prev.TotalTokens && tot.InputTokens >= prev.InputTokens {
			dIn = tot.InputTokens - prev.InputTokens
			dCached = max(0, tot.CachedInputTokens-prev.CachedInputTokens)
			dCW = max(0, tot.CacheWriteInputTokens-prev.CacheWriteInputTokens)
			dOut = max(0, tot.OutputTokens-prev.OutputTokens)
			dReason = max(0, tot.ReasoningOutputTokens-prev.ReasoningOutputTokens)
		} else if last != nil {
			// Counter reset / resumed session
			dIn = last.InputTokens
			dCached = last.CachedInputTokens
			dCW = last.CacheWriteInputTokens
			dOut = last.OutputTokens
			dReason = last.ReasoningOutputTokens
		}
		prev = *tot
		hasPrev = true
	} else if last != nil {
		dIn = last.InputTokens
		dCached = last.CachedInputTokens
		dCW = last.CacheWriteInputTokens
		dOut = last.OutputTokens
		dReason = last.ReasoningOutputTokens
	} else {
		return CachedEvent{}, prev, hasPrev, false
	}

	// OpenAI/Codex input_tokens includes cached_input_tokens: split into uncached Input + CacheRead.
	cacheRead := max(0, dCached)
	cacheWrite := max(0, dCW)
	uncachedInput := max(0, dIn-cacheRead)
	output := max(0, dOut)
	thinking := max(0, dReason)

	if uncachedInput+output+cacheRead+cacheWrite == 0 {
		return CachedEvent{}, prev, hasPrev, false
	}

	ts := fallbackTS
	if tsStr != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, tsStr); err == nil {
			ts = parsed.Unix()
		}
	}

	ck := convID
	if ck == "" {
		ck = path
	}

	return CachedEvent{
		Source:     SourceCodex,
		ConvKey:    "codex:" + ck,
		Timestamp:  ts,
		Model:      model,
		Input:      uncachedInput,
		Output:     output,
		Thinking:   thinking,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
	}, prev, hasPrev, true
}
