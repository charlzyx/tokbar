package stats

import (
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
	ThreadCount int
	CachedZst   int
	TotalZst    int
	PendingZst  []CodexZstJob
	StateStamp  dbStamp
}

type cachedCodexState struct {
	stamp   dbStamp
	threads []codexStateThread
}

var (
	codexStateCacheMu sync.Mutex
	codexStateCache   = map[string]cachedCodexState{}
)

func scanCodex(codexDir string, cached map[string]*fileSummary) (codexScanResult, sourceScanOutput) {
	var res codexScanResult
	var out sourceScanOutput
	if _, err := os.Stat(codexDir); err != nil {
		out.Deletes = collectDeletedPaths(SourceCodex, cached, nil)
		out.Dirty = len(out.Deletes) > 0
		return res, out
	}

	stateThreads, stateStamp := readCodexStateThreadsCached(codexDir)
	res.StateStamp = stateStamp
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
	out.ExtraMeta = make([]SessionMeta, 0, len(stateThreads))
	for _, th := range stateThreads {
		srcPath := rolloutByThread[th.ID]
		if srcPath == "" {
			srcPath = th.RolloutPath
		}
		out.ExtraMeta = append(out.ExtraMeta, SessionMeta{
			ConvKey:    internStr("codex:" + th.ID),
			SessionID:  th.ID,
			Title:      strings.TrimSpace(th.Title),
			Preview:    strings.TrimSpace(th.FirstUserMessage),
			CWD:        internStr(strings.TrimSpace(th.CWD)),
			SourcePath: srcPath,
		})
	}

	out.Summaries = make([]*fileSummary, 0, len(rollouts))
	seen := make(map[string]struct{}, len(rollouts))
	var plainJobs []codexRolloutFile
	var uncachedZst []codexRolloutFile
	coveredThreads := make(map[string]struct{}, len(rollouts))
	coveredPaths := make(map[string]struct{}, len(rollouts))

	for _, rf := range rollouts {
		if rf.IsZst {
			res.TotalZst++
			if entry, ok := cached[rf.Path]; ok && entry.Stamp == rf.Stamp {
				seen[rf.Path] = struct{}{}
				out.Summaries = append(out.Summaries, entry)
				res.CachedZst++
				if entry.HasEvents {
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

		seen[rf.Path] = struct{}{}
		if entry, ok := cached[rf.Path]; ok && entry.Stamp == rf.Stamp {
			out.Summaries = append(out.Summaries, entry)
			if entry.HasEvents {
				if rf.ThreadID != "" {
					coveredThreads[rf.ThreadID] = struct{}{}
				}
				coveredPaths[rf.Path] = struct{}{}
			}
		} else {
			plainJobs = append(plainJobs, rf)
		}
	}

	out.Deletes = collectDeletedPaths(SourceCodex, cached, seen)
	out.Dirty = len(plainJobs) > 0 || len(out.Deletes) > 0

	if len(plainJobs) > 0 {
		type plainRes struct {
			rf        codexRolloutFile
			summary   *fileSummary
			reqHashes []int64
			rawEvents []CachedEvent
		}
		workers := min(runtime.NumCPU(), 6, len(plainJobs))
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
					acquireParseSlot()
					evts, err := parseCodexRollout(rf.Path, rf.ThreadID, threadModelMap[rf.ThreadID])
					releaseParseSlot()
					errs := 0
					if err != nil {
						errs = 1
					}
					fs, reqHashes := buildFileSummary(SourceCodex, rf.Path, rf.Stamp, errs, evts, nil)
					var rawEvs []CachedEvent
					if len(reqHashes) > 0 {
						rawEvs = evts
					}
					resCh <- plainRes{
						rf:        rf,
						summary:   fs,
						reqHashes: reqHashes,
						rawEvents: rawEvs,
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

		out.Upserts = make([]cacheUpsert, 0, len(plainJobs))
		for pr := range resCh {
			out.Summaries = append(out.Summaries, pr.summary)
			out.Upserts = append(out.Upserts, cacheUpsert{
				Source:    SourceCodex,
				Path:      pr.rf.Path,
				Summary:   pr.summary,
				ReqHashes: pr.reqHashes,
				RawEvents: pr.rawEvents,
			})
			if pr.summary.HasEvents {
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
	if len(uncachedZst) > 0 {
		res.PendingZst = make([]CodexZstJob, 0, len(uncachedZst))
		for _, rf := range uncachedZst {
			res.PendingZst = append(res.PendingZst, CodexZstJob{
				Path:          rf.Path,
				ThreadID:      rf.ThreadID,
				FallbackModel: threadModelMap[rf.ThreadID],
				Stamp:         rf.Stamp,
			})
		}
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
		out.Fallback = append(out.Fallback, CachedEvent{
			Source:    SourceCodex,
			ConvKey:   internStr("codex:" + th.ID),
			Timestamp: th.UpdatedAt,
			Model:     internStr(model),
			TotalOnly: th.TokensUsed,
		})
	}

	return res, out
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

	// Ensure cache is loaded before applying incremental upserts.
	if cachePath != "" {
		_, _ = loadScanCacheSnapshot(cachePath)
	}

	workers := min(runtime.NumCPU(), 4, len(jobs))
	if workers < 1 {
		workers = 1
	}
	jobCh := make(chan CodexZstJob, len(jobs))
	resCh := make(chan cacheUpsert, len(jobs))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				acquireParseSlot()
				evts, err := parseCodexRollout(j.Path, j.ThreadID, j.FallbackModel)
				releaseParseSlot()
				errs := 0
				if err != nil {
					errs = 1
				}
				fs, reqHashes := buildFileSummary(SourceCodex, j.Path, j.Stamp, errs, evts, nil)
				var rawEvs []CachedEvent
				if len(reqHashes) > 0 {
					rawEvs = evts
				}
				resCh <- cacheUpsert{
					Source:    SourceCodex,
					Path:      j.Path,
					Summary:   fs,
					ReqHashes: reqHashes,
					RawEvents: rawEvs,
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

	upserts := make([]cacheUpsert, 0, len(jobs))
	for u := range resCh {
		upserts = append(upserts, u)
	}
	if len(upserts) > 0 && cachePath != "" {
		applyAndPersistCacheDelta(cachePath, &cacheDelta{Upserts: upserts}, false)
	}
	return len(upserts)
}

func readCodexStateThreadsCached(codexDir string) ([]codexStateThread, dbStamp) {
	stateDB := filepath.Join(codexDir, "state_5.sqlite")
	st, ok := statDB(stateDB)
	if !ok {
		return nil, dbStamp{}
	}
	codexStateCacheMu.Lock()
	if cached, hit := codexStateCache[stateDB]; hit && cached.stamp == st {
		threads := cached.threads
		codexStateCacheMu.Unlock()
		return threads, st
	}
	codexStateCacheMu.Unlock()

	threads := readCodexStateThreads(stateDB)
	codexStateCacheMu.Lock()
	codexStateCache[stateDB] = cachedCodexState{stamp: st, threads: threads}
	codexStateCacheMu.Unlock()
	return threads, st
}

func readCodexStateThreads(stateDB string) []codexStateThread {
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
			th.Title = truncateRunes(strings.TrimSpace(th.Title), 160)
			th.FirstUserMessage = truncateRunes(collapseWhitespace(th.FirstUserMessage), 240)
			th.CWD = internStr(strings.TrimSpace(th.CWD))
			th.Model = internStr(strings.TrimSpace(th.Model))
		} else {
			if err := rows.Scan(&th.ID, &th.RolloutPath, &th.UpdatedAt, &th.Model, &th.TokensUsed); err != nil {
				continue
			}
			th.Model = internStr(strings.TrimSpace(th.Model))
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
		zr, err := getZstdDecoder(f)
		if err != nil {
			return nil, err
		}
		defer putZstdDecoder(zr)
		reader = zr
	}

	var fallbackTS int64
	if info, err := f.Stat(); err == nil {
		fallbackTS = info.ModTime().Unix()
	}

	br := getBufioReader256(reader)
	defer putBufioReader256(br)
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
